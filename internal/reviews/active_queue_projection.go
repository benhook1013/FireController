package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewqueueprojection"
	"github.com/benhook1013/FireController/internal/reviewsize"
	"net/http"
	"strconv"
)

// ActiveQueueProjectionDomain owns the derived sparse active-page ordering.
const ActiveQueueProjectionDomain = reviewqueueprojection.Domain
const activeProjectionCanonicalStamp = "review_queue_membership:active"
const activeProjectionLegacyPrefix = "review_queue_membership:legacy_positions:"

type activeQueueProjectionWriter interface {
	HistoryQuery
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func activeQueueProjectionEnabled(ctx context.Context, q HistoryQuery) (bool, error) {
	return reviewqueueprojection.Enabled(ctx, q)
}

func activeQueueProjectionCanonical(ctx context.Context, q HistoryQuery) (bool, error) {
	var canonical bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM metadata WHERE key=? AND value='1')", activeProjectionCanonicalStamp).Scan(&canonical)
	return canonical, err
}

// EnsureActiveQueueProjectionSchema backfills after the owner selects and
// validates the final queue-membership representation. Install only together
// with authenticated inventory and atomic history-floor pruning.
func EnsureActiveQueueProjectionSchema(ctx context.Context, store *core.Store) error {
	return ensureActiveQueueProjectionSchema(ctx, store, false)
}

// Carry the exact optional-absence sentinel through schema storage error
// normalization. Only the installed-only entry point handles it as success.
var errActiveQueueProjectionAbsent = core.Fail("active_queue_projection_absent", "Active queue projection is not installed.", http.StatusInternalServerError)

// MigrateInstalledActiveQueueProjectionSchema prepares already-enabled
// projections before serving, without selecting the optional layout for a
// workspace where it was never installed. Reject partial or invalid layouts.
func MigrateInstalledActiveQueueProjectionSchema(ctx context.Context, store *core.Store) error {
	err := ensureActiveQueueProjectionSchema(ctx, store, true)
	if errors.Is(err, errActiveQueueProjectionAbsent) {
		return nil
	}
	return err
}

func ensureActiveQueueProjectionSchema(ctx context.Context, store *core.Store, installedOnly bool) error {
	var predecessor int
	return store.EnsureSchemaWithCompatibility(ctx, ActiveQueueProjectionDomain,
		[][]string{activeQueueProjectionDDL, activeQueueProjectionRevisionMigration(), activeQueueProjectionTreeDDL},
		func(ctx context.Context, conn *sql.Conn, version int) error {
			predecessor = version
			if err := ValidateActiveQueueProjectionLayout(ctx, conn, version != 0); err != nil {
				return err
			}
			if version >= 3 {
				if err := validateActiveQueueProjectionObjects(ctx, conn, version); err != nil {
					return err
				}
			}
			if version > 0 && version < 3 {
				// Validate projection-owned artifacts before any migration can
				// rewrite legacy position rows or backfill snapshot revisions.
				if err := validateActiveQueueProjectionPredecessor(ctx, conn, version); err != nil {
					return err
				}
			}
			if installedOnly && version == 0 {
				// Stop inside the exclusive compatibility transaction before
				// writing any optional DDL or version metadata.
				return errActiveQueueProjectionAbsent
			}
			return nil
		}, func(ctx context.Context, conn *sql.Conn) error {
			canonical, err := activeQueueProjectionCanonical(ctx, conn)
			if err != nil {
				return err
			}
			if predecessor > 0 {
				if err := validateActiveQueueFlatImage(ctx, conn, canonical, "2"); err != nil {
					return err
				}
				return migrateActiveQueueTree(ctx, conn, canonical)
			}
			return walkReadableProjectionSnapshots(ctx, conn, func(project, snapshot string) error {
				return stageActiveQueueProjectionMode(ctx, conn, project, snapshot, canonical)
			})
		})
}

