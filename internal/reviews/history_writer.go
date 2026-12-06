package reviews

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"sort"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

// All identifiers come from repository-owned specifications. Record values
// remain parameters, including original producer and external source IDs.
type historyRecordSpec struct {
	versions, memberships, current string
	keys, body, placement          []string
}

type historyCurrentChange struct {
	spec   historyRecordSpec
	keys   []any
	values []any // membership start revision followed by placement; nil removes it
}

// Current references stay unchanged until all version writes and preflight
// reads finish. Historical membership can already describe the new snapshot
// without changing how the previous current snapshot resolves its records.
type historySnapshotWrite struct {
	project  string
	revision int64
	pending  map[string]historyCurrentChange
	// A validated full observation already supplies the exact replacement
	// counts, including unchanged records and excluding omitted membership.
	replacementTotals map[int64]summaryTotals
	reads             *historyReads
	// Initial transfer proves current and historical rows absent in this transaction.
	pristineTransfer bool
}

func newHistorySnapshotWrite(project string, revision int64) *historySnapshotWrite {
	return &historySnapshotWrite{project: project, revision: revision, pending: map[string]historyCurrentChange{}}
}

func (w *historySnapshotWrite) historyRead(tx *sql.Tx) HistoryQuery {
	if w.reads == nil {
		w.reads = newHistoryReads(tx)
	}
	if w.reads.tx != tx {
		return tx
	}
	return w.reads
}

func historyInconsistent() error {
	return core.Fail("storage_unavailable", "Retained review history is inconsistent.", 500)
}

func historyParameters(values []any) ([]any, error) {
	out := make([]any, len(values))
	for i, value := range values {
		switch v := value.(type) {
		case nil, string, int64:
			out[i] = v
		case int:
			out[i] = int64(v)
		case bool:
			out[i] = int64(0)
			if v {
				out[i] = int64(1)
			}
		case *int64:
			if v != nil {
				out[i] = *v
			}
		default:
			return nil, historyInconsistent()
		}
	}
	return out, nil
}

func historyPredicate(columns []string) string {
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = column + "=?"
	}
	return strings.Join(parts, " AND ")
}

// Reuse only repository-owned SQL shapes within this one snapshot transaction.
// The transaction closes its prepared statements on commit or rollback.
func (w *historySnapshotWrite) statement(ctx context.Context, tx *sql.Tx, query string) (*sql.Stmt, error) {
	if w.reads == nil {
		w.reads = newHistoryReads(tx)
	} else if w.reads.tx != tx {
		return nil, historyInconsistent()
	}
	return w.reads.statement(ctx, query)
}

func (w *historySnapshotWrite) scan(ctx context.Context, tx *sql.Tx, query string, args []any, targets ...any) error {
	stmt, err := w.statement(ctx, tx, query)
	if err != nil {
		return err
	}
	return stmt.QueryRowContext(ctx, args...).Scan(targets...)
}

func (w *historySnapshotWrite) exec(ctx context.Context, tx *sql.Tx, query string, args ...any) (sql.Result, error) {
	stmt, err := w.statement(ctx, tx, query)
	if err != nil {
		return nil, err
	}
	return stmt.ExecContext(ctx, args...)
}

func (w *historySnapshotWrite) insert(ctx context.Context, tx *sql.Tx, table string, columns []string, values []any) error {
	if len(columns) != len(values) || len(columns) == 0 {
		return historyInconsistent()
	}
	_, err := w.exec(ctx, tx, "INSERT INTO "+table+"("+strings.Join(columns, ",")+") VALUES("+strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",")+")", values...)
	return err
}

func (w *historySnapshotWrite) insertCurrentRunOrder(ctx context.Context, tx *sql.Tx, id string) error {
	result, err := w.exec(ctx, tx, insertCurrentRunOrderSQL, w.project, id)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return historyInconsistent()
	}
	return nil
}

