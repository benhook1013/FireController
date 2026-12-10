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

const historyCurrentBatchSize = 48

func historyBatchValues(rows, columns int) string {
	one := "(" + strings.TrimSuffix(strings.Repeat("?,", columns), ",") + ")"
	return strings.TrimSuffix(strings.Repeat(one+",", rows), ",")
}

func (w *historySnapshotWrite) currentReferenceBatch(ctx context.Context, tx *sql.Tx, batch []historyCurrentChange, insert bool) error {
	spec := batch[0].spec
	if !insert {
		args := []any{w.project}
		var keys string
		if len(spec.keys) == 1 {
			keys = spec.keys[0]
		} else {
			keys = "(" + strings.Join(spec.keys, ",") + ")"
		}
		for _, change := range batch {
			args = append(args, change.keys...)
		}
		_, err := w.exec(ctx, tx, "DELETE FROM "+spec.current+" WHERE project_id=? AND "+keys+" IN (VALUES "+historyBatchValues(len(batch), len(spec.keys))+")", args...)
		return err
	}
	columns := append([]string{"project_id"}, spec.keys...)
	columns = append(columns, "start_revision")
	columns = append(columns, spec.placement...)
	args := make([]any, 0, len(batch)*len(columns))
	runs := []any{w.project}
	n := 0
	for _, change := range batch {
		if change.values == nil {
			continue
		}
		args = append(args, w.project)
		args = append(args, change.keys...)
		args = append(args, change.values...)
		n++
		if spec.current == historyRunRecord.current {
			id, ok := change.keys[0].(string)
			if !ok || id == "" {
				return historyInconsistent()
			}
			runs = append(runs, id)
		}
	}
	if n == 0 {
		return nil
	}
	result, err := w.exec(ctx, tx, "INSERT INTO "+spec.current+"("+strings.Join(columns, ",")+") VALUES "+historyBatchValues(n, len(columns)), args...)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != int64(n) {
		return historyInconsistent()
	}
	if len(runs) > 1 {
		// The exact installed references still select the authority; replacing
		// the single identity predicate with an indexed list must produce one
		// derived row for every installed run.
		prefix, ok := strings.CutSuffix(insertCurrentRunOrderSQL, " AND c.id=?")
		if !ok {
			return historyInconsistent()
		}
		ids := strings.TrimSuffix(strings.Repeat("?,", n), ",")
		result, err := w.exec(ctx, tx, prefix+" AND c.id IN ("+ids+")", runs...)
		if err != nil {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil || changed != int64(n) {
			return historyInconsistent()
		}
	}
	return nil
}

func (w *historySnapshotWrite) applyCurrentReferences(ctx context.Context, tx *sql.Tx, keys []string, insert bool) error {
	batch := make([]historyCurrentChange, 0, historyCurrentBatchSize)
	for _, key := range keys {
		change := w.pending[key]
		if len(batch) != 0 && (batch[0].spec.current != change.spec.current || len(batch) == historyCurrentBatchSize) {
			if err := w.currentReferenceBatch(ctx, tx, batch, insert); err != nil {
				return err
			}
			batch = batch[:0]
		}
		batch = append(batch, change)
	}
	if len(batch) != 0 {
		return w.currentReferenceBatch(ctx, tx, batch, insert)
	}
	return nil
}

type retainedHistoryVersion struct {
	revision    int64
	values      []any
	hasFindings bool
}

func readRetainedHistoryVersion(ctx context.Context, q HistoryQuery, project string, spec historyRecordSpec, keys []any, checkRunFindings bool) (retainedHistoryVersion, error) {
	columns := append([]string{"version_revision"}, spec.body...)
	prior := retainedHistoryVersion{values: make([]any, len(spec.body))}
	targets := []any{&prior.revision}
	for i := range prior.values {
		targets = append(targets, &prior.values[i])
	}
	if checkRunFindings {
		if spec.versions != historyRunRecord.versions {
			return retainedHistoryVersion{}, historyInconsistent()
		}
		columns = append(columns, `EXISTS(SELECT 1 FROM review_finding_versions f
 WHERE f.project_id=r.project_id AND f.run_id=r.id AND f.run_version_revision=r.version_revision)`)
		targets = append(targets, &prior.hasFindings)
	}
	if err := q.QueryRowContext(ctx, "SELECT "+strings.Join(columns, ",")+" FROM "+spec.versions+" r WHERE project_id=? AND "+historyPredicate(spec.keys)+" ORDER BY version_revision DESC LIMIT 1", append([]any{project}, keys...)...).Scan(targets...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return retainedHistoryVersion{}, nil
		}
		return retainedHistoryVersion{}, err
	}
	if prior.revision < 1 {
		return retainedHistoryVersion{}, historyInconsistent()
	}
	return prior, nil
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
	var prior retainedHistoryVersion
	if !w.pristineTransfer {
		prior, err = readRetainedHistoryVersion(ctx, w.historyRead(tx), w.project, spec, keys, false)
		if err != nil {
			return 0, err
		}
	}
	return w.versionAgainst(ctx, tx, spec, keys, body, changedDetail, prior)
}