func validateActiveQueueProjectionPredecessor(ctx context.Context, q HistoryQuery, version int) error {
	if err := validateActiveQueueProjectionObjects(ctx, q, version); err != nil {
		return err
	}
	var damaged bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check('review_active_queue_versions'))
   OR EXISTS(SELECT 1 FROM pragma_foreign_key_check('review_active_queue_positions'))
   OR EXISTS(SELECT 1 FROM pragma_foreign_key_check('review_active_queue_snapshots'))`).Scan(&damaged)
	if err != nil {
		return err
	}
	if damaged {
		return historyInconsistent()
	}
	return nil
}

func validateActiveQueueProjectionObjects(ctx context.Context, q HistoryQuery, version int) error {
	var malformed bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM sqlite_schema
 WHERE tbl_name IN ('review_active_queue_versions','review_active_queue_positions','review_active_queue_snapshots')
   AND sql IS NOT NULL AND name NOT IN ('review_active_queue_versions','review_active_queue_positions',
       'review_active_queue_snapshots','review_active_queue_snapshot_versions','review_active_queue_gc_versions')
   AND (?1<2 OR name<>'review_active_queue_snapshot_revision')
 )`, version).Scan(&malformed)
	if err != nil {
		return err
	}
	if malformed {
		return historyInconsistent()
	}
	return nil
}

const projectionSnapshotRevisionColumn = "snapshot_revision INTEGER NOT NULL DEFAULT 0 CHECK(snapshot_revision>=0)"
const projectionSnapshotRevisionIndex = `CREATE UNIQUE INDEX review_active_queue_snapshot_revision ON review_active_queue_snapshots(project_id,snapshot_revision)`

func activeQueueProjectionRevisionMigration() []string {
	return []string{
		"ALTER TABLE review_active_queue_snapshots ADD COLUMN " + projectionSnapshotRevisionColumn,
		`UPDATE review_active_queue_snapshots AS a SET snapshot_revision=(SELECT s.revision FROM review_snapshots s WHERE (s.project_id,s.snapshot_id)=(a.project_id,a.snapshot_id))`,
		projectionSnapshotRevisionIndex,
	}
}

var activeQueueProjectionDDL = []string{
	`CREATE TABLE review_active_queue_versions (
 project_id TEXT NOT NULL REFERENCES projects(id),
 id TEXT NOT NULL CHECK(length(id)=64),
 member_count INTEGER NOT NULL CHECK(member_count>=0),
 gc_pending INTEGER NOT NULL DEFAULT 0 CHECK(gc_pending IN (0,1)),
 PRIMARY KEY(project_id,id)
) WITHOUT ROWID`,
	`CREATE TABLE review_active_queue_positions (
 project_id TEXT NOT NULL,
 version_id TEXT NOT NULL,
 position INTEGER NOT NULL CHECK(position>=0),
 number INTEGER NOT NULL CHECK(number>0 AND number<=2147483647),
 PRIMARY KEY(project_id,version_id,position),
 UNIQUE(project_id,version_id,number),
 FOREIGN KEY(project_id,version_id) REFERENCES review_active_queue_versions(project_id,id) ON DELETE CASCADE
) WITHOUT ROWID`,
	`CREATE TABLE review_active_queue_snapshots (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 version_id TEXT NOT NULL,
 PRIMARY KEY(project_id,snapshot_id),
 FOREIGN KEY(project_id,snapshot_id) REFERENCES review_snapshots(project_id,snapshot_id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,version_id) REFERENCES review_active_queue_versions(project_id,id)
) WITHOUT ROWID`,
	`CREATE INDEX review_active_queue_snapshot_versions ON review_active_queue_snapshots(project_id,version_id)`,
	`CREATE INDEX review_active_queue_gc_versions ON review_active_queue_versions(project_id,gc_pending,id)`,
}

const activeQueueProjectionHistoricalPairs = `SELECT p.position,p.number FROM review_pulls p
 WHERE p.project_id=?1 AND p.snapshot_id=?2 AND p.state='open' AND p.delivery_selected=1 AND NOT EXISTS (
 SELECT 1 FROM review_retired_pulls r WHERE (r.project_id,r.snapshot_id,r.number)=(p.project_id,p.snapshot_id,p.number)
 ) ORDER BY p.position`

// The writer has installed these exact references and advanced the workspace
// in the same transaction. On this path the historical branch of the public
// read view cannot contribute rows, including in its retirement check.
const activeQueueProjectionCurrentPairs = `SELECT c.position,c.number FROM review_workspace w
 CROSS JOIN review_current_pulls c ON c.project_id=w.project_id
 CROSS JOIN review_pull_memberships m ON (m.project_id,m.number,m.start_revision,m.position)=(c.project_id,c.number,c.start_revision,c.position)
 CROSS JOIN review_pull_versions v ON (v.project_id,v.number,v.version_revision)=(m.project_id,m.number,m.version_revision)
 WHERE w.project_id=?1 AND w.snapshot_id=?2 AND v.state='open' AND v.delivery_selected=1 AND NOT EXISTS (
 SELECT 1 FROM review_current_retired r WHERE (r.project_id,r.number)=(c.project_id,c.number)
 ) ORDER BY c.position`

