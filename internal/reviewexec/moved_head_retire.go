package reviewexec

import (
	"context"
	"database/sql"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// movedHeadMargin keeps a queued request created around the time of a PR read
// out of reach of that read: only a request clearly older than the read whose
// head it contradicts is retired.
const movedHeadMargin = 30 * time.Second

// retireMovedAutomatic cancels automatic review requests on a PR that are
// still queued and undispatched but name a head the PR no longer has. Each
// request stays pinned to its exact comparison (review-execution.md, "never
// silently follows a new head"); retiring it at once instead of when it
// reaches its turn lets the scheduler's next pass make a fresh request for
// the current head without losing the lane's slot. Explicit requests are
// never touched: they may carry approvals for their exact comparison and end
// as target_changed at preparation, as before.
func (e *Engine) retireMovedAutomatic(ctx context.Context, tx *sql.Tx, project string, pull int64, head, observedAt string) (int, error) {
	observed, err := time.Parse(time.RFC3339Nano, observedAt)
	if err != nil || !sha.MatchString(head) {
		return 0, nil
	}
	cutoff := observed.Add(-movedHeadMargin).UTC().Format(time.RFC3339Nano)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM review_operations WHERE project_id=? AND pull_number=? AND state='queued' AND attempt_id='' AND head_sha<>? AND created_at<? ORDER BY id LIMIT 8`, project, pull, head, cutoff)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err = rows.Close(); err != nil {
		return 0, err
	}
	retired := 0
	for _, id := range ids {
		o, err := readOperationBase(ctx, tx, project, id)
		if err != nil {
			return retired, err
		}
		selection, err := automaticOperationSelection(ctx, tx, o)
		if err != nil {
			return retired, err
		}
		if selection == "" {
			continue
		}
		scope := core.Scope{ProjectID: project, PrincipalID: "service-lifecycle-sync"}
		if _, err = e.applyQueuedOperationControl(ctx, tx, scope, o, "cancel", ""); err != nil {
			return retired, err
		}
		retired++
	}
	return retired, nil
}

// retireClosedTarget cancels every queued, undispatched review request on a
// PR the provider reports merged or closed. Dispatch would end each one as
// target_merged/target_closed anyway (obsoleteTargetReason), but a request
// behind others is never rechecked, so it kept the PR's queue entry pending
// and blocked its removal. Started work is untouched; it settles normally.
func (e *Engine) retireClosedTarget(ctx context.Context, tx *sql.Tx, project string, pull int64, merged bool) (int, error) {
	reason := "target_closed"
	if merged {
		reason = "target_merged"
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM review_operations WHERE project_id=? AND pull_number=? AND state='queued' AND attempt_id='' ORDER BY id LIMIT 32`, project, pull)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err = rows.Close(); err != nil {
		return 0, err
	}
	scope := core.Scope{ProjectID: project, PrincipalID: "service-lifecycle-sync"}
	for i, id := range ids {
		o, err := readOperationBase(ctx, tx, project, id)
		if err != nil {
			return i, err
		}
		if _, err = e.applyQueuedOperationControl(ctx, tx, scope, o, "cancel", reason); err != nil {
			return i, err
		}
	}
	return len(ids), nil
}
