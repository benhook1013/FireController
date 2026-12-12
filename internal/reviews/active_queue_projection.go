package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewqueueprojection"
)

// ActiveQueueProjectionDomain owns the derived sparse active-page ordering.
const ActiveQueueProjectionDomain = reviewqueueprojection.Domain
const activeProjectionLegacyPrefix = "review_queue_membership:legacy_positions:"

type activeQueueProjectionWriter interface {
	HistoryQuery
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// EnsureActiveQueueProjectionSchema backfills after the owner selects and
// validates the final queue-membership representation. Install only together
// with authenticated inventory and atomic history-floor pruning.
func EnsureActiveQueueProjectionSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, ActiveQueueProjectionDomain)
}

// The authenticated, transactional projection owns queue rank.
const activeQueueProjectionPairs = `SELECT p.position,p.number FROM review_queue_pulls p
 WHERE p.project_id=?1 AND p.snapshot_id=?2 AND p.state='open' AND NOT EXISTS (
 SELECT 1 FROM review_retired_pulls r WHERE (r.project_id,r.snapshot_id,r.number)=(p.project_id,p.snapshot_id,p.number)
 ) ORDER BY p.position`

type activeQueuePair struct {
	Position int
	Number   int64
}

// Retain and link in the same transaction as the workspace writer. The exact
// historical read also serves backfill; it never occurs in the page handler.
func stageActiveQueueProjection(ctx context.Context, tx activeQueueProjectionWriter, project, snapshot string) error {
	return stageActiveQueueProjectionMode(ctx, tx, project, snapshot)
}

