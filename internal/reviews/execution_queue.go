package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// PublishExecutionQueue makes explicit execution enrollment visible in the same
// transaction. Metadata remains unknown until the normal observer verifies it.
// Retained review-only entries keep their identity, metadata and evidence.
// A nonzero restore explicitly reactivates only that retired PR. Ordinary
// publication passes zero and cannot clear a retirement.
// The result reports whether a new queue snapshot was published. Queue may be
// just the selected relative order for a scoped reorder, not the full schedule.
func PublishExecutionQueue(ctx context.Context, tx *sql.Tx, scope core.Scope, previous, queue []int64, restore int64) (bool, error) {
	if queue == nil {
		return false, validationError("Provide the execution queue.")
	}
	if restore != 0 {
		if !slices.Contains(queue, restore) {
			return false, validationError("The restored PR must be enrolled in the execution queue.")
		}
		var retired bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_retired WHERE project_id=? AND number=?) OR (NOT EXISTS(SELECT 1 FROM review_current_pulls WHERE project_id=? AND number=?) AND EXISTS(SELECT 1 FROM review_retired_versions WHERE project_id=? AND number=?))`, scope.ProjectID, restore, scope.ProjectID, restore, scope.ProjectID, restore).Scan(&retired); err != nil {
			return false, err
		}
		if !retired {
			return false, core.Fail("review_target_not_retired", "This PR is not currently retired.", 409)
		}
	}
	canonical, err := QueueMembershipActive(ctx, tx)
	if err != nil {
		return false, err
	}
	if canonical {
		return publishCanonicalExecutionQueue(ctx, tx, scope, queue, restore)
	}
	if len(queue) == 0 {
		return false, nil
	}
	var repository, revision int64
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, scope.ProjectID).Scan(&repository); err != nil {
		return false, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM review_workspace WHERE project_id=?`, scope.ProjectID).Scan(&revision); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	req := QueueEditRequest{ExpectedRevision: &revision, RepositoryID: repository, Source: "execution-queue", Queue: []QueuePullInput{}, Retired: []RetiredPull{}}
	placed, err := readExecutionQueuePlacement(ctx, tx, scope.ProjectID, previous, queue, restore)
	if err != nil {
		return false, err
	}
	positions := make([]int, 0, len(placed))
	for i := range placed {
		p := &placed[i]
		if !p.exists {
			req.Queue = append(req.Queue, QueuePullInput{Number: p.number, Title: fmt.Sprintf("PR #%d", p.number), State: "unknown", CIState: "unknown", Mergeability: "unknown"})
		} else if !p.selected || p.number == restore {
			body, _, err := retainedTransferPullBody(ctx, tx, scope.ProjectID, p.number)
			if err != nil {
				return false, err
			}
			m, err := ReadPullMetadata(body[12].(string), body[1].(string))
			if err != nil {
				return false, err
			}
			req.Queue = append(req.Queue, QueuePullInput{Number: p.number, Title: body[0].(string), State: body[1].(string), HeadSHA: body[2].(string), BaseRef: body[3].(string), BaseSHA: body[4].(string), CIState: body[5].(string), Mergeability: body[6].(string), Diff: m.Diff, IsDraft: m.IsDraft, MergedAt: m.MergedAt})
		}
		positions = append(positions, p.position)
	}
	// Only changed positions need publishing. Removing fixed points from a
	// permutation preserves the exact remaining slots, including history and
	// any display entries outside the configured order.
	sort.Ints(positions)
	for i, p := range placed {
		if p.position != positions[i] {
			req.Order = append(req.Order, p.number)
		}
	}
	if len(req.Queue) == 0 && len(req.Order) == 0 {
		return false, nil
	}
	if err := validateQueueEditSelection(&req, false); err != nil {
		return false, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return false, err
	}
	_, err = publishQueueEdit(ctx, tx, scope, req, body)
	return err == nil, err
}