// A run's caller sets changedDetail when its bounded findings changed even if
// the scalar summary did not. That creates a new exact run/detail version.
func (w *historySnapshotWrite) version(ctx context.Context, tx *sql.Tx, spec historyRecordSpec, keys, body []any, changedDetail bool) (int64, error) {
	if w.project == "" || w.revision < 1 || len(keys) != len(spec.keys) || len(body) != len(spec.body) {
		return 0, historyInconsistent()
	}
	keys, err := historyParameters(keys)
	if err != nil {
		return 0, err
	}
	body, err = historyParameters(body)
	if err != nil {
		return 0, err
	}
	args := append([]any{w.project}, keys...)
	if !w.pristineTransfer {
		var previous int64
		stored := make([]any, len(body))
		targets := []any{&previous}
		for i := range stored {
			targets = append(targets, &stored[i])
		}
		columns := append([]string{"version_revision"}, spec.body...)
		err = w.scan(ctx, tx, "SELECT "+strings.Join(columns, ",")+" FROM "+spec.versions+" WHERE project_id=? AND "+historyPredicate(spec.keys)+" ORDER BY version_revision DESC LIMIT 1", args, targets...)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if err == nil {
			if previous < 1 || previous > w.revision {
				return 0, historyInconsistent()
			}
			if !changedDetail && reflect.DeepEqual(stored, body) {
				return previous, nil
			}
			if previous == w.revision {
				// A staged immutable version may be retried exactly, never replaced.
				return 0, historyInconsistent()
			}
		}
	}
	columns := append([]string{"project_id"}, spec.keys...)
	columns = append(columns, "version_revision")
	columns = append(columns, spec.body...)
	values := append(args, w.revision)
	values = append(values, body...)
	if err := w.insert(ctx, tx, spec.versions, columns, values); err != nil {
		return 0, err
	}
	return w.revision, nil
}

func (w *historySnapshotWrite) membership(ctx context.Context, tx *sql.Tx, spec historyRecordSpec, keys []any, version int64, placement []any) error {
	if len(keys) != len(spec.keys) || len(placement) != len(spec.placement) || version < 1 || version > w.revision {
		return historyInconsistent()
	}
	keys, err := historyParameters(keys)
	if err != nil {
		return err
	}
	placement, err = historyParameters(placement)
	if err != nil {
		return err
	}
	args := append([]any{w.project}, keys...)
	if !w.pristineTransfer {
		var previous, previousVersion int64
		stored := make([]any, len(placement))
		targets := []any{&previous, &previousVersion}
		for i := range stored {
			targets = append(targets, &stored[i])
		}
		columns := append([]string{"start_revision", "version_revision"}, spec.placement...)
		where := "project_id=? AND " + historyPredicate(spec.keys) + " AND end_revision IS NULL"
		err = w.scan(ctx, tx, "SELECT "+strings.Join(columns, ",")+" FROM "+spec.memberships+" WHERE "+where, args, targets...)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if previous < 1 || previous > w.revision {
				return historyInconsistent()
			}
			if previousVersion == version && reflect.DeepEqual(stored, placement) {
				return nil
			}
			if previous == w.revision {
				return historyInconsistent()
			}
			result, err := w.exec(ctx, tx, "UPDATE "+spec.memberships+" SET end_revision=? WHERE "+where+" AND start_revision=?", append(append([]any{w.revision}, args...), previous)...)
			if err != nil {
				return err
			}
			if count, err := result.RowsAffected(); err != nil || count != 1 {
				return historyInconsistent()
			}
		}
	}
	columns := append([]string{"project_id"}, spec.keys...)
	columns = append(columns, "start_revision", "version_revision")
	columns = append(columns, spec.placement...)
	values := append(append([]any{}, args...), w.revision, version)
	values = append(values, placement...)
	if err := w.insert(ctx, tx, spec.memberships, columns, values); err != nil {
		return err
	}
	w.pending[spec.current+":"+mustJSON(keys)] = historyCurrentChange{spec: spec, keys: keys, values: append([]any{w.revision}, placement...)}
	return nil
}

func (w *historySnapshotWrite) remove(ctx context.Context, tx *sql.Tx, spec historyRecordSpec, keys []any) error {
	if len(keys) != len(spec.keys) || w.revision < 1 {
		return historyInconsistent()
	}
	keys, err := historyParameters(keys)
	if err != nil {
		return err
	}
	args := append([]any{w.project}, keys...)
	where := "project_id=? AND " + historyPredicate(spec.keys) + " AND end_revision IS NULL"
	var start int64
	err = w.scan(ctx, tx, "SELECT start_revision FROM "+spec.memberships+" WHERE "+where, args, &start)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if start < 1 || start >= w.revision {
		return historyInconsistent()
	}
	result, err := w.exec(ctx, tx, "UPDATE "+spec.memberships+" SET end_revision=? WHERE "+where+" AND start_revision=?", append(append([]any{w.revision}, args...), start)...)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return historyInconsistent()
	}
	w.pending[spec.current+":"+mustJSON(keys)] = historyCurrentChange{spec: spec, keys: keys}
	return nil
}