func stageActiveQueueProjectionMode(ctx context.Context, tx activeQueueProjectionWriter, project, snapshot string) error {
	pairs, err := readActiveQueuePairs(ctx, tx, activeQueueProjectionPairs, project, snapshot)
	if err != nil {
		return err
	}
	data, err := json.Marshal(pairs)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	version := hex.EncodeToString(sum[:])
	result, err := tx.ExecContext(ctx, `INSERT INTO review_active_queue_versions(project_id,id,member_count)
 VALUES(?,?,?) ON CONFLICT(project_id,id) DO NOTHING`, project, version, len(pairs))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 0 && n != 1 {
		return historyInconsistent()
	}
	var existing []activeQueuePair
	reactivating := false
	if n == 0 {
		// Reachable versions are immutable; refuse a mismatch. A retired version
		// can be partially collected, so prove its surviving prefix/subset before
		// filling missing rows from the complete authoritative writer input.
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT member_count,gc_pending FROM review_active_queue_versions WHERE project_id=? AND id=?", project, version).Scan(&count, &reactivating); err != nil {
			return err
		}
		if count != len(pairs) {
			return historyInconsistent()
		}
		existing, err = readActiveQueuePairs(ctx, tx, activeQueueProjectionRead, project, version, -1, len(pairs)+1)
		if err != nil {
			return err
		}
		if !reactivating && !slices.Equal(existing, pairs) {
			return historyInconsistent()
		}
	}
	if n == 1 || reactivating {
		if reactivating {
			var linked bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_active_queue_snapshots WHERE project_id=? AND version_id=?)`, project, version).Scan(&linked); err != nil {
				return err
			}
			if linked {
				return historyInconsistent()
			}
		}
		index := 0
		for _, pair := range pairs {
			if index < len(existing) && existing[index].Position <= pair.Position {
				if existing[index] != pair {
					return historyInconsistent()
				}
				index++
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO review_active_queue_positions VALUES(?,?,?,?)", project, version, pair.Position, pair.Number); err != nil {
				return err
			}
		}
		if index != len(existing) {
			return historyInconsistent()
		}
		if reactivating {
			result, err := tx.ExecContext(ctx, `UPDATE review_active_queue_versions SET gc_pending=0 WHERE project_id=? AND id=? AND gc_pending=1`, project, version)
			if err != nil {
				return err
			}
			if changed, err := result.RowsAffected(); err != nil || changed != 1 {
				return historyInconsistent()
			}
		}
	}

	_, err = tx.ExecContext(ctx, "INSERT INTO review_active_queue_snapshots VALUES(?,?,?)", project, snapshot, version)
	return err
}

func readActiveQueuePairs(ctx context.Context, tx HistoryQuery, query string, args ...any) ([]activeQueuePair, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pairs := []activeQueuePair{}
	last := -1
	for rows.Next() {
		var p activeQueuePair
		if err := rows.Scan(&p.Position, &p.Number); err != nil {
			return nil, err
		}
		if p.Position <= last || p.Number < 1 || p.Number > 2147483647 {
			return nil, historyInconsistent()
		}
		pairs = append(pairs, p)
		last = p.Position
	}
	return pairs, rows.Err()
}

// The caller must select a real pinned snapshot, then resolve its projection
// link explicitly. A missing link is inconsistency, not an empty projection.
const activeQueueProjectionRead = `SELECT position,number FROM review_active_queue_positions
 WHERE project_id=? AND version_id=? AND position>? ORDER BY position LIMIT ?`

// Exact historical fact read for a single returned pair. Check the immediate
// interval seek winner rather than walking older membership versions or
// falling back to workspace current. No valid row means disagreement.
// Source facts carry no rank: the projection owns it. Snapshots before the
// legacy-position cutoff (?5) still require their retained catalog placement.
const activeQueueProjectionFact = `SELECT v.number,v.title,v.head_sha,v.base_ref,v.ci_state,v.mergeability,?4,v.run_count
 FROM review_pull_memberships m JOIN review_pull_versions v
 ON (v.project_id,v.number,v.version_revision)=(m.project_id,m.number,m.version_revision)
 WHERE m.project_id=?1 AND m.number=?2 AND m.start_revision=(
  SELECT i.start_revision FROM review_pull_memberships i WHERE (i.project_id,i.number)=(?1,?2)
    AND i.start_revision<=?3 ORDER BY i.start_revision DESC LIMIT 1)
 AND (m.end_revision IS NULL OR m.end_revision>?3) AND (NOT ?5 OR m.position=?4)
 AND v.state='open' AND NOT EXISTS (
  SELECT 1 FROM review_retired_memberships r WHERE r.project_id=?1 AND r.number=?2 AND r.start_revision=(
    SELECT j.start_revision FROM review_retired_memberships j WHERE (j.project_id,j.number)=(?1,?2)
      AND j.start_revision<=?3 ORDER BY j.start_revision DESC LIMIT 1)
   AND (r.end_revision IS NULL OR r.end_revision>?3)
 )`

func activeQueueProjectedItems(ctx context.Context, tx *sql.Tx, project string, snapshot snapshotMeta, position, limit int) ([]ActiveQueueItem, bool, error) {
	var version string
	var count int
	err := tx.QueryRowContext(ctx, `SELECT v.id,v.member_count FROM review_active_queue_snapshots a
 JOIN review_active_queue_versions v ON (v.project_id,v.id)=(a.project_id,a.version_id)
 WHERE a.project_id=? AND a.snapshot_id=? AND v.gc_pending=0`, project, snapshot.SnapshotID).Scan(&version, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, historyInconsistent()
	}
	if err != nil {
		return nil, false, err
	}
	pairs, err := readActiveQueuePairs(ctx, tx, activeQueueProjectionRead, project, version, position, limit+1)
	if err != nil {
		return nil, false, err
	}
	if count < len(pairs) || position == -1 && len(pairs) < min(count, limit+1) {
		return nil, false, historyInconsistent()
	}
	var legacyPositions bool
	err = tx.QueryRowContext(ctx, "SELECT ?1<=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key=?2),0)", snapshot.Revision, activeProjectionLegacyPrefix+project).Scan(&legacyPositions)
	if err != nil {
		return nil, false, err
	}
	items := make([]ActiveQueueItem, 0, min(limit, len(pairs)))
	// Validate the lookahead as well: it is the sole authority for HasMore.
	for _, pair := range pairs {
		args := []any{project, pair.Number, snapshot.Revision, pair.Position}
		args = append(args, legacyPositions)

		row := tx.QueryRowContext(ctx, activeQueueProjectionFact, args...)
		item, err := scanActiveQueueItem(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, historyInconsistent()
		}
		if err != nil {
			return nil, false, err
		}
		if len(items) < limit {
			items = append(items, item)
		}
	}
	return items, len(pairs) > limit, nil
}

// Called after installing current references and queue membership in the same transaction. Presence of changed pull/retirement membership is conservative:
// a fact-only pull update may be rechecked, but unrelated writes are not.
func stageActiveQueueProjectionFromWriter(ctx context.Context, tx *sql.Tx, w *historySnapshotWrite, snapshot string, previousRevision int64) error {
	if previousRevision > 0 {
		// A saved canonical order can change without a pull-fact delta. Crossing
		// the legacy cursor cutoff also changes ranks in a fact-only snapshot.
		var same bool
		err := tx.QueryRowContext(ctx, `SELECT old.queue_version=next.queue_version AND ?3<>COALESCE((
    SELECT CAST(value AS INTEGER) FROM metadata WHERE key=?4),0)
  FROM review_snapshots base
  JOIN review_queue_snapshots old USING(project_id,snapshot_id)
  JOIN review_queue_snapshots next ON next.project_id=old.project_id AND next.snapshot_id=?1
  WHERE base.project_id=?2 AND base.revision=?3`, snapshot, w.project, previousRevision, activeProjectionLegacyPrefix+w.project).Scan(&same)
		if errors.Is(err, sql.ErrNoRows) {
			return historyInconsistent()
		}
		if err != nil {
			return err
		}
		if !same {
			return stageActiveQueueProjectionMode(ctx, tx, w.project, snapshot)
		}
	}

	if previousRevision == 0 {
		return stageActiveQueueProjection(ctx, tx, w.project, snapshot)
	}
	for _, change := range w.pending {
		if change.spec.current == historyPullRecord.current || change.spec.current == historyRetiredRecord.current {
			return stageActiveQueueProjection(ctx, tx, w.project, snapshot)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO review_active_queue_snapshots(project_id,snapshot_id,version_id)
	 SELECT old.project_id,?1,old.version_id FROM review_active_queue_snapshots old
  JOIN review_active_queue_versions v ON (v.project_id,v.id)=(old.project_id,old.version_id) AND v.gc_pending=0
	 JOIN review_snapshots base ON (base.project_id,base.snapshot_id)=(old.project_id,old.snapshot_id)
	 JOIN review_snapshots next ON next.project_id=old.project_id AND next.snapshot_id=?1
	 WHERE old.project_id=?2 AND base.revision=?3 AND next.revision=base.revision+1`, snapshot, w.project, previousRevision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return historyInconsistent()
	}
	return nil
}