// versionAgainst reuses the exact latest immutable body already checked by a
// run or attempt's admission guard in this same snapshot transaction. Those
// callers supply canonical key types (positive integers or retained IDs).
func (w *historySnapshotWrite) versionAgainst(ctx context.Context, tx *sql.Tx, spec historyRecordSpec, keys, body []any, changedDetail bool, prior retainedHistoryVersion) (int64, error) {
	if w.project == "" || w.revision < 1 || len(keys) != len(spec.keys) || len(body) != len(spec.body) || prior.revision > w.revision || (w.pristineTransfer && prior.revision != 0) {
		return 0, historyInconsistent()
	}
	body, err := historyParameters(body)
	if err != nil {
		return 0, err
	}
	if prior.revision != 0 {
		if !changedDetail && reflect.DeepEqual(prior.values, body) {
			return prior.revision, nil
		}
		if prior.revision == w.revision {
			// A staged immutable version may be retried exactly, never replaced.
			return 0, historyInconsistent()
		}
	}
	columns := append([]string{"project_id"}, spec.keys...)
	columns = append(columns, "version_revision")
	columns = append(columns, spec.body...)
	values := append([]any{w.project}, keys...)
	values = append(values, w.revision)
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
	// Delete all touched references before inserting replacements so valid
	// swaps of queue positions do not collide with the old unique ordering.
	if !w.pristineTransfer {
		if err := w.applyCurrentReferences(ctx, tx, keys, false); err != nil {
			return err
		}
	}
	if err := w.applyCurrentReferences(ctx, tx, keys, true); err != nil {
		return err
	}
	basisEnabled, err := runOrderBasisInstalled(ctx, tx)
	if err != nil {
		return err
	}
	frontEnabled, err := currentNonworkerFrontInstalled(ctx, tx)
	if err != nil {
		return err
	}
	for _, key := range keys {
		change := w.pending[key]
		if basisEnabled && change.spec.current == historyRunRecord.current {
			if err := syncDeliveryWorker(ctx, w.reads, w.project, change.keys[0].(string)); err != nil {
				return err
			}
		}
		if frontEnabled && change.spec.current == historyRunRecord.current {
			if err := syncCurrentNonworkerFront(ctx, w.reads, w.project, change.keys[0].(string)); err != nil {
				return err
			}
		}
		if err := updateActivityIndex(ctx, w.reads, w.project, w.pending[key]); err != nil {
			return err
		}
	}
	if frontEnabled {
		for _, key := range keys {
			change := w.pending[key]
			if change.spec.current != historyPullRecord.current || change.values == nil {
				continue
			}
			done, err := enrollCurrentNonworkerFront(ctx, w.reads, w.project, change.keys[0].(int64))
			if err != nil {
				return err
			}
			if done {
				break
			}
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
	return w.installCurrentSummaries(ctx, tx, totals)
}

// The old current references still point to the exact old membership even
// after a pending publication closes its interval. Drive a bounded batch by the
// affected identities, keeping previous and next provenance in the same read.
const reviewSizeRunChangesSQL = `SELECT
 CAST(j.key AS INTEGER),c.pull_number,p.outcome='completed' AND p.complete=1 AND p.attributable=1,
 n.id,v.outcome='completed' AND v.complete=1 AND v.attributable=1
 FROM json_each(?1) j
 LEFT JOIN review_current_runs c ON c.project_id=?2 AND c.id=json_extract(j.value,'$[0]') AND ?3=0
 LEFT JOIN review_run_memberships m ON (m.project_id,m.id,m.start_revision,m.pull_number,m.run_order)=(c.project_id,c.id,c.start_revision,c.pull_number,c.run_order)
 LEFT JOIN review_run_versions p ON (p.project_id,p.id,p.version_revision,p.pull_number)=(m.project_id,m.id,m.version_revision,m.pull_number)
 LEFT JOIN review_run_memberships n ON n.project_id=?2 AND n.id=json_extract(j.value,'$[0]') AND n.start_revision=json_extract(j.value,'$[1]') AND n.pull_number=json_extract(j.value,'$[2]')
 LEFT JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision,v.pull_number)=(n.project_id,n.id,n.version_revision,n.pull_number)
 ORDER BY CAST(j.key AS INTEGER)`

func (w *historySnapshotWrite) accumulateReviewSizeRunChanges(ctx context.Context, tx *sql.Tx, batch [][3]any, addRun func(int64, int64)) error {
	if len(batch) == 0 {
		return nil
	}
	rows, err := w.historyRead(tx).QueryContext(ctx, reviewSizeRunChangesSQL, mustJSON(batch), w.project, w.pristineTransfer)
	if err != nil {
		return err
	}
	defer rows.Close()
	index := 0
	for rows.Next() {
		var key int
		var oldPull sql.NullInt64
		var newID sql.NullString
		var oldEligible, newEligible sql.NullBool
		if err := rows.Scan(&key, &oldPull, &oldEligible, &newID, &newEligible); err != nil {
			return err
		}
		if key != index || key >= len(batch) || oldPull.Valid != oldEligible.Valid {
			return historyInconsistent()
		}
		pull, hasNext := batch[key][2].(int64)
		if hasNext != newID.Valid || hasNext != newEligible.Valid {
			return historyInconsistent()
		}
		if oldEligible.Valid && oldEligible.Bool {
			addRun(oldPull.Int64, -1)
		}
		if newEligible.Valid && newEligible.Bool {
			addRun(pull, 1)
		}
		index++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if index != len(batch) {
		return historyInconsistent()
	}
	return nil
}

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
	const batchSize = 64
	batch := make([][3]any, 0, batchSize)
	for _, key := range keys {
		change := w.pending[key]
		switch change.spec.current {
		case historyPullRecord.current:
			pull := change.keys[0].(int64)
			c := changes[pull]
			c.ownerChanged, c.ownerNext = true, change.values != nil
			changes[pull] = c
		case historyRunRecord.current:
			item := [3]any{change.keys[0], nil, nil}
			if change.values != nil {
				item[1], item[2] = change.values[0], change.values[1]
			}
			batch = append(batch, item)
			if len(batch) == batchSize {
				if err := w.accumulateReviewSizeRunChanges(ctx, tx, batch, addRun); err != nil {
					return err
				}
				batch = batch[:0]
			}
		}
	}
	if err := w.accumulateReviewSizeRunChanges(ctx, tx, batch, addRun); err != nil {
		return err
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

const selectReviewSizeCompletion = `SELECT start_revision,end_revision,completed_count
 FROM review_size_completions WHERE project_id=? AND pull_number=? AND start_revision<=?
 ORDER BY start_revision DESC LIMIT 1`

type reviewSizeCompletion struct {
	start int64
	end   sql.NullInt64
	count int64
}

// An expired newest start is a gap, not a reason to scan backwards or assume
// zero. Visible owners, including genuine zero-count owners, require a witness.
func readReviewSizeCompletion(ctx context.Context, q HistoryQuery, project string, pull, revision int64) (reviewSizeCompletion, error) {
	var w reviewSizeCompletion
	err := q.QueryRowContext(ctx, selectReviewSizeCompletion, project, pull, revision).Scan(&w.start, &w.end, &w.count)
	if err != nil {
		return reviewSizeCompletion{}, err
	}
	if w.start < 1 || w.count < 0 || w.end.Valid && w.end.Int64 <= w.start {
		return reviewSizeCompletion{}, historyInconsistent()
	}
	if w.end.Valid && revision >= w.end.Int64 {
		return reviewSizeCompletion{}, sql.ErrNoRows
	}
	return w, nil
}
