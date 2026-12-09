package reviews

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

// RunOrderBasisDomain is separate from the old signed history schema. Older
// images and snapshots do not gain a logical order just because DDL exists.
const RunOrderBasisDomain = "review_run_order_basis"

func RunOrderBasisSchemaSQL() []string {
	return []string{
		`CREATE TABLE review_run_order_bases (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 effective_revision INTEGER NOT NULL CHECK(effective_revision>0),
 prefix_end_order INTEGER NOT NULL CHECK(prefix_end_order>=-1),
 PRIMARY KEY(project_id,pull_number,effective_revision)
 );`,
		// This independent ledger witnesses activation, including explicit physical resets.
		// Historical continuation must never infer an activation from a derived lookup row.
		`CREATE TABLE review_run_order_transitions (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 effective_revision INTEGER NOT NULL CHECK(effective_revision>0),
 prefix_end_order INTEGER NOT NULL CHECK(prefix_end_order>=-1),
 PRIMARY KEY(project_id,pull_number,effective_revision)
 );`,
		`CREATE TABLE review_worker_run_front (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 id TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 start_revision INTEGER NOT NULL CHECK(start_revision>0),
 physical_order INTEGER NOT NULL CHECK(physical_order>=0),
 event_known INTEGER NOT NULL CHECK(event_known IN (0,1)),
 event_seconds INTEGER NOT NULL,
 event_nanos INTEGER NOT NULL CHECK(event_nanos BETWEEN 0 AND 999999999),
 PRIMARY KEY(project_id,id),
 CHECK(event_known=1 OR (event_seconds=0 AND event_nanos=0))
 );`,
		`CREATE INDEX review_worker_run_chronological ON review_worker_run_front(
 project_id,pull_number,event_known DESC,event_seconds DESC,event_nanos DESC,physical_order DESC,id DESC
 );`,
		`CREATE TABLE review_delivery_child_candidates (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 id TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 PRIMARY KEY(project_id,id)
 );`,
		`CREATE INDEX review_delivery_child_candidates_pull ON review_delivery_child_candidates(project_id,pull_number,id);`,
		`CREATE TABLE review_worker_run_totals (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 count INTEGER NOT NULL CHECK(typeof(count)='integer' AND count>0),
 PRIMARY KEY(project_id,pull_number)
 );`,
	}
}

type runOrderBasis struct {
	revision       int64
	prefixEndOrder int64
}

// A zero revision denotes a physical V1 snapshot. A nonzero revision pins a
// chronological prefix; later physical appends may be older in event time
// yet belong above that prefix until the next explicit merge.
func readRunOrderBasis(ctx context.Context, q HistoryQuery, project string, pull, revision int64) (runOrderBasis, error) {
	var basisRevision, basisPrefix, witnessRevision, witnessPrefix sql.NullInt64
	err := q.QueryRowContext(ctx, `WITH basis AS (
 SELECT effective_revision,prefix_end_order FROM review_run_order_bases
 WHERE project_id=?1 AND pull_number=?2 AND effective_revision<=?3 ORDER BY effective_revision DESC LIMIT 1
 ), witness AS (
 SELECT effective_revision,prefix_end_order FROM review_run_order_transitions
 WHERE project_id=?1 AND pull_number=?2 AND effective_revision<=?3 ORDER BY effective_revision DESC LIMIT 1
 )
 SELECT basis.effective_revision,basis.prefix_end_order,witness.effective_revision,witness.prefix_end_order
 FROM (SELECT 1) LEFT JOIN basis ON TRUE LEFT JOIN witness ON TRUE`, project, pull, revision).
		Scan(&basisRevision, &basisPrefix, &witnessRevision, &witnessPrefix)
	if err != nil {
		return runOrderBasis{}, err
	}
	if basisRevision != witnessRevision || basisPrefix != witnessPrefix || basisRevision.Valid != basisPrefix.Valid {
		return runOrderBasis{}, historyInconsistent()
	}
	if !basisRevision.Valid {
		return runOrderBasis{}, nil
	}
	if basisRevision.Int64 < 1 || basisRevision.Int64 > revision || basisPrefix.Int64 < -1 {
		return runOrderBasis{}, historyInconsistent()
	}
	return runOrderBasis{revision: basisRevision.Int64, prefixEndOrder: basisPrefix.Int64}, nil
}