// Exact snapshot correspondence for an independently authenticated database
// image. It deliberately detects omissions as well as forged included rows.
// Authentication and schema recognition remain the responsibility of backup.
func validateActiveQueueProjectionSnapshot(ctx context.Context, tx HistoryQuery, project, snapshot string) error {
	var id string
	var count int
	err := tx.QueryRowContext(ctx, `SELECT v.id,v.member_count FROM review_active_queue_snapshots link
	 JOIN review_active_queue_versions v ON (v.project_id,v.id)=(link.project_id,link.version_id)
	 WHERE link.project_id=? AND link.snapshot_id=? AND v.gc_pending=0`, project, snapshot).Scan(&id, &count)
	if err == sql.ErrNoRows {
		return historyInconsistent()
	}
	if err != nil {
		return err
	}
	expected, err := readActiveQueuePairs(ctx, tx, activeQueueProjectionPairs, project, snapshot)
	if err != nil {
		return err
	}
	if count != len(expected) {
		return historyInconsistent()
	}
	actual, err := readActiveQueuePairs(ctx, tx, activeQueueProjectionRead, project, id, -1, len(expected)+1)
	if err != nil {
		return err
	}
	if len(actual) != count || !slices.Equal(expected, actual) {
		return historyInconsistent()
	}
	data, err := json.Marshal(actual)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != id {
		return historyInconsistent()
	}
	return nil
}

