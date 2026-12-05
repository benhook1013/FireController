// Package reviewqueueprojection owns bounded retention of the sparse active
// queue projection without depending on reviews or retention orchestration.
package reviewqueueprojection

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/benhook1013/FireController/internal/core"
)

// Domain is the active queue projection schema identity, distinct from the
// canonical review queue membership domain.
const Domain = "review_active_queue_projection"
const activeProjectionStamp = "schema:" + Domain

func historyInconsistent() error {
	return core.Fail("storage_unavailable", "Retained review history is inconsistent.", 500)
}

// Enabled gates the active projection on its exact durable schema stamp.
func Enabled(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var stamp string
	err := q.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", activeProjectionStamp).Scan(&stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if stamp != "2" {
		return false, historyInconsistent()
	}
	return true, nil
}

// PruneActiveQueueProjectionBelowFloor detaches inert links and collects
// pending versions within a total logical row budget. Detachment reserves
// two writes (link removal and last-link mark); collection deletes explicit
// positions before deleting an empty version, never relying on a wide cascade.
// Use a budget of at least two to make progress detaching links. A one-write
// budget can collect already-pending versions only. The count is work applied,
// not a completeness verdict; in particular zero with a one-write budget does
// not mean there are no links below the floor.
func PruneActiveQueueProjectionBelowFloor(ctx context.Context, tx *sql.Tx, project string, floor int64, budget int) (int, error) {
	if floor < 1 || budget < 1 || budget > 500 {
		return 0, historyInconsistent()
	}
	enabled, err := Enabled(ctx, tx)
	if err != nil || !enabled {
		return 0, err
	}
	var text string
	err = tx.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", core.ReviewHistoryFloorPrefix+project).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, historyInconsistent()
	}
	if err != nil {
		return 0, err
	}
	recorded, err := strconv.ParseInt(text, 10, 64)
	if err != nil || recorded < 1 || strconv.FormatInt(recorded, 10) != text || recorded < floor {
		return 0, historyInconsistent()
	}
	// Read one deterministic page before writing. Re-querying after each
	// detach would rescan the already visited historical revision prefix.
	snapshots, err := activeProjectionDetachPage(ctx, tx, project, floor, min(budget/2, 32))
	if err != nil {
		return 0, err
	}
	var writes int
	for _, snapshot := range snapshots {
		n, err := removeActiveQueueProjectionSnapshot(ctx, tx, project, snapshot)
		if err != nil {
			return 0, err
		}
		if n < 1 || n > 2 {
			return 0, historyInconsistent()
		}
		writes += n
	}

	for writes < budget {
		var version string
		err := tx.QueryRowContext(ctx, `SELECT id FROM review_active_queue_versions
   WHERE project_id=? AND gc_pending=1 ORDER BY id LIMIT 1`, project).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return 0, err
		}
		var linked bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_active_queue_snapshots WHERE project_id=? AND version_id=?)`, project, version).Scan(&linked); err != nil {
			return 0, err
		}
		if linked {
			return 0, historyInconsistent()
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM review_active_queue_positions
   WHERE project_id=?1 AND version_id=?2 AND position IN (
    SELECT position FROM review_active_queue_positions WHERE project_id=?1 AND version_id=?2 ORDER BY position LIMIT ?3
   )`, project, version, budget-writes)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n > 0 {
			writes += int(n)
			if writes == budget {
				break
			}
		}
		res, err = tx.ExecContext(ctx, `DELETE FROM review_active_queue_versions WHERE project_id=?1 AND id=?2 AND gc_pending=1
   AND NOT EXISTS(SELECT 1 FROM review_active_queue_positions WHERE project_id=?1 AND version_id=?2)`, project, version)
		if err != nil {
			return 0, err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n != 1 {
			return 0, historyInconsistent()
		}
		writes++
	}
	return writes, nil
}

// DetachPageSQL seeks only linked revisions below the already committed floor.
const DetachPageSQL = `SELECT a.snapshot_id,s.revision IS a.snapshot_revision
 FROM review_active_queue_snapshots a LEFT JOIN review_snapshots s USING(project_id,snapshot_id)
 WHERE a.project_id=? AND a.snapshot_revision<? ORDER BY a.snapshot_revision LIMIT ?`

func activeProjectionDetachPage(ctx context.Context, tx *sql.Tx, project string, floor int64, limit int) ([]string, error) {
	if limit == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, DetachPageSQL, project, floor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snapshots := make([]string, 0, limit)
	for rows.Next() {
		var id string
		var same bool
		if err := rows.Scan(&id, &same); err != nil {
			return nil, err
		}
		if !same {
			return nil, historyInconsistent()
		}
		snapshots = append(snapshots, id)
	}
	return snapshots, rows.Err()
}

// RemoveActiveQueueProjectionSnapshot captures the linked version before
// snapshot deletion can cascade the link. Its caller independently guards
// and deletes the snapshot in the same transaction. It uses at most two writes.
func RemoveActiveQueueProjectionSnapshot(ctx context.Context, tx *sql.Tx, project, snapshot string) (int, error) {
	enabled, err := Enabled(ctx, tx)
	if err != nil || !enabled {
		return 0, err
	}
	return removeActiveQueueProjectionSnapshot(ctx, tx, project, snapshot)
}

func removeActiveQueueProjectionSnapshot(ctx context.Context, tx *sql.Tx, project, snapshot string) (int, error) {
	var version string
	err := tx.QueryRowContext(ctx, `DELETE FROM review_active_queue_snapshots WHERE project_id=? AND snapshot_id=? RETURNING version_id`, project, snapshot).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE review_active_queue_versions SET gc_pending=1
  WHERE project_id=?1 AND id=?2 AND gc_pending=0 AND NOT EXISTS (
    SELECT 1 FROM review_active_queue_snapshots WHERE project_id=?1 AND version_id=?2
  )`, project, version)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return 1 + int(n), err
}