// This is an explicit re-sort fence, not a re-encoding of retained ordinal
// values. A foreign key to the activation snapshot would obstruct pruning
// even when newer snapshots still select this basis.
func putRunOrderBasis(ctx context.Context, q activityIndexWriter, project string, pull, revision, prefixEndOrder int64) error {
	if err := writeRunOrderTransition(ctx, q, project, pull, revision, prefixEndOrder); err != nil {
		return err
	}
	return trimUnreachableRunOrderBases(ctx, q, project, pull)
}

func writeRunOrderTransition(ctx context.Context, q activityIndexWriter, project string, pull, revision, prefixEndOrder int64) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO review_run_order_transitions VALUES(?,?,?,?)`, project, pull, revision, prefixEndOrder); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO review_run_order_bases VALUES(?,?,?,?)`, project, pull, revision, prefixEndOrder)
	return err
}

// Retain the predecessor selected by the earliest still-visible snapshot.
// Only a small indexed predecessor page may be removed per basis write;
// sparse old pins are conservative rather than changing continuation semantics.
func trimUnreachableRunOrderBases(ctx context.Context, q activityIndexWriter, project string, pull int64) error {
	// The second delete runs against the same witnesses used by the first,
	// in the writer transaction. Delete exact pairs without removing the
	// predecessor still selected by the oldest visible snapshot.
	const unreachable = ` WHERE project_id=?1 AND pull_number=?2 AND effective_revision IN (
 SELECT effective_revision FROM review_run_order_transitions
 WHERE project_id=?1 AND pull_number=?2 AND effective_revision<(
 SELECT max(effective_revision) FROM review_run_order_transitions WHERE project_id=?1 AND pull_number=?2
 AND effective_revision<=(SELECT min(revision) FROM review_snapshots WHERE project_id=?1
   AND revision>=COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key=?3),0)))
 ORDER BY effective_revision LIMIT 4)`
	var counts [2]int64
	for i, table := range []string{"review_run_order_bases", "review_run_order_transitions"} {
		result, err := q.ExecContext(ctx, "DELETE FROM "+table+unreachable, project, pull, core.ReviewHistoryFloorPrefix+project)
		if err != nil {
			return err
		}
		counts[i], err = result.RowsAffected()
		if err != nil {
			return err
		}
	}
	if counts[0] != counts[1] {
		return historyInconsistent()
	}
	return nil
}

type runOrderKey struct {
	suffix  bool
	ordinal int64
	known   bool
	seconds int64
	nanos   int64
	worker  bool
	id      string
}

func (b runOrderBasis) key(id string, order int64, worker bool, started, finished string) runOrderKey {
	k := runOrderKey{ordinal: order, worker: worker, id: id}
	if b.revision == 0 || order > b.prefixEndOrder {
		k.suffix = true
		return k
	}
	k.known, k.seconds, k.nanos = producerEventTime(started, finished)
	return k
}

func producerEventTime(started, finished string) (bool, int64, int64) {
	if finished == "" {
		finished = started
	}
	at, err := time.Parse(time.RFC3339Nano, finished)
	if err != nil {
		return false, 0, 0
	}
	return true, at.Unix(), int64(at.Nanosecond())
}

// newestBefore compares the new cursor tuple. Its ID suffix makes seeks
// deterministic even if the membership uniqueness invariant is violated.
func (k runOrderKey) newestBefore(other runOrderKey) bool {
	switch {
	case k.suffix != other.suffix:
		return k.suffix
	case !k.suffix && k.known != other.known:
		return k.known
	case !k.suffix && k.seconds != other.seconds:
		return k.seconds > other.seconds
	case !k.suffix && k.nanos != other.nanos:
		return k.nanos > other.nanos
	case !k.suffix && k.worker != other.worker:
		return !k.worker
	case k.ordinal != other.ordinal:
		return k.ordinal > other.ordinal
	default:
		return k.id > other.id
	}
}

const deliveryWorkerFrontSQL = `SELECT id,start_revision,physical_order
 FROM review_worker_run_front WHERE project_id=? AND pull_number=?
 ORDER BY event_known DESC,event_seconds DESC,event_nanos DESC,physical_order DESC,id DESC LIMIT 3`

