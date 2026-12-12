package instancehealth

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"

	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// StuckWork is one agent work wait the operators should see although it is
// not a health issue: it blocks the PR at the front of a queue and its owner
// has ignored several reminders, or its PR has no review owner at all (any
// queued PR, at once: nobody else would notice). Never critical or pushed.
type StuckWork struct {
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project_name"`
	PullNumber  int64  `json:"pull_number"`
	Detail      string `json:"detail"`
	Since       string `json:"since"`
	Reminders   int    `json:"reminders"`
	Unowned     bool   `json:"unowned,omitempty"`
}

// stuckWorkReminders is "ignored several reminders": the open notice plus
// this many reminders (an hour, then four-hourly: about nine hours).
const stuckWorkReminders = maxReminders

var stuckWorkPull = regexp.MustCompile(`#([0-9]{1,10}) `)

// stuckWorkProject finds an unowned row's project, which its subject carries.
var stuckWorkProject = regexp.MustCompile(`\bproject_[0-9a-f]{32}\b`)

// readStuckWork lists open owned waits past the reminder threshold whose PR
// is at the front of its queue, and unowned waits on any queued PR.
// Read-only and bounded.
func readStuckWork(ctx context.Context, tx *sql.Tx) ([]StuckWork, error) {
	rows, err := tx.QueryContext(ctx, `SELECT i.project_id,i.subject,i.detail,i.first_seen_at,i.reminders FROM instance_health_issues i
 WHERE i.state='open' AND i.kind='review_blocked' AND (i.recipient<>'' AND i.reminders>=? OR i.recipient='') ORDER BY i.first_seen_at LIMIT 50`, stuckWorkReminders)
	if err != nil {
		return nil, err
	}
	var found []StuckWork
	for rows.Next() {
		var w StuckWork
		var subject string
		if err = rows.Scan(&w.ProjectID, &subject, &w.Detail, &w.Since, &w.Reminders); err != nil {
			rows.Close()
			return nil, err
		}
		if w.ProjectID == "" {
			w.Unowned, w.ProjectID = true, stuckWorkProject.FindString(subject)
			if w.ProjectID == "" {
				continue
			}
		}
		match := stuckWorkPull.FindStringSubmatch(subject + " ")
		if match == nil {
			continue
		}
		if w.PullNumber, err = strconv.ParseInt(match[1], 10, 64); err != nil || w.PullNumber <= 0 {
			continue
		}
		found = append(found, w)
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	out := []StuckWork{}
	queues := map[string]map[int64]queuedPull{}
	seen := map[string]bool{}
	for _, w := range found {
		key := w.ProjectID + "#" + strconv.FormatInt(w.PullNumber, 10)
		if seen[key] {
			continue // Several waits on one PR are one stuck line.
		}
		queue, ok := queues[w.ProjectID]
		if !ok {
			if queue, err = openQueuedPulls(ctx, tx, w.ProjectID); err != nil {
				return nil, err
			}
			queues[w.ProjectID] = queue
		}
		_, queued := queue[w.PullNumber]
		if w.Unowned && queued || frontOfQueue(queue, w.PullNumber) {
			if err = tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE id=?`, w.ProjectID).Scan(&w.ProjectName); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return nil, err
			}
			seen[key] = true
			out = append(out, w)
		}
	}
	return out, nil
}

type queuedPull struct {
	base     string
	branches *reviews.PullBranches
}

// openQueuedPulls reads a project's open, unretired queued PRs.
func openQueuedPulls(ctx context.Context, tx *sql.Tx, project string) (map[int64]queuedPull, error) {
	rows, err := tx.QueryContext(ctx, `SELECT v.number,v.state,v.base_ref,v.metadata_json FROM review_current_pulls p
JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision
JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
WHERE p.project_id=? AND v.state='open'
AND NOT EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=p.project_id AND r.number=p.number)
ORDER BY p.number LIMIT 500`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]queuedPull{}
	for rows.Next() {
		var number int64
		var state, base, raw string
		if err = rows.Scan(&number, &state, &base, &raw); err != nil {
			return nil, err
		}
		q := queuedPull{base: base}
		if meta, err := reviews.ReadPullMetadata(raw, state); err == nil {
			q.branches = meta.Branches
		}
		out[number] = q
	}
	return out, rows.Err()
}

// frontOfQueue: the PR is open in the queue and nothing queued is in front
// of it. Its base is the delivery branch (main), or no other open queued PR's
// head branch is its base, so it heads its stack.
func frontOfQueue(queue map[int64]queuedPull, pull int64) bool {
	p, ok := queue[pull]
	if !ok || p.base == "" {
		return false
	}
	if p.branches != nil && p.base == p.branches.DeliveryRef {
		return true
	}
	for number, other := range queue {
		if number != pull && other.branches != nil && other.branches.HeadRef == p.base {
			return false
		}
	}
	return true
}