type activeQueuePair = reviewqueueprojection.Pair

// Retain and link in the same transaction as the workspace writer. The exact
// historical read also serves backfill; it never occurs in the page handler.
func stageActiveQueueProjection(ctx context.Context, tx activeQueueProjectionWriter, project, snapshot string) error {
	canonical, err := activeQueueProjectionCanonical(ctx, tx)
	if err != nil {
		return err
	}
	return stageActiveQueueProjectionMode(ctx, tx, project, snapshot, canonical)
}

func stageActiveQueueProjectionMode(ctx context.Context, tx activeQueueProjectionWriter, project, snapshot string, canonical bool) error {
	eligible := activeQueueProjectionHistoricalPairs
	if canonical {
		eligible = activeQueueProjectionCanonicalPairs
	}
	return stageActiveQueueProjectionPairs(ctx, tx, project, snapshot, eligible)
}

func stageActiveQueueProjectionPairs(ctx context.Context, tx activeQueueProjectionWriter, project, snapshot, eligible string) error {
	pairs, err := readActiveQueuePairs(ctx, tx, eligible, project, snapshot)
	if err != nil {
		return err
	}
	data, err := json.Marshal(pairs)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	version := hex.EncodeToString(sum[:])
	tree, err := activeQueueTreeEnabled(ctx, tx)
	if err != nil {
		return err
	}
	if tree {
		return stageActiveQueueTree(ctx, tx, project, snapshot, version, pairs)
	}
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
		// Reachable versions are immutable; refuse a mismatch. Survivors of
		// an unlinked pending version have no authority over new publication.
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
			if linked || len(existing) > len(pairs) {
				return historyInconsistent()
			}
			// Retained images validate pending rows for shape, not digest.
			// Rebuild mismatched, unreachable survivors from the complete
			// input authenticated by the version ID; do not reuse those rows.
			// The prior bounded read proves the delete size is at most len(pairs).
			if !activeQueuePairsSubset(existing, pairs) {
				result, err := tx.ExecContext(ctx, "DELETE FROM review_active_queue_positions WHERE project_id=? AND version_id=?", project, version)
				if err != nil {
					return err
				}
				removed, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if removed != int64(len(existing)) {
					return historyInconsistent()
				}
				existing = nil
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

	res, err := tx.ExecContext(ctx, `INSERT INTO review_active_queue_snapshots(project_id,snapshot_id,version_id,snapshot_revision)
    SELECT project_id,snapshot_id,?,revision FROM review_snapshots WHERE project_id=? AND snapshot_id=?`, version, project, snapshot)
	if err != nil {
		return err
	}
	added, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if added != 1 {
		return historyInconsistent()
	}
	return nil
}

// activeQueuePairsSubset checks ordered sparse survivors against canonical pairs.
func activeQueuePairsSubset(survivors, canonical []activeQueuePair) bool {
	for _, pair := range canonical {
		if len(survivors) != 0 && pair == survivors[0] {
			survivors = survivors[1:]
		}
	}
	return len(survivors) == 0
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
const activeQueueProjectionFact = `SELECT v.number,v.title,v.head_sha,v.base_ref,v.ci_state,v.mergeability,m.position,v.run_count
 FROM review_pull_memberships m JOIN review_pull_versions v
 ON (v.project_id,v.number,v.version_revision)=(m.project_id,m.number,m.version_revision)
 WHERE m.project_id=?1 AND m.number=?2 AND m.start_revision=(
  SELECT i.start_revision FROM review_pull_memberships i WHERE (i.project_id,i.number)=(?1,?2)
    AND i.start_revision<=?3 ORDER BY i.start_revision DESC LIMIT 1)
 AND (m.end_revision IS NULL OR m.end_revision>?3) AND m.position=?4
 AND v.state='open' AND v.delivery_selected=1 AND NOT EXISTS (
  SELECT 1 FROM review_retired_memberships r WHERE r.project_id=?1 AND r.number=?2 AND r.start_revision=(
    SELECT j.start_revision FROM review_retired_memberships j WHERE (j.project_id,j.number)=(?1,?2)
      AND j.start_revision<=?3 ORDER BY j.start_revision DESC LIMIT 1)
   AND (r.end_revision IS NULL OR r.end_revision>?3)
 )`

// Canonical source facts do not contain a delivery-selection bit. The
// authenticated, transactional projection owns canonical rank; the selected
// exact fact and retirement loser checks remain independent. Legacy
// canonical snapshots still require their old retained catalog placement.
var activeQueueProjectionCanonicalFact = strings.Replace(strings.Replace(activeQueueProjectionFact,
	"v.mergeability,m.position,v.run_count", "v.mergeability,?4,v.run_count", 1),
	`AND m.position=?4
 AND v.state='open' AND v.delivery_selected=1`,
	`AND (NOT ?5 OR m.position=?4)
 AND v.state='open'`, 1)

func activeQueueProjectedItems(ctx context.Context, tx *sql.Tx, project string, snapshot snapshotMeta, position, limit int, consumed *int) ([]ActiveQueueItem, bool, error) {
	var version string
	var count int
	err := tx.QueryRowContext(ctx, `SELECT v.id,v.member_count FROM review_active_queue_snapshots a
 JOIN review_active_queue_versions v ON (v.project_id,v.id)=(a.project_id,a.version_id)
 WHERE a.project_id=? AND a.snapshot_id=? AND a.snapshot_revision=? AND v.gc_pending=0`, project, snapshot.SnapshotID, snapshot.Revision).Scan(&version, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, historyInconsistent()
	}
	if err != nil {
		return nil, false, err
	}
	if *consumed < 0 {
		// One compatibility read for a signed position-only cursor. Subsequent
		// pages carry the count and seek directly, without prefix rescans.
		rank, err := activeQueueProjectionRank(ctx, tx, project, version, position)
		if err != nil {
			return nil, false, err
		}
		*consumed = rank
	}
	if *consumed > count || (position >= 0 && *consumed == 0) {
		return nil, false, historyInconsistent()
	}

	pairs, err := readActiveQueueVersion(ctx, tx, project, version, position, limit+1)
	if err != nil {
		return nil, false, err
	}
	if len(pairs) != min(count-*consumed, limit+1) {
		return nil, false, historyInconsistent()
	}
	canonical, err := activeQueueProjectionCanonical(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	fact := activeQueueProjectionFact
	var legacyPositions bool
	if canonical {
		fact = activeQueueProjectionCanonicalFact
		err = tx.QueryRowContext(ctx, "SELECT ?1<=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key=?2),0)", snapshot.Revision, activeProjectionLegacyPrefix+project).Scan(&legacyPositions)
		if err != nil {
			return nil, false, err
		}
	}
	items := make([]ActiveQueueItem, 0, min(limit, len(pairs)))
	// Validate the lookahead as well: it is the sole authority for HasMore.
	for _, pair := range pairs {
		args := []any{project, pair.Number, snapshot.Revision, pair.Position}
		if canonical {
			args = append(args, legacyPositions)
		}
		row := tx.QueryRowContext(ctx, fact, args...)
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

// Small isolated lifecycle tests use a complete GC statement only for proof
// fixture setup. Retention always uses the explicitly bounded API above.
const activeQueueProjectionGC = `DELETE FROM review_active_queue_versions
 WHERE project_id=?1 AND id=?2 AND NOT EXISTS (
 SELECT 1 FROM review_active_queue_snapshots WHERE project_id=?1 AND version_id=?2)`

// Called after installing current references and queue membership in the same transaction.
// A pull-fact change reuses the projection only when indexed exact membership
// reads prove its position and eligibility unchanged.
func stageActiveQueueProjectionFromWriter(ctx context.Context, tx *sql.Tx, w *historySnapshotWrite, snapshot string, previousRevision int64) error {
	canonical, err := activeQueueProjectionCanonical(ctx, tx)
	if err != nil {
		return err
	}
	if canonical && previousRevision > 0 {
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
			return stageActiveQueueProjectionMode(ctx, tx, w.project, snapshot, true)
		}
	}

	stageChanged := func() error {
		if canonical {
			return stageActiveQueueProjectionMode(ctx, tx, w.project, snapshot, true)
		}
		return stageActiveQueueProjectionPairs(ctx, tx, w.project, snapshot, activeQueueProjectionCurrentPairs)
	}
	if previousRevision == 0 {
		return stageChanged()
	}
	for _, change := range w.pending {
		switch change.spec.current {
		case historyRetiredRecord.current:
			return stageChanged()
		case historyPullRecord.current:
			if len(change.keys) != 1 {
				return historyInconsistent()
			}
			earlier, err := activeProjectionPlacement(ctx, tx, w.project, change.keys[0], previousRevision, canonical)
			if err != nil {
				return err
			}
			next, err := activeProjectionPlacement(ctx, tx, w.project, change.keys[0], w.revision, canonical)
			if err != nil {
				return err
			}
			if earlier != next {
				return stageChanged()
			}
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO review_active_queue_snapshots(project_id,snapshot_id,version_id,snapshot_revision)
	 SELECT old.project_id,?1,old.version_id,next.revision FROM review_active_queue_snapshots old
  JOIN review_active_queue_versions v ON (v.project_id,v.id)=(old.project_id,old.version_id) AND v.gc_pending=0
	 JOIN review_snapshots base ON (base.project_id,base.snapshot_id)=(old.project_id,old.snapshot_id)
	 JOIN review_snapshots next ON next.project_id=old.project_id AND next.snapshot_id=?1
	 WHERE old.project_id=?2 AND base.revision=?3 AND next.revision=base.revision+1 AND old.snapshot_revision=base.revision`, snapshot, w.project, previousRevision)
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

// Only the latest membership at the exact revision can contribute a
// position. Closed, omitted and report-only pulls have no active placement.
func activeProjectionPlacement(ctx context.Context, tx *sql.Tx, project string, number any, revision int64, canonical bool) (int, error) {
	var position int
	err := tx.QueryRowContext(ctx, `SELECT m.position FROM review_pull_memberships m
	JOIN review_pull_versions v ON (v.project_id,v.number,v.version_revision)=(m.project_id,m.number,m.version_revision)
	WHERE m.project_id=?1 AND m.number=?2 AND m.start_revision=(
	 SELECT start_revision FROM review_pull_memberships
	 WHERE project_id=?1 AND number=?2 AND start_revision<=?3
	 ORDER BY start_revision DESC LIMIT 1)
	AND (m.end_revision IS NULL OR m.end_revision>?3) AND v.state='open' AND (?4 OR v.delivery_selected=1)`,
		project, number, revision, canonical).Scan(&position)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	return position, err
}

// Exact snapshot correspondence for an independently authenticated database
// image. It deliberately detects omissions as well as forged included rows.
// Authentication and schema recognition remain the responsibility of backup.
func validateActiveQueueProjectionSnapshot(ctx context.Context, tx HistoryQuery, project, snapshot string, canonical bool) error {
	tree, err := activeQueueTreeEnabled(ctx, tx)
	if err != nil {
		return err
	}
	return validateActiveQueueProjectionSnapshotLayout(ctx, tx, project, snapshot, canonical, tree)
}

func validateActiveQueueProjectionSnapshotLayout(ctx context.Context, tx HistoryQuery, project, snapshot string, canonical, tree bool) error {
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
	eligible := activeQueueProjectionHistoricalPairs
	if canonical {
		// Valid only after the caller has independently verified the canonical
		// queue membership schema, content and legacy position cutoff.
		eligible = activeQueueProjectionCanonicalPairs
	}
	expected, err := readActiveQueuePairs(ctx, tx, eligible, project, snapshot)
	if err != nil {
		return err
	}
	if count != len(expected) {
		return historyInconsistent()
	}
	var actual []activeQueuePair
	if tree {
		actual, err = readTreeQueueVersion(ctx, tx, project, id, -1, len(expected)+1)
	} else {
		actual, err = readActiveQueuePairs(ctx, tx, activeQueueProjectionRead, project, id, -1, len(expected)+1)
	}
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

// Canonical develop's view owns the legacy-position cutoff and normal rank;
// only use it on a physically validated canonical queue membership layout.
var activeQueueProjectionCanonicalPairs = strings.Replace(strings.Replace(
	activeQueueProjectionHistoricalPairs, "FROM review_pulls p", "FROM review_queue_pulls p", 1),
	" AND p.delivery_selected=1", "", 1)

// The signed inventory owner must authenticate the envelope, validate exact
// domain stamps and require ordinary foreign_key_check before this helper.
// Predecessors must not carry a partially installed projection.
func ValidateActiveQueueProjectionLayout(ctx context.Context, q HistoryQuery, present bool) error {
	keys := [][2]string{{"table", "review_active_queue_versions"},
		{"table", "review_active_queue_positions"}, {"table", "review_active_queue_snapshots"},
		{"index", "review_active_queue_snapshot_versions"}, {"index", "review_active_queue_gc_versions"}}
	defs := append([]string(nil), activeQueueProjectionDDL...)
	var stamp string
	if present {
		if err := q.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:review_active_queue_projection'`).Scan(&stamp); err != nil {
			return err
		}
		switch stamp {
		case "1":
		case "2", "3":
			defs[2] = strings.Replace(defs[2], "version_id TEXT NOT NULL,", "version_id TEXT NOT NULL, "+projectionSnapshotRevisionColumn+",", 1)
		default:
			return historyInconsistent()
		}
	}
	const revisionIndex = "review_active_queue_snapshot_revision"
	var index string
	e := q.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='index' AND name=?`, revisionIndex).Scan(&index)
	if present && (stamp == "2" || stamp == "3") {
		if e != nil || reviewSchemaDefinition(index) != reviewSchemaDefinition(projectionSnapshotRevisionIndex) {
			return historyInconsistent()
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return historyInconsistent()
	} else if err := requireAvailableActiveQueueName(ctx, q, revisionIndex); err != nil {
		return err
	}

	if err := validateActiveQueueTreeLayout(ctx, q, stamp == "3"); err != nil {
		return err
	}
	for i, key := range keys {
		var kind, statement string
		err := q.QueryRowContext(ctx, "SELECT type,sql FROM sqlite_schema WHERE name=?", key[1]).Scan(&kind, &statement)
		if err == sql.ErrNoRows && !present {
			if err := requireAvailableActiveQueueName(ctx, q, key[1]); err != nil {
				return err
			}
			continue
		}
		if err == sql.ErrNoRows {
			return historyInconsistent()
		}
		if err != nil {
			return err
		}
		if !present || kind != key[0] || reviewSchemaDefinition(statement) != reviewSchemaDefinition(defs[i]) {
			return historyInconsistent()
		}
	}
	return nil
}

// A legally absent projection name must be free in SQLite's shared table,
// index and view namespace. Installed objects still require exact definitions.
func requireAvailableActiveQueueName(ctx context.Context, q HistoryQuery, name string) error {
	var occupied bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
 WHERE type IN ('table','index','view') AND name COLLATE NOCASE = ?)`, name).Scan(&occupied); err != nil {
		return err
	}
	if occupied {
		return historyInconsistent()
	}
	return nil
}

// Verify the complete authenticated image in bounded keyset batches without
// holding an open rows handle across the individual snapshot checks. New
// signed images cannot omit links or retain unreachable eligibility versions.
func ValidateActiveQueueProjectionImage(ctx context.Context, q HistoryQuery, canonical bool) error {
	var stamp string
	if err := q.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:review_active_queue_projection'`).Scan(&stamp); err != nil {
		return err
	}
	if stamp == "3" {
		if err := validateActiveQueueTreeImage(ctx, q); err != nil {
			return err
		}
	}
	return validateActiveQueueFlatImage(ctx, q, canonical, stamp)
}

func validateActiveQueueFlatImage(ctx context.Context, q HistoryQuery, canonical bool, stamp string) error {
	var invalid int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM review_active_queue_versions v
  WHERE (v.gc_pending=1) = EXISTS (
   SELECT 1 FROM review_active_queue_snapshots s WHERE (s.project_id,s.version_id)=(v.project_id,v.id)
  )
  OR (v.gc_pending=1 AND (
   (SELECT count(*) FROM review_active_queue_positions p WHERE (p.project_id,p.version_id)=(v.project_id,v.id))>v.member_count
   OR EXISTS(SELECT 1 FROM review_active_queue_positions p WHERE (p.project_id,p.version_id)=(v.project_id,v.id)
    AND (typeof(p.position)<>'integer' OR typeof(p.number)<>'integer'))
  ))
 )`).Scan(&invalid); err != nil {
		return err
	}
	if invalid != 0 {
		return historyInconsistent()
	}
	if stamp == "2" || stamp == "3" {
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(
      SELECT 1 FROM review_active_queue_snapshots a LEFT JOIN review_snapshots s USING(project_id,snapshot_id)
      WHERE a.snapshot_revision IS NOT s.revision OR a.snapshot_revision<1
    )`).Scan(&invalid); err != nil {
			return err
		}
		if invalid != 0 {
			return historyInconsistent()
		}

	} else if stamp != "1" {
		return historyInconsistent()
	}

	if err := validateArchivedProjectionVersions(ctx, q, stamp == "3"); err != nil {
		return err
	}
	return walkReadableProjectionSnapshots(ctx, q, func(project, snapshot string) error {
		return validateActiveQueueProjectionSnapshotLayout(ctx, q, project, snapshot, canonical, stamp == "3")
	})
}