type deliveryWorkerPointer struct {
	id              string
	revision, order int64
}

func seekDeliveryWorkers(ctx context.Context, q HistoryQuery, project string, pull int64) (int64, []deliveryWorkerPointer, error) {
	var total int64
	if err := q.QueryRowContext(ctx, `SELECT coalesce((SELECT count FROM review_worker_run_totals WHERE project_id=? AND pull_number=?),0)`,
		project, pull).Scan(&total); err != nil {
		return 0, nil, err
	}
	rows, err := q.QueryContext(ctx, deliveryWorkerFrontSQL, project, pull)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var recent []deliveryWorkerPointer
	for rows.Next() {
		var item deliveryWorkerPointer
		if err := rows.Scan(&item.id, &item.revision, &item.order); err != nil {
			return 0, nil, err
		}
		recent = append(recent, item)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	if total < int64(len(recent)) || total >= 3 && len(recent) != 3 || total < 3 && int64(len(recent)) != total {
		return 0, nil, historyInconsistent()
	}
	return total, recent, nil
}

// Synchronize an exact current worker pointer after the writer installs
// or removes its authoritative current membership, in the same transaction.
// Non-worker changes do not alter worker counters.
func syncDeliveryWorker(ctx context.Context, q activityIndexWriter, project, id string) error {
	if _, err := q.ExecContext(ctx, `DELETE FROM review_delivery_child_candidates WHERE project_id=? AND id=?`, project, id); err != nil {
		return err
	}
	if err := removeDeliveryWorker(ctx, q, project, id); err != nil {
		return err
	}
	var pull, revision, order int64
	var source, started, finished string
	err := q.QueryRowContext(ctx, runProjectionSourceSQL+` AND c.project_id=? AND c.id=?`, project, id).
		Scan(&pull, &revision, &order, &source, &started, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if source == subagentSource {
		return installDeliveryWorker(ctx, q, project, id, pull, revision, order, started, finished)
	}
	_, err = q.ExecContext(ctx, `INSERT INTO review_delivery_child_candidates VALUES(?,?,?)`, project, id, pull)
	return err
}

const runProjectionSourceSQL = `SELECT c.pull_number,c.start_revision,c.run_order,v.source,v.started_at,v.finished_at` + currentRecentRunFrom + ` WHERE true`

func installDeliveryWorker(ctx context.Context, q activityIndexWriter, project, id string, pull, revision, order int64, started, finished string) error {
	known, sec, nano := producerEventTime(started, finished)
	if !known && (started != "" || finished != "") {
		return historyInconsistent()
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO review_worker_run_front VALUES(?,?,?,?,?,?,?,?)`, project, id, pull, revision, order, known, sec, nano); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO review_worker_run_totals VALUES(?,?,1)
 ON CONFLICT(project_id,pull_number) DO UPDATE SET count=count+1`, project, pull)
	return err
}

func removeDeliveryWorker(ctx context.Context, q activityIndexWriter, project, id string) error {
	var pull int64
	err := q.QueryRowContext(ctx, `DELETE FROM review_worker_run_front WHERE project_id=? AND id=? RETURNING pull_number`, project, id).Scan(&pull)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	res, err := q.ExecContext(ctx, `DELETE FROM review_worker_run_totals WHERE project_id=? AND pull_number=? AND count=1`, project, pull)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 1 {
		return err
	}
	res, err = q.ExecContext(ctx, `UPDATE review_worker_run_totals SET count=count-1 WHERE project_id=? AND pull_number=? AND count>1`, project, pull)
	if err != nil {
		return err
	}
	n, err = res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return historyInconsistent()
	}
	return nil
}

// Legacy writers/fixtures and old inspected images lack the optional domain.
func runOrderBasisInstalled(ctx context.Context, q HistoryQuery) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key='schema:'||? AND value='1')`, RunOrderBasisDomain).Scan(&exists)
	return exists, err
}

func effectiveRunOrderBasis(ctx context.Context, q HistoryQuery, project string, pull, revision int64) (runOrderBasis, error) {
	enabled, err := runOrderBasisInstalled(ctx, q)
	if err != nil || !enabled {
		return runOrderBasis{}, err
	}
	return readRunOrderBasis(ctx, q, project, pull, revision)
}

// snapshotRunsPhysicalSuffixQuery is restricted to the selected snapshot and
// immutable physical suffix. The run-order indices can seek this page without
// evaluating a timestamp or sorting the chronological prefix.
func snapshotRunsPhysicalSuffixQuery(columns, project, snapshot string, pull int64, channel string, basis runOrderBasis, continuation bool, after, limit int) (string, []any) {
	query := `SELECT ` + columns + ` FROM review_runs WHERE project_id=? AND snapshot_id=? AND pull_number=? AND run_order>?`
	args := []any{project, snapshot, pull, basis.prefixEndOrder}
	if continuation {
		query += ` AND run_order<?`
		args = append(args, after)
	}
	if channel != "" {
		query += ` AND channel=?`
		args = append(args, channel)
	}
	return query + ` ORDER BY run_order DESC LIMIT ?`, append(args, limit)
}

// selectSnapshotRunsPage holds both the fast probe and the actual read on
// the same retained transaction. A short suffix must use the logical
// query, including when it fills the visible page but not its look-ahead.
func selectSnapshotRunsPage(ctx context.Context, q HistoryQuery, basis runOrderBasis, project, snapshot string, pull int64, channel string, continuation bool, after, limit int) (string, []any, error) {
	if basis.revision != 0 && (!continuation || int64(after) > basis.prefixEndOrder) {
		if continuation {
			// Preserve the original tuple query's requirement that its
			// anchor exists on this exact snapshot and channel.
			anchor := `SELECT EXISTS(SELECT 1 FROM review_runs WHERE project_id=? AND snapshot_id=? AND pull_number=? AND run_order=?`
			args := []any{project, snapshot, pull, after}
			if channel != "" {
				anchor += ` AND channel=?`
				args = append(args, channel)
			}
			var found bool
			if err := q.QueryRowContext(ctx, anchor+`)`, args...).Scan(&found); err != nil {
				return "", nil, err
			}
			if !found {
				query, args := snapshotRunsPageQuery(basis, project, snapshot, pull, channel, continuation, after, limit)
				return query, args, nil
			}
		}
		probe, args := snapshotRunsPhysicalSuffixQuery("run_order", project, snapshot, pull, channel, basis, continuation, after, limit)
		var count int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM (`+probe+`)`, args...).Scan(&count); err != nil {
			return "", nil, err
		}
		if count == limit {
			query, args := snapshotRunsPhysicalSuffixQuery(timelineColumns, project, snapshot, pull, channel, basis, continuation, after, limit)
			return query, args, nil
		}
	}
	query, args := snapshotRunsPageQuery(basis, project, snapshot, pull, channel, continuation, after, limit)
	return query, args, nil
}

