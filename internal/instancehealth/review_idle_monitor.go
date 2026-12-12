package instancehealth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

const reviewIdleBatch = 24
const reviewIdlePrefix = "owner-idle PR #"

// reviewUnownedPrefix marks the same work wait on a PR with no review owner:
// subject "unowned <project> #<pr> <head>".
const reviewUnownedPrefix = "unowned "

func isReviewIdle(kind, subject string) bool {
	return kind == reviewIdleKind && strings.HasPrefix(subject, reviewIdlePrefix)
}

// reviewIdleRef finds the PR an owner-idle or unowned row is about, and the
// head its subject names.
func reviewIdleRef(issue Issue) (ref reviewIdleCursor, head string, ok bool) {
	fields := strings.Fields(issue.Subject)
	switch {
	case strings.HasPrefix(issue.Subject, reviewIdlePrefix) && issue.ProjectID != "" && len(fields) == 5:
		ref.project, head = issue.ProjectID, fields[3]
		_, err := fmt.Sscanf(fields[2], "#%d", &ref.pull)
		ok = err == nil && ref.pull > 0
	case strings.HasPrefix(issue.Subject, reviewUnownedPrefix) && len(fields) == 4:
		ref.project, head = fields[1], fields[3]
		_, err := fmt.Sscanf(fields[2], "#%d", &ref.pull)
		ok = err == nil && ref.pull > 0
	}
	return ref, head, ok
}

type reviewIdleCursor struct {
	project string
	pull    int64
}

// Review owners can have large historical queues. Scan one indexed batch of
// active pulls per tick and independently revisit a bounded batch of open
// owner-idle episodes, including episodes for pulls no longer in the queue.
// No provider I/O, proposal writes, timers, or new storage belongs here.
func (m *Monitor) collectReviewIdle(ctx context.Context, tx *sql.Tx, now time.Time, f *finding) error {
	open, err := openIssues(ctx, tx, reviewIdleKind)
	if err != nil {
		return err
	}
	if f.keep == nil {
		f.keep = map[string]bool{}
	}
	owners := map[reviewIdleCursor][]Issue{}
	for _, issue := range open {
		if !strings.HasPrefix(issue.Subject, reviewIdlePrefix) && !strings.HasPrefix(issue.Subject, reviewUnownedPrefix) {
			continue
		}
		// Unknown or unvisited episodes must never clear by omission.
		f.keep[issue.Subject] = true
		if ref, _, ok := reviewIdleRef(issue); ok {
			owners[ref] = append(owners[ref], issue)
		}
	}
	var episodes []Issue
	for _, issue := range open {
		if _, _, ok := reviewIdleRef(issue); ok {
			episodes = append(episodes, issue)
		}
	}

	m.mu.Lock()
	cursor, openOffset := m.reviewIdleCursor, m.reviewIdleOpenOffset
	m.mu.Unlock()
	rows, err := tx.QueryContext(ctx, `SELECT p.project_id,p.number FROM review_current_pulls p
JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision
JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
WHERE (p.project_id,p.number)>(?,?) AND v.state='open' AND v.head_sha<>''
AND NOT EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=p.project_id AND r.number=p.number)
ORDER BY p.project_id,p.number LIMIT ?`, cursor.project, cursor.pull, reviewIdleBatch)
	if err != nil {
		return err
	}
	refs := make([]reviewIdleCursor, 0, 2*reviewIdleBatch)
	for rows.Next() {
		var ref reviewIdleCursor
		if err := rows.Scan(&ref.project, &ref.pull); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var next reviewIdleCursor
	if len(refs) == reviewIdleBatch {
		next = refs[len(refs)-1]
	}
	if openOffset >= len(episodes) {
		openOffset = 0
	}
	end := min(len(episodes), openOffset+reviewIdleBatch)
	for _, issue := range episodes[openOffset:end] {
		if ref, _, ok := reviewIdleRef(issue); ok {
			refs = append(refs, ref)
		}
	}

	seen := map[reviewIdleCursor]bool{}
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		problem, evaluated, head, owner, ciSettled, err := readReviewIdlePR(ctx, tx, now, ref)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A malformed or incomplete record does not clear the issue or
			// stop unrelated health checks. A later pass can re-read it.
			m.config.Report(err)
			continue
		}
		for _, issue := range owners[ref] {
			_, oldHead, _ := reviewIdleRef(issue)
			changedHead := len(head) == 40 && len(oldHead) == 40 && oldHead != head
			changedOwner := owner != "" && issue.Recipient != owner
			// An old CI-only condition can clear when that exact reason
			// is settled even if an unrelated review scan is incomplete.
			ciOnlySettled := ciSettled && strings.HasSuffix(issue.Detail, " still needs attention: "+reviewIdleCIReason+".")
			if evaluated || changedHead || changedOwner || ciOnlySettled {
				delete(f.keep, issue.Subject)
			}
		}
		if problem != nil {
			f.problems = append(f.problems, *problem)
		}
	}
	m.mu.Lock()
	m.reviewIdleCursor, m.reviewIdleOpenOffset = next, end
	m.mu.Unlock()
	return nil
}