// Below-floor links are inert. Their original facts might be gone; only
// versions with no readable links need separate structural/content checking.
func validateArchivedProjectionVersions(ctx context.Context, q HistoryQuery, tree bool) error {
	type key struct {
		project, id string
		count       int64
	}
	var last key
	for {
		rows, err := q.QueryContext(ctx, `SELECT v.project_id,v.id,v.member_count
    FROM review_active_queue_versions v WHERE (v.gc_pending=0 OR ?) AND (v.project_id,v.id)>(?,?)
    AND NOT EXISTS (
      SELECT 1 FROM review_active_queue_snapshots a JOIN review_snapshots s USING(project_id,snapshot_id)
      WHERE (a.project_id,a.version_id)=(v.project_id,v.id)
      AND s.revision>=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='`+core.ReviewHistoryFloorPrefix+`'||s.project_id),0)
    ) ORDER BY v.project_id,v.id LIMIT 32`, tree, last.project, last.id)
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
			if tree {
				if err := validateActiveQueueTreeVersionDigest(ctx, q, k.project, k.id, k.count); err != nil {
					return err
				}
			} else if err := validateActiveQueueVersionDigest(ctx, q, k.project, k.id, k.count); err != nil {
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

// ActiveQueueResponse is a snapshot-bound status view, not review admission.
type ActiveQueueResponse struct {
	ProjectID  string            `json:"project_id"`
	Configured bool              `json:"configured"`
	SnapshotID string            `json:"snapshot_id"`
	Revision   int64             `json:"revision"`
	Items      []ActiveQueueItem `json:"items"`
	Cursor     string            `json:"cursor,omitempty"`
	HasMore    bool              `json:"has_more"`
}
type ActiveQueueItem struct {
	ReviewSize   *reviewsize.Assessment `json:"review_size,omitempty"`
	Number       int64                  `json:"number"`
	Title        string                 `json:"title"`
	HeadSHA      string                 `json:"head_sha"`
	BaseRef      string                 `json:"base_ref"`
	CIState      string                 `json:"ci_state"`
	Mergeability string                 `json:"mergeability"`
	Position     int                    `json:"position"`
	RunCount     int64                  `json:"run_count"`
}

func activeQueue(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if len(r.URL.RawQuery) > 4096 {
			core.WriteError(w, validationError("The query exceeds its bounded size."))
			return
		}
		query, err := core.QueryKeys(r, "validation_failed", "limit", "cursor")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		limit, err := core.PageLimit(r)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if _, present := query["limit"]; !present {
			limit = 5
		}
		const filter = "reviews.queue.active:v1"
		after, err := store.ParseCursor(scope, filter, query.Get("cursor"))
		if err != nil {
			core.WriteError(w, err)
			return
		}
		snapshot, position, consumed, err := decodeActiveQueuePosition(after)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		out := ActiveQueueResponse{ProjectID: scope.ProjectID, Items: make([]ActiveQueueItem, 0, limit)}
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			meta, found, err := selectSnapshot(ctx, tx, scope.ProjectID, snapshot)
			if err != nil {
				return err
			}
			if !found {
				if snapshot != "" {
					return notFound("The review snapshot is unavailable.")
				}
				return nil
			}
			out.Configured, out.SnapshotID, out.Revision = true, meta.SnapshotID, meta.Revision
			enabled, err := activeQueueProjectionEnabled(ctx, tx)
			if err != nil {
				return err
			}
			if enabled {
				out.Items, out.HasMore, err = activeQueueProjectedItems(ctx, tx, scope.ProjectID, meta, position, limit, &consumed)
				if err != nil {
					return err
				}
			} else {
				// Filter before LIMIT, preserving original queue positions and excluding
				// retired entries without reading run previews, bodies or archives.
				rows, err := tx.QueryContext(ctx, `SELECT p.number,p.title,p.head_sha,p.base_ref,p.ci_state,p.mergeability,p.position,p.run_count FROM review_pulls p WHERE p.project_id=? AND p.snapshot_id=? AND p.delivery_selected=1 AND p.state='open' AND p.position>? AND NOT EXISTS (SELECT 1 FROM review_retired_pulls retired WHERE retired.project_id=p.project_id AND retired.snapshot_id=p.snapshot_id AND retired.number=p.number) ORDER BY p.position LIMIT ?`, scope.ProjectID, meta.SnapshotID, position, limit+1)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					item, err := scanActiveQueueItem(rows)
					if err != nil {
						return err
					}
					if len(out.Items) > 0 && item.Position <= out.Items[len(out.Items)-1].Position {
						return historyInconsistent()
					}
					if len(out.Items) == limit {
						out.HasMore = true
						break
					}
					out.Items = append(out.Items, item)
				}
				if err := rows.Err(); err != nil {
					return err
				}
			}

			attachActiveQueueReviewSizes(ctx, tx, scope.ProjectID, meta.SnapshotID, out.Items)
			if out.HasMore {
				next := encodePosition(meta.SnapshotID, out.Items[len(out.Items)-1].Position)
				if enabled {
					next += "|" + strconv.Itoa(consumed+len(out.Items))
				}
				out.Cursor = store.Cursor(scope, filter, next)
			}
			return nil
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, out)
	}
}