// Installing references and advancing the workspace are one storage boundary.
// The caller performs no external work inside its journal transaction.
func (w *historySnapshotWrite) applyCurrent(ctx context.Context, tx *sql.Tx, snapshot string, previousRevision int64) error {
	if previousRevision < 0 || w.revision < 1 || w.revision-1 != previousRevision {
		return historyInconsistent()
	}
	var recordedRevision int64
	if err := w.scan(ctx, tx, "SELECT revision FROM review_snapshots WHERE project_id=? AND snapshot_id=?", []any{w.project, snapshot}, &recordedRevision); err != nil {
		return err
	}
	if recordedRevision != w.revision {
		return historyInconsistent()
	}
	totals, err := w.prepareCurrentTotals(ctx, tx)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(w.pending))
	for key := range w.pending {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	// Production always installs the writer fence during exclusive startup.
	// A version check also keeps this journal helper usable when building a
	// genuine pre-v16 writer fixture without the new derived state.
	var reviewsVersion int64
	if err := w.scan(ctx, tx, `SELECT CAST(value AS INTEGER) FROM metadata WHERE key='schema:reviews'`, nil, &reviewsVersion); err != nil {
		return err
	}
	if reviewsVersion >= ReviewSizeCompletionSchemaVersion {
		if err := w.stageReviewSizeCompletion(ctx, tx, previousRevision, keys); err != nil {
			return err
		}
	}
	if reviewsVersion >= ReviewTopologySchemaVersion {
		if err := w.stageReviewTopology(ctx, tx, previousRevision, keys); err != nil {
			return err
		}
	}
	// Delete all touched references before inserting replacements so valid
	// swaps of queue positions do not collide with the old unique ordering.
	if !w.pristineTransfer {
		for _, key := range keys {
			change := w.pending[key]
			args := append([]any{w.project}, change.keys...)
			if _, err := w.exec(ctx, tx, "DELETE FROM "+change.spec.current+" WHERE project_id=? AND "+historyPredicate(change.spec.keys), args...); err != nil {
				return err
			}
		}
	}
	for _, key := range keys {
		change := w.pending[key]
		if change.values == nil {
			continue
		}
		columns := append([]string{"project_id"}, change.spec.keys...)
		columns = append(columns, "start_revision")
		columns = append(columns, change.spec.placement...)
		values := append([]any{w.project}, change.keys...)
		values = append(values, change.values...)
		if err := w.insert(ctx, tx, change.spec.current, columns, values); err != nil {
			return err
		}
		if change.spec.current == historyRunRecord.current {
			runID, ok := change.keys[0].(string)
			if !ok || runID == "" {
				return historyInconsistent()
			}
			if err := w.insertCurrentRunOrder(ctx, tx, runID); err != nil {
				return err
			}
		}
	}
	for _, key := range keys {
		if err := updateActivityIndex(ctx, w.reads, w.project, w.pending[key]); err != nil {
			return err
		}
	}
	var result sql.Result
	if previousRevision == 0 {
		result, err = w.exec(ctx, tx, "INSERT INTO review_workspace(project_id,revision,snapshot_id) VALUES(?,?,?)", w.project, w.revision, snapshot)
	} else {
		result, err = w.exec(ctx, tx, "UPDATE review_workspace SET revision=?,snapshot_id=? WHERE project_id=? AND revision=?", w.revision, snapshot, w.project, previousRevision)
	}
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return historyInconsistent()
	}
	enabled, err := activeQueueProjectionEnabled(ctx, tx)
	if err != nil {
		return err
	}
	if enabled {
		if err := stageActiveQueueProjectionFromWriter(ctx, tx, w, snapshot, previousRevision); err != nil {
			return err
		}
	}
	return w.installCurrentSummaries(ctx, tx, totals)
}