// Verify the complete authenticated image in bounded keyset batches without
// holding an open rows handle across the individual snapshot checks. New
// signed images cannot omit links or retain unreachable eligibility versions.
func ValidateActiveQueueProjectionImage(ctx context.Context, q HistoryQuery) error {
	var invalid int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM review_active_queue_versions v
  WHERE (v.gc_pending=1) = EXISTS (
   SELECT 1 FROM review_active_queue_snapshots s WHERE (s.project_id,s.version_id)=(v.project_id,v.id)
  )
  OR (v.gc_pending=1 AND (
   SELECT count(*) FROM review_active_queue_positions p WHERE (p.project_id,p.version_id)=(v.project_id,v.id)
  )>v.member_count)
 )`).Scan(&invalid); err != nil {
		return err
	}
	if invalid != 0 {
		return historyInconsistent()
	}
	if err := validateArchivedProjectionVersions(ctx, q); err != nil {
		return err
	}
	return walkReadableProjectionSnapshots(ctx, q, func(project, snapshot string) error {
		return validateActiveQueueProjectionSnapshot(ctx, q, project, snapshot)
	})
}

// Below-floor links are inert. Their original facts might be gone; only
// versions with no readable links need separate structural/content checking.
func validateArchivedProjectionVersions(ctx context.Context, q HistoryQuery) error {
	type key struct {
		project, id string
		count       int64
	}
	var last key
	for {
		rows, err := q.QueryContext(ctx, `SELECT v.project_id,v.id,v.member_count
    FROM review_active_queue_versions v WHERE v.gc_pending=0 AND (v.project_id,v.id)>(?,?)
    AND NOT EXISTS (
      SELECT 1 FROM review_active_queue_snapshots a JOIN review_snapshots s USING(project_id,snapshot_id)
      WHERE (a.project_id,a.version_id)=(v.project_id,v.id)
      AND s.revision>=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='`+core.ReviewHistoryFloorPrefix+`'||s.project_id),0)
    ) ORDER BY v.project_id,v.id LIMIT 32`, last.project, last.id)
		if err != nil {
			return err
		}
		batch := make([]key, 0, 32)
		for rows.Next() {
			var k key
			if err := rows.Scan(&k.project, &k.id, &k.count); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, k)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, k := range batch {
			if err := validateActiveQueueVersionDigest(ctx, q, k.project, k.id, k.count); err != nil {
				return err
			}
		}
		last = batch[len(batch)-1]
	}
}

func validateActiveQueueVersionDigest(ctx context.Context, q HistoryQuery, project, id string, want int64) error {
	rows, err := q.QueryContext(ctx, `SELECT position,number FROM review_active_queue_positions WHERE project_id=? AND version_id=? ORDER BY position`, project, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	hash := sha256.New()
	_, _ = hash.Write([]byte("["))
	var n int64
	last := -1
	for rows.Next() {
		var p activeQueuePair
		if err := rows.Scan(&p.Position, &p.Number); err != nil {
			return err
		}
		if n >= want || p.Position <= last || p.Number < 1 || p.Number > 2147483647 {
			return historyInconsistent()
		}
		if n > 0 {
			_, _ = hash.Write([]byte(","))
		}
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, _ = hash.Write(data)
		n++
		last = p.Position
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, _ = hash.Write([]byte("]"))
	if n != want || hex.EncodeToString(hash.Sum(nil)) != id {
		return historyInconsistent()
	}
	return nil
}

// ActiveQueueBackupDerivationWindow bounds how many of each project's newest
// readable snapshots a backup re-derives from canonical history.
const ActiveQueueBackupDerivationWindow = 64

// ValidateActiveQueueProjectionBackup is the bounded backup-time check of the
// derived active-queue projection. Re-deriving every readable snapshot from
// history costs ~17 ms each and took over eight minutes on 30k live snapshots,
// longer than a whole managed backup may take. It keeps every structural and
// digest check: each readable snapshot links to a retained version, and every
// version's positions hash to its id and member count. Only the re-derivation
// against history is limited to each project's newest snapshots. The
// projection is derived data that the backfill can rebuild from history.
func ValidateActiveQueueProjectionBackup(ctx context.Context, q HistoryQuery) error {
	var invalid int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM review_active_queue_versions v
  WHERE (v.gc_pending=1) = EXISTS (
   SELECT 1 FROM review_active_queue_snapshots s WHERE (s.project_id,s.version_id)=(v.project_id,v.id)
  )
  OR (v.gc_pending=1 AND (
   SELECT count(*) FROM review_active_queue_positions p WHERE (p.project_id,p.version_id)=(v.project_id,v.id)
  )>v.member_count)
 ) OR EXISTS(
  SELECT 1 FROM review_snapshots s
  WHERE s.revision>=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='`+core.ReviewHistoryFloorPrefix+`'||s.project_id),0)
  AND NOT EXISTS (
   SELECT 1 FROM review_active_queue_snapshots l JOIN review_active_queue_versions v ON (v.project_id,v.id)=(l.project_id,l.version_id)
   WHERE l.project_id=s.project_id AND l.snapshot_id=s.snapshot_id AND v.gc_pending=0
  )
 )`).Scan(&invalid); err != nil {
		return err
	}
	if invalid != 0 {
		return historyInconsistent()
	}
	type key struct {
		project, id string
		count       int64
	}
	var versions []key
	rows, err := q.QueryContext(ctx, `SELECT project_id,id,member_count FROM review_active_queue_versions WHERE gc_pending=0 ORDER BY project_id,id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.project, &k.id, &k.count); err != nil {
			rows.Close()
			return err
		}
		versions = append(versions, k)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, k := range versions {
		if err := validateActiveQueueVersionDigest(ctx, q, k.project, k.id, k.count); err != nil {
			return err
		}
	}
	type pointer struct{ project, id string }
	var recent []pointer
	rows, err = q.QueryContext(ctx, `SELECT project_id,snapshot_id FROM (
  SELECT s.project_id,s.snapshot_id,row_number() OVER (PARTITION BY s.project_id ORDER BY s.revision DESC,s.snapshot_id DESC) AS rank
  FROM review_snapshots s
  WHERE s.revision>=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='`+core.ReviewHistoryFloorPrefix+`'||s.project_id),0)
 ) WHERE rank<=? ORDER BY project_id,snapshot_id`, ActiveQueueBackupDerivationWindow)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p pointer
		if err := rows.Scan(&p.project, &p.id); err != nil {
			rows.Close()
			return err
		}
		recent = append(recent, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, p := range recent {
		if err := validateActiveQueueProjectionSnapshot(ctx, q, p.project, p.id); err != nil {
			return err
		}
	}
	return nil
}

func walkReadableProjectionSnapshots(ctx context.Context, q HistoryQuery, fn func(project, snapshot string) error) error {
	type pointer struct{ project, id string }
	var after pointer
	for {
		rows, err := q.QueryContext(ctx, `SELECT project_id,snapshot_id FROM review_snapshots
		 WHERE (project_id,snapshot_id)>(?,?)
 AND revision>=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='`+core.ReviewHistoryFloorPrefix+`'||review_snapshots.project_id),0)
 ORDER BY project_id,snapshot_id LIMIT 32`, after.project, after.id)
		if err != nil {
			return err
		}
		batch := make([]pointer, 0, 32)
		for rows.Next() {
			var p pointer
			if err := rows.Scan(&p.project, &p.id); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, p)
		}
		err = rows.Err()
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, p := range batch {
			if err := fn(p.project, p.id); err != nil {
				return err
			}
		}
		after = batch[len(batch)-1]
	}
}
