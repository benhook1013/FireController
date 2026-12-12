// Package reviewqueueprojection owns bounded retention of sparse review
// projections without depending on reviews or retention orchestration.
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
const maxRetentionWrites = 500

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
	if stamp != "2" && stamp != "3" {
		return false, historyInconsistent()
	}
	return true, nil
}

// PruneActiveQueueProjectionBelowFloor detaches inert links and collects
// pending versions within a total logical row budget. Detachment reserves
// two writes (link removal and last-link mark); collection deletes explicit
// positions before deleting an empty version, never relying on a wide cascade.
// Use a budget of at least two to make progress detaching links. A one-write
// budget can collect already-pending flat versions only. Tree versions need
// three free writes and tree nodes need four. The count is work applied,
// not a completeness verdict; in particular zero with a one-write budget does
// not mean there are no links below the floor.
func PruneActiveQueueProjectionBelowFloor(ctx context.Context, tx *sql.Tx, project string, floor int64, budget int) (int, error) {
	if floor < 1 || budget < 1 || budget > maxRetentionWrites {
		return 0, historyInconsistent()
	}
	enabled, err := Enabled(ctx, tx)
	if err != nil || !enabled {
		return 0, err
	}
	if _, err := anchoredReviewHistoryFloor(ctx, tx, project, floor); err != nil {
		return 0, err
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

	var stamp string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", activeProjectionStamp).Scan(&stamp); err != nil {
		return 0, err
	}
	for writes < budget {
		if stamp == "3" && budget-writes < 3 {
			break
		}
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
		if stamp == "3" {
			n, err := collectPendingTreeVersion(ctx, tx, project, version)
			if err != nil {
				return 0, err
			}
			writes += n
			continue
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
	for stamp == "3" && budget-writes >= 4 {
		n, err := collectOneTreeNode(ctx, tx, project)
		if err != nil {
			return 0, err
		}
		if n == 0 {
			break
		}
		writes += n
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

func publishedReviewHistoryFloor(ctx context.Context, tx *sql.Tx, project string, requested int64) (int64, error) {
	var text string
	err := tx.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", core.ReviewHistoryFloorPrefix+project).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, historyInconsistent()
	}
	if err != nil {
		return 0, err
	}
	recorded, err := strconv.ParseInt(text, 10, 64)
	if err != nil || recorded < 1 || strconv.FormatInt(recorded, 10) != text || recorded < requested {
		return 0, historyInconsistent()
	}
	return recorded, nil
}

// CountClosedReviewIntervals estimates size and topology deletions for a
// planned floor without requiring or publishing it. Mutating callers still
// require the separate committed-floor proof.
func CountClosedReviewIntervals(ctx context.Context, tx *sql.Tx, project string, floor int64) (size, topology int64, err error) {
	if floor < 1 {
		return 0, 0, historyInconsistent()
	}
	version, err := reviewProjectionSchemaVersion(ctx, tx)
	if err != nil || version < 16 {
		return 0, 0, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM review_size_completions
 WHERE project_id=? AND end_revision IS NOT NULL AND end_revision<=?`, project, floor).Scan(&size); err != nil {
		return 0, 0, err
	}
	if version >= 17 {
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM review_topology_claims
 WHERE project_id=? AND end_revision IS NOT NULL AND end_revision<=?`, project, floor).Scan(&topology); err != nil {
			return 0, 0, err
		}
	}
	return size, topology, nil
}

// PruneReviewSizeCompletionPageSQL selects a deterministic, bounded page of
// already invisible closed intervals. A rowid is used only for this exact
// statement's point deletes; it is not a retained key or a snapshot anchor.
const PruneReviewSizeCompletionPageSQL = `DELETE FROM review_size_completions
 WHERE rowid IN (
  SELECT rowid FROM review_size_completions INDEXED BY review_size_completions_ended
  WHERE project_id=? AND end_revision IS NOT NULL AND end_revision<=?
  ORDER BY end_revision,pull_number,start_revision LIMIT ?
 )`

// PruneReviewSizeCompletionsBelowFloor removes only intervals that ended at or
// before floor. An interval is half-open, so a crossing or open count remains
// authoritative at floor, even when its value is zero. Call from the existing
// retention transaction after floor publication has committed, never from a dry
// run or the transaction that advances it. Pass only the remaining logical
// write budget shared with other projection work; the return is actual writes,
// to deduct from that same budget. A zero remainder performs no work.
func PruneReviewSizeCompletionsBelowFloor(ctx context.Context, tx *sql.Tx, project string, floor int64, remainingBudget int) (int, error) {
	if floor < 1 || remainingBudget < 0 || remainingBudget > maxRetentionWrites {
		return 0, historyInconsistent()
	}
	if remainingBudget == 0 {
		return 0, nil
	}
	version, err := reviewProjectionSchemaVersion(ctx, tx)
	if err != nil || version < 16 { // The completion witness was introduced by Reviews v16.
		return 0, err
	}
	if _, err := anchoredReviewHistoryFloor(ctx, tx, project, floor); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, PruneReviewSizeCompletionPageSQL, project, floor, remainingBudget)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if removed < 0 || removed > int64(remainingBudget) {
		return 0, historyInconsistent()
	}
	return int(removed), nil
}

// PruneReviewTopologyPageSQL selects closed intervals in indexed end order and
// point-deletes those rowids without scanning or sorting the retained topology.
const PruneReviewTopologyPageSQL = `DELETE FROM review_topology_claims
 WHERE rowid IN (
  SELECT rowid FROM review_topology_claims INDEXED BY review_topology_claims_ended
  WHERE project_id=? AND end_revision IS NOT NULL AND end_revision<=?
  ORDER BY end_revision,kind,repository_id,ref,start_revision LIMIT ?
 )`

// PruneReviewTopologyBelowFloor removes only half-open intervals already
// invisible at the exact published, anchored floor. The caller must have
// committed that floor before opening tx and pass the remaining logical write
// budget after other retention work. Each row removed spends one write.
func PruneReviewTopologyBelowFloor(ctx context.Context, tx *sql.Tx, project string, floor int64, remainingBudget int) (int, error) {
	if floor < 1 || remainingBudget < 0 || remainingBudget > maxRetentionWrites {
		return 0, historyInconsistent()
	}
	if remainingBudget == 0 {
		return 0, nil
	}
	version, err := reviewProjectionSchemaVersion(ctx, tx)
	if err != nil || version < 17 { // The topology witness was introduced by Reviews v17.
		return 0, err
	}
	anchored, err := anchoredReviewHistoryFloor(ctx, tx, project, floor)
	if err != nil {
		return 0, err
	}
	if anchored != floor {
		return 0, historyInconsistent()
	}
	result, err := tx.ExecContext(ctx, PruneReviewTopologyPageSQL, project, floor, remainingBudget)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if removed < 0 || removed > int64(remainingBudget) {
		return 0, historyInconsistent()
	}
	return int(removed), nil
}

func reviewProjectionSchemaVersion(ctx context.Context, tx *sql.Tx) (int64, error) {
	var stamp string
	err := tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	version, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || version < 1 || strconv.FormatInt(version, 10) != stamp {
		return 0, historyInconsistent()
	}
	return version, nil
}

func anchoredReviewHistoryFloor(ctx context.Context, tx *sql.Tx, project string, floor int64) (int64, error) {
	published, err := publishedReviewHistoryFloor(ctx, tx, project, floor)
	if err != nil {
		return 0, err
	}
	var anchored bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_snapshots s JOIN review_workspace w USING(project_id)
 WHERE s.project_id=? AND s.revision=? AND s.revision<=w.revision)`, project, published).Scan(&anchored); err != nil {
		return 0, err
	}
	if !anchored {
		return 0, historyInconsistent()
	}
	return published, nil
}