// Physical order is still the unique anchor inside the signed retained
// snapshot. Resolve its full logical tuple inside that SAME image, so
// cursor replay never consults a later basis or an unpinned worker front.
func snapshotRunsPageQuery(b runOrderBasis, project, snapshot string, pull int64, channel string, continuation bool, after, limit int) (string, []any) {
	const from = ` FROM review_runs WHERE project_id=? AND snapshot_id=? AND pull_number=?`
	args := []any{project, snapshot, pull}
	filter := from
	if channel != "" {
		filter += ` AND channel=?`
		args = append(args, channel)
	}
	if b.revision == 0 {
		query := `SELECT ` + timelineColumns + filter
		if continuation {
			query += ` AND run_order<?`
			args = append(args, after)
		}
		return query + ` ORDER BY run_order DESC LIMIT ?`, append(args, limit)
	}
	const tuple = `suffix,suffix_order,order_time,delivery_tie,run_order`
	query := `WITH selected AS (SELECT ` + timelineColumns + `,coalesce(nullif(finished_at,''),started_at) AS raw_time` + filter +
		`), normalized AS (SELECT *,` + normalizedTimelineTimeSQL + ` AS timeline_time FROM selected),
 ordered AS (SELECT *,run_order > ?1 AS suffix,CASE WHEN run_order > ?1 THEN run_order ELSE -1 END AS suffix_order,
 ` + timelineKeySQL + ` AS order_time, source<>'worker-subagent' AS delivery_tie FROM normalized) SELECT ` + timelineColumns + ` FROM ordered`
	// Place the floor parameter ahead of the positional where bindings.
	// The first '?' above would otherwise share slot one with the floor.
	query = strings.Replace(query, "project_id=? AND snapshot_id=? AND pull_number=?", "project_id=?2 AND snapshot_id=?3 AND pull_number=?4", 1)
	args = append([]any{b.prefixEndOrder}, args...)
	if continuation {
		query += ` WHERE (` + tuple + `)<(SELECT ` + tuple + ` FROM ordered WHERE run_order=?)`
		args = append(args, after)
	}
	query += ` ORDER BY suffix DESC,suffix_order DESC,order_time DESC,delivery_tie DESC,run_order DESC LIMIT ?`
	return query, append(args, limit)
}