func publishCanonicalExecutionQueue(ctx context.Context, tx *sql.Tx, scope core.Scope, queue []int64, restore int64) (bool, error) {
	version, err := currentExecutionQueueVersion(ctx, tx, scope.ProjectID)
	if err != nil {
		return false, err
	}
	if version == "" {
		return false, historyInconsistent()
	}
	var revision, repository int64
	var prior sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(w.revision,0),p.github_repository_id,q.queue_version FROM projects p
 LEFT JOIN review_workspace w ON w.project_id=p.id
 LEFT JOIN review_queue_snapshots q ON q.project_id=w.project_id AND q.snapshot_id=w.snapshot_id
 WHERE p.id=?`, scope.ProjectID).Scan(&revision, &repository, &prior)
	if err != nil {
		return false, err
	}
	if revision != 0 && !prior.Valid {
		return false, historyInconsistent()
	}
	if prior.String == version && restore == 0 {
		return false, nil
	}
	req := QueueEditRequest{ExpectedRevision: &revision, RepositoryID: repository, Source: "execution-queue", Queue: []QueuePullInput{}, Retired: []RetiredPull{}}
	rows, err := tx.QueryContext(ctx, `SELECT q.value,c.number IS NOT NULL,
 EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=?1 AND r.number=q.value)
 OR (c.number IS NULL AND EXISTS(SELECT 1 FROM review_retired_versions r WHERE r.project_id=?1 AND r.number=q.value))
 FROM json_each(?2) q LEFT JOIN review_current_pulls c ON c.project_id=?1 AND c.number=q.value ORDER BY q.key`, scope.ProjectID, mustJSON(queue))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var number int64
		var exists, retired bool
		if err := rows.Scan(&number, &exists, &retired); err != nil {
			return false, err
		}
		if retired && number != restore {
			return false, core.Fail("review_target_retired", "An explicitly retired PR must be reactivated before execution enrollment.", 409)
		}
		if !exists {
			req.Queue = append(req.Queue, QueuePullInput{Number: number, Title: fmt.Sprintf("PR #%d", number), State: "unknown", CIState: "unknown", Mergeability: "unknown"})
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return false, err
	}
	_, err = publishQueueEditMode(ctx, tx, scope, req, body, true, restore)
	return err == nil, err
}

type executionQueuePlacement struct {
	number   int64
	position int
	exists   bool
	selected bool
}

func readExecutionQueuePlacement(ctx context.Context, tx *sql.Tx, project string, previous, queue []int64, restore int64) ([]executionQueuePlacement, error) {
	var next int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1)+1 FROM review_current_pulls WHERE project_id=?`, project).Scan(&next); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT q.value,c.position,v.delivery_selected,
 EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=?1 AND r.number=q.value)
 OR (c.number IS NULL AND EXISTS(SELECT 1 FROM review_retired_versions r WHERE r.project_id=?1 AND r.number=q.value))
 FROM json_each(?2) q
 LEFT JOIN review_current_pulls c ON c.project_id=?1 AND c.number=q.value
 LEFT JOIN review_pull_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision AND m.position=c.position
 LEFT JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
 ORDER BY q.key`, project, mustJSON(queue))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	previouslyEnrolled := make(map[int64]bool, len(previous))
	for _, n := range previous {
		previouslyEnrolled[n] = true
	}
	seen := make(map[int64]bool, len(queue))
	placed := make([]executionQueuePlacement, 0, len(queue))
	for rows.Next() {
		var p executionQueuePlacement
		var position, selected sql.NullInt64
		var retired bool
		if err := rows.Scan(&p.number, &position, &selected, &retired); err != nil {
			return nil, err
		}
		if p.number < 1 || p.number > 2147483647 || seen[p.number] {
			return nil, validationError("Execution queue entries must be unique positive 32-bit pull request numbers.")
		}
		seen[p.number] = true
		if retired && p.number != restore {
			if !previouslyEnrolled[p.number] {
				return nil, core.Fail("review_target_retired", "An explicitly retired PR must be reactivated before execution enrollment.", 409)
			}
			continue
		}
		if position.Valid != selected.Valid || selected.Valid && selected.Int64 != 0 && selected.Int64 != 1 {
			return nil, historyInconsistent()
		}
		p.exists, p.selected = position.Valid, selected.Int64 == 1
		if p.exists {
			p.position = int(position.Int64)
		} else {
			p.position = next
			next++
		}
		placed = append(placed, p)
	}
	return placed, rows.Err()
}
