package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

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
	return publishCanonicalExecutionQueue(ctx, tx, scope, queue, restore)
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