func attachActiveQueueReviewSizes(ctx context.Context, tx *sql.Tx, project, snapshot string, items []ActiveQueueItem) {
	if len(items) == 0 {
		return
	}
	sizeCtx, cancel := optionalReviewSizeContext(ctx)
	if sizeCtx == nil {
		return
	}
	defer cancel()
	limits, err := readSizeLimits(sizeCtx, tx, project)
	for i := range items {
		item := &items[i]
		if err != nil {
			item.ReviewSize = reviewsize.Unavailable(item.Number)
			continue
		}
		item.ReviewSize = reviewSizeWithLimits(sizeCtx, tx, project, snapshot, item.Number, "", limits)
	}
}

// scanActiveQueueItem keeps the wire-level fact checks identical across the
// predecessor renderer and the indexed renderer.
func scanActiveQueueItem(row interface{ Scan(...any) error }) (ActiveQueueItem, error) {
	var item ActiveQueueItem
	err := row.Scan(&item.Number, &item.Title, &item.HeadSHA, &item.BaseRef, &item.CIState, &item.Mergeability, &item.Position, &item.RunCount)
	if err != nil {
		return ActiveQueueItem{}, err
	}
	if item.Number < 1 || item.Number > 2147483647 || !validText(item.Title, 500, true) || !validSHA(item.HeadSHA) || !validText(item.BaseRef, 256, false) || !oneOf(item.CIState, "unknown", "pending", "success", "failure", "not_required") || !oneOf(item.Mergeability, "unknown", "mergeable", "conflicting") || item.Position < 0 || item.RunCount < 0 {
		return ActiveQueueItem{}, historyInconsistent()
	}
	return item, nil
}

// A projected cursor carries the number of checked members already returned.
// Older signed position-only cursors remain valid for an already open page.
func decodeActiveQueuePosition(value string) (string, int, int, error) {
	if value == "" {
		return "", -1, 0, nil
	}
	last := strings.LastIndexByte(value, '|')
	consumed := -1
	if last >= 0 && strings.Contains(value[:last], "|") {
		n, err := strconv.Atoi(value[last+1:])
		if err != nil || n < 1 || strconv.Itoa(n) != value[last+1:] {
			return "", -1, -1, validationError("Use a valid cursor from this review page.")
		}
		consumed = n
		value = value[:last]
	}
	snapshot, position, err := decodePosition(value)
	if err == nil && consumed > 0 && consumed-1 > position {
		err = validationError("Use a valid cursor from this review page.")
	}
	return snapshot, position, consumed, err
}