// The old current references still point to the exact old membership even
// after its interval was closed for this transaction's pending publication.
// Read that version before removing the current references, not the newest
// body, the new pull summary, or the channel's distinct accounting totals.
const oldReviewSizeRun = `SELECT c.pull_number,v.outcome='completed' AND v.complete=1 AND v.attributable=1
 FROM review_current_runs c
 LEFT JOIN review_run_memberships m ON (m.project_id,m.id,m.start_revision,m.pull_number,m.run_order)=(c.project_id,c.id,c.start_revision,c.pull_number,c.run_order)
 LEFT JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision,v.pull_number)=(m.project_id,m.id,m.version_revision,m.pull_number)
 WHERE c.project_id=? AND c.id=?`

const newReviewSizeRun = `SELECT v.outcome='completed' AND v.complete=1 AND v.attributable=1
 FROM review_run_memberships m
 JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision,v.pull_number)=(m.project_id,m.id,m.version_revision,m.pull_number)
 WHERE m.project_id=? AND m.id=? AND m.start_revision=? AND m.pull_number=?`

type reviewSizeChange struct {
	delta        int64
	ownerChanged bool
	ownerNext    bool
}

// stageReviewSizeCompletion ages only pulls whose owner visibility or eligible
// run set changed; one immutable count spans unrelated snapshot publications.
func (w *historySnapshotWrite) stageReviewSizeCompletion(ctx context.Context, tx *sql.Tx, previousRevision int64, keys []string) error {
	changes := map[int64]reviewSizeChange{}
	addRun := func(pull, delta int64) {
		c := changes[pull]
		c.delta += delta
		changes[pull] = c
	}
	for _, key := range keys {
		change := w.pending[key]
		switch change.spec.current {
		case historyPullRecord.current:
			pull := change.keys[0].(int64)
			c := changes[pull]
			c.ownerChanged, c.ownerNext = true, change.values != nil
			changes[pull] = c
		case historyRunRecord.current:
			if !w.pristineTransfer {
				var oldPull int64
				var eligible sql.NullBool
				err := w.scan(ctx, tx, oldReviewSizeRun, []any{w.project, change.keys[0]}, &oldPull, &eligible)
				switch {
				case errors.Is(err, sql.ErrNoRows):
				case err != nil:
					return err
				case !eligible.Valid:
					return historyInconsistent()
				case eligible.Bool:
					addRun(oldPull, -1)
				}
			}
			if change.values != nil {
				var eligible bool
				pull := change.values[1].(int64)
				if err := w.scan(ctx, tx, newReviewSizeRun, []any{w.project, change.keys[0], change.values[0], pull}, &eligible); err != nil {
					return err
				}
				if eligible {
					addRun(pull, 1)
				}
			}
		}
	}
	for pull, change := range changes {
		if !change.ownerChanged && change.delta == 0 {
			continue
		}
		var visible bool
		if !w.pristineTransfer {
			if err := w.scan(ctx, tx, `SELECT EXISTS(SELECT 1 FROM review_current_pulls WHERE project_id=? AND number=?)`,
				[]any{w.project, pull}, &visible); err != nil {
				return err
			}
		}
		before, err := readReviewSizeCompletion(ctx, w.historyRead(tx), w.project, pull, previousRevision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if visible != (err == nil) || visible && before.end.Valid {
			return historyInconsistent()
		}
		nextVisible := visible
		if change.ownerChanged {
			nextVisible = change.ownerNext
		}
		next := before.count + change.delta
		if next < 0 || !nextVisible && next != 0 {
			return historyInconsistent()
		}
		if visible == nextVisible && next == before.count {
			continue
		}
		if visible {
			result, err := w.exec(ctx, tx, `UPDATE review_size_completions SET end_revision=? WHERE project_id=? AND pull_number=? AND start_revision=? AND end_revision IS NULL`,
				w.revision, w.project, pull, before.start)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return historyInconsistent()
			}
		}
		if nextVisible {
			if _, err := w.exec(ctx, tx, `INSERT INTO review_size_completions VALUES(?,?,?,NULL,?)`, w.project, pull, w.revision, next); err != nil {
				return err
			}
		}
	}
	return nil
}
