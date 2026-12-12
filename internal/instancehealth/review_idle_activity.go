package instancehealth

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

type reviewIdleOwnerActivity struct {
	workAt, assignedAt time.Time
}

// readReviewIdleOwnerActivity reads conservative worker-scoped participation
// evidence. Explicit follows and accepted manual review work share the
// watermark; background polls, GitHub observations and automatic reviews do
// not update it. A muted row cannot establish inactivity. A project contact
// without a retained active following is not a proven PR owner for this use.
func readReviewIdleOwnerActivity(ctx context.Context, tx *sql.Tx, project string, pull int64, owner string) (activity reviewIdleOwnerActivity, known bool, err error) {
	if project == "" || owner == "" || pull <= 0 {
		return activity, false, nil
	}
	queueOwner, err := inbox.RoleHolder(ctx, tx, project, inbox.RoleReviewQueueOwner)
	if err != nil {
		return activity, false, err
	}
	queueOverride := queueOwner == owner
	if queueOwner != "" && !queueOverride {
		return activity, false, nil
	}
	if queueOverride {
		var assigned string
		err := tx.QueryRowContext(ctx, `SELECT updated_at FROM project_roles WHERE project_id=? AND role=? AND worker_id=?`, project, inbox.RoleReviewQueueOwner, owner).Scan(&assigned)
		if errors.Is(err, sql.ErrNoRows) {
			return activity, false, nil
		}
		if err != nil {
			return activity, false, err
		}
		if activity.assignedAt = parse(assigned); activity.assignedAt.IsZero() {
			return activity, false, nil
		}
	}
	var mode, touched string
	err = tx.QueryRowContext(ctx, `SELECT f.mode,f.updated_at FROM review_pr_followers f
 JOIN workers w ON w.project_id=f.project_id AND w.id=f.worker_id
 WHERE f.project_id=? AND f.pull_number=? AND f.worker_id=?
 AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)`, project, pull, owner).Scan(&mode, &touched)
	if errors.Is(err, sql.ErrNoRows) {
		// The exact role assignment is a conservative lower bound even
		// before its holder follows this PR; the actionability onset is
		// established separately by the caller.
		return activity, queueOverride, nil
	}
	if err != nil {
		return activity, false, err
	}
	if mode != "auto" && mode != "follow" {
		return activity, false, nil
	}
	activity.workAt = parse(touched)
	return activity, !activity.workAt.IsZero(), nil
}