func readReviewIdlePR(ctx context.Context, tx *sql.Tx, now time.Time, ref reviewIdleCursor) (*observation, bool, string, string, bool, error) {
	d, err := reviewexec.ReadPRActionableDebt(ctx, tx, ref.project, ref.pull)
	if err != nil {
		return nil, false, "", "", false, err
	}
	if !d.Open || d.Paused {
		return nil, true, d.HeadSHA, "", false, nil
	}
	if !d.DraftKnown {
		return nil, false, d.HeadSHA, "", false, nil
	}
	// While the PR's base branch is itself red (an open branch_ci_failed
	// issue), the base is the cause: hold the PR's failing-CI reminders.
	if !d.CIFailureSince.IsZero() && d.BaseRef != "" {
		var baseRed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM instance_health_issues WHERE kind=? AND subject=? AND state='open')`, branchCIKind, branchSubject(ref.project, d.BaseRef)).Scan(&baseRed); err != nil {
			return nil, false, "", "", false, err
		}
		if baseRed {
			d.CIFailureSince = time.Time{}
		}
	}
	var since time.Time
	for _, at := range []time.Time{d.UndecidedSince, d.UnfixedSince, d.IncomingRouteSince, d.CIFailureSince} {
		if !at.IsZero() && (since.IsZero() || at.Before(since)) {
			since = at
		}
	}
	complete := d.CIComplete && d.FindingsComplete && d.RoutesComplete
	owner, err := reviews.FollowerNoticeRecipient(ctx, tx, ref.project, ref.pull, false)
	if err != nil {
		return nil, false, "", "", false, err
	}
	if since.IsZero() {
		return nil, complete, d.HeadSHA, owner, d.CIComplete, nil
	}
	// An unowned PR has no owner activity; its wait counts from the debt.
	var activity reviewIdleOwnerActivity
	if owner != "" {
		var known bool
		activity, known, err = readReviewIdleOwnerActivity(ctx, tx, ref.project, ref.pull, owner)
		if err != nil || !known {
			return nil, false, d.HeadSHA, owner, false, err
		}
	}
	var name string
	var repository int64
	err = tx.QueryRowContext(ctx, `SELECT name,github_repository_id FROM projects WHERE id=?`, ref.project).Scan(&name, &repository)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, d.HeadSHA, "", false, nil
	}
	if err != nil {
		return nil, false, "", "", false, err
	}
	problem, evaluated := reviewIdleObservation(now, reviewIdleFacts{
		known: true, project: ref.project, projectName: name, repository: repository, pull: ref.pull, head: d.HeadSHA, owner: owner, draft: d.Draft,
		undecided: !d.UndecidedSince.IsZero(), missingFix: !d.UnfixedSince.IsZero(), incomingDebt: !d.IncomingRouteSince.IsZero(),
		currentRequiredCIFailed: !d.CIFailureSince.IsZero(), actionableSince: since, ownerWorkAt: activity.workAt, ownerAssignedAt: activity.assignedAt,
	})
	// Positive debt may be actionable even if another axis is partial. Only a
	// complete view can prove an older issue is now absent.
	// Newly witnessed explicit owner work provides a positive reset even
	// before every unrelated condition axis can be read.
	lastWork := activity.workAt
	if activity.assignedAt.After(lastWork) {
		lastWork = activity.assignedAt
	}
	recentWork := !lastWork.IsZero() && !lastWork.After(now) && now.Sub(lastWork) < reviewIdleAfter
	return problem, evaluated && (complete || recentWork), d.HeadSHA, owner, false, nil
}