func allocatePhysicalRunOrder(ctx context.Context, q HistoryQuery, project string, pull, nextRevision int64) (int, error) {
	var order int64
	if err := q.QueryRowContext(ctx, `SELECT coalesce(max(run_order),-1) FROM review_current_runs WHERE project_id=? AND pull_number=?`, project, pull).Scan(&order); err != nil {
		return 0, err
	}
	// Skipped physical values are not available for reuse: suffix
	// placement must remain higher than the active prefix's watermark.
	b, err := effectiveRunOrderBasis(ctx, q, project, pull, nextRevision-1)
	if err != nil {
		return 0, err
	}
	if b.revision > 0 {
		order = max(order, b.prefixEndOrder)
	}
	if order < -1 || order >= math.MaxInt {
		return 0, historyInconsistent()
	}
	return int(order) + 1, nil
}

// Populate only derived current inputs. Installing the domain cannot
// re-interpret old snapshots: the retained basis table starts empty.
func backfillRunOrderBasis(ctx context.Context, q *sql.Conn) error {
	type identity struct{ project, id string }
	var after identity
	for {
		rows, err := q.QueryContext(ctx, `SELECT project_id,id FROM review_current_runs
 WHERE (project_id,id)>(?,?) ORDER BY project_id,id LIMIT 128`, after.project, after.id)
		if err != nil {
			return err
		}
		page := make([]identity, 0, 128)
		for rows.Next() {
			var entry identity
			if err = rows.Scan(&entry.project, &entry.id); err != nil {
				break
			}
			page = append(page, entry)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, entry := range page {
			if err := syncDeliveryWorker(ctx, q, entry.project, entry.id); err != nil {
				return err
			}
			after = entry
		}
		if len(page) < 128 {
			break
		}
	}
	return ValidateRunOrderBasis(ctx, q)
}

// Validate the canonical non-partial seek indexes, including the key order
// and collation. A same-named index is not enough to provide bounded seeks.
func validateRunOrderBasisIndexes(ctx context.Context, q HistoryQuery) error {
	var valid bool
	err := q.QueryRowContext(ctx, `WITH expected(tbl, idx, pos, col, descending) AS (VALUES
 ('review_worker_run_front','review_worker_run_chronological',0,'project_id',0),
 ('review_worker_run_front','review_worker_run_chronological',1,'pull_number',0),
 ('review_worker_run_front','review_worker_run_chronological',2,'event_known',1),
 ('review_worker_run_front','review_worker_run_chronological',3,'event_seconds',1),
 ('review_worker_run_front','review_worker_run_chronological',4,'event_nanos',1),
 ('review_worker_run_front','review_worker_run_chronological',5,'physical_order',1),
 ('review_worker_run_front','review_worker_run_chronological',6,'id',1),
 ('review_delivery_child_candidates','review_delivery_child_candidates_pull',0,'project_id',0),
 ('review_delivery_child_candidates','review_delivery_child_candidates_pull',1,'pull_number',0),
 ('review_delivery_child_candidates','review_delivery_child_candidates_pull',2,'id',0)
 ), canonical AS (SELECT *, 'BINARY' AS collation FROM expected), actual AS (
 SELECT t.tbl,i.name,x.seqno,x.name,x."desc",x.coll
 FROM (SELECT DISTINCT tbl,idx FROM expected) t
 JOIN pragma_index_list(t.tbl) i ON i.name=t.idx AND i.origin='c' AND i."unique"=0 AND i.partial=0
 JOIN pragma_index_xinfo(i.name) x ON x."key"=1
 )
 SELECT NOT EXISTS(SELECT * FROM canonical EXCEPT SELECT * FROM actual)
 AND NOT EXISTS(SELECT * FROM actual EXCEPT SELECT * FROM canonical)`).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return historyInconsistent()
	}
	return nil
}

// Validate derived source partition, counts and witness values rather
// than trusting a schema stamp or repairing signed evidence.
func ValidateRunOrderBasis(ctx context.Context, q HistoryQuery) error {
	if err := validateRunOrderBasisIndexes(ctx, q); err != nil {
		return err
	}
	for _, query := range []string{
		`SELECT EXISTS(SELECT 1 FROM review_run_order_bases b
 LEFT JOIN review_workspace w ON w.project_id=b.project_id
 WHERE w.project_id IS NULL OR typeof(b.effective_revision)<>'integer' OR typeof(b.prefix_end_order)<>'integer' OR b.effective_revision>w.revision)`,
		`SELECT EXISTS(SELECT 1 FROM review_run_order_transitions t
 LEFT JOIN review_run_order_bases b ON (b.project_id,b.pull_number,b.effective_revision)=(t.project_id,t.pull_number,t.effective_revision)
 WHERE b.prefix_end_order IS NOT t.prefix_end_order)
 OR EXISTS(SELECT 1 FROM review_run_order_bases b
 LEFT JOIN review_run_order_transitions t ON (b.project_id,b.pull_number,b.effective_revision)=(t.project_id,t.pull_number,t.effective_revision)
 WHERE t.prefix_end_order IS NOT b.prefix_end_order)`,
		`SELECT EXISTS(SELECT 1 FROM review_current_runs c
 JOIN review_run_memberships m ON (m.project_id,m.id,m.start_revision)=(c.project_id,c.id,c.start_revision)
 JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision)=(m.project_id,m.id,m.version_revision)
 LEFT JOIN review_worker_run_front f ON (f.project_id,f.id)=(c.project_id,c.id)
 LEFT JOIN review_delivery_child_candidates d ON (d.project_id,d.id)=(c.project_id,c.id)
 WHERE (v.source='worker-subagent' AND (d.id IS NOT NULL OR f.id IS NULL OR f.pull_number IS NOT c.pull_number OR
 f.physical_order IS NOT c.run_order OR f.start_revision IS NOT c.start_revision OR v.complete<>1 OR v.outcome<>'completed' OR v.channel<>'subagent'))
 OR (v.source<>'worker-subagent' AND (f.id IS NOT NULL OR d.id IS NULL OR d.pull_number IS NOT c.pull_number)))`,
		`SELECT EXISTS(SELECT 1 FROM review_worker_run_front f LEFT JOIN review_current_runs c ON (c.project_id,c.id)=(f.project_id,f.id) WHERE c.id IS NULL)`,
		`SELECT EXISTS(SELECT 1 FROM review_delivery_child_candidates d LEFT JOIN review_current_runs c ON (c.project_id,c.id)=(d.project_id,d.id) WHERE c.id IS NULL)`,
		`SELECT EXISTS(SELECT 1 FROM (SELECT project_id,pull_number,count(*) AS n FROM review_worker_run_front GROUP BY project_id,pull_number) f
 FULL OUTER JOIN review_worker_run_totals t ON (t.project_id,t.pull_number)=(f.project_id,f.pull_number) WHERE f.n IS NOT t.count)`,
	} {
		var bad bool
		if err := q.QueryRowContext(ctx, query).Scan(&bad); err != nil {
			return err
		}
		if bad {
			return historyInconsistent()
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT v.started_at,v.finished_at,f.event_known,f.event_seconds,f.event_nanos
 FROM review_worker_run_front f
 JOIN review_run_memberships m ON (m.project_id,m.id,m.start_revision)=(f.project_id,f.id,f.start_revision)
 JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision)=(m.project_id,m.id,m.version_revision)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var started, finished string
		var known bool
		var seconds, nanos int64
		if err := rows.Scan(&started, &finished, &known, &seconds, &nanos); err != nil {
			return err
		}
		k, s, n := producerEventTime(started, finished)
		if (k != known || s != seconds || n != nanos) || !known && (started != "" || finished != "") {
			return historyInconsistent()
		}
	}
	return rows.Err()
}
