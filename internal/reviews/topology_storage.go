package reviews

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/benhook1013/FireController/internal/core"
)

// ReviewTopologySchemaVersion is an additive startup fence. Every writer
// publishing a workspace revision must also publish its topology boundaries.
const ReviewTopologySchemaVersion = 17

// ReviewTopologySchemaSQL is the exact, additive persisted topology layout.
// Its sparse intervals do not pin snapshots that precede the readable floor.
func ReviewTopologySchemaSQL() []string {
	return []string{
		`CREATE TABLE review_topology_claims (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('head','delivery','all_head')),
 repository_id INTEGER NOT NULL CHECK(typeof(repository_id)='integer' AND ((kind IN ('head','all_head') AND repository_id>0) OR (kind='delivery' AND repository_id=0))),
 ref TEXT NOT NULL CHECK(typeof(ref)='text' AND length(CAST(ref AS BLOB)) BETWEEN 1 AND 255),
 start_revision INTEGER NOT NULL CHECK(typeof(start_revision)='integer' AND start_revision>=1),
 end_revision INTEGER CHECK(end_revision IS NULL OR (typeof(end_revision)='integer' AND end_revision>start_revision)),
 claims INTEGER NOT NULL CHECK(typeof(claims)='integer' AND claims BETWEEN 1 AND 2147483647),
 sum_open_pull_numbers INTEGER NOT NULL CHECK(typeof(sum_open_pull_numbers)='integer' AND sum_open_pull_numbers BETWEEN 0 AND 2305843008139952128 AND sum_open_pull_numbers<=claims*2147483647 AND (kind='head' OR (kind='all_head' AND sum_open_pull_numbers>=claims) OR (kind='delivery' AND sum_open_pull_numbers=0))),
 PRIMARY KEY(project_id,kind,repository_id,ref,start_revision)
);`,
		`CREATE UNIQUE INDEX review_topology_claims_open ON review_topology_claims(project_id,kind,repository_id,ref) WHERE end_revision IS NULL;`,
		`CREATE INDEX review_topology_claims_ended ON review_topology_claims(project_id,end_revision,kind,repository_id,ref,start_revision) WHERE end_revision IS NOT NULL;`,
	}
}

// ReviewTopologyLayout proves the exact table and index definitions and rejects
// extra objects attached to this projection, including executable triggers.
func ReviewTopologyLayout(ctx context.Context, q HistoryQuery, required bool) error {
	definitions := ReviewTopologySchemaSQL()
	expected := map[string]struct{ kind, ddl string }{
		"review_topology_claims":       {"table", definitions[0]},
		"review_topology_claims_open":  {"index", definitions[1]},
		"review_topology_claims_ended": {"index", definitions[2]},
	}
	incompatible := func() error {
		return core.Fail("schema_incompatible", "The retained review topology witness does not match its schema version.", 500)
	}
	rows, err := q.QueryContext(ctx, `SELECT type,name,CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql END FROM sqlite_schema
 WHERE lower(name) GLOB 'review_topology_claims*' OR (lower(tbl_name)='review_topology_claims' AND sql IS NOT NULL)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, name string
		var ddl sql.NullString
		if err := rows.Scan(&kind, &name, &ddl); err != nil {
			return err
		}
		exact, ok := expected[name]
		if !required || !ok || !ddl.Valid || kind != exact.kind || reviewSchemaDefinition(ddl.String) != reviewSchemaDefinition(exact.ddl) {
			return incompatible()
		}
		delete(expected, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if required && len(expected) != 0 {
		return incompatible()
	}
	return nil
}

type reviewTopologyKey struct {
	kind string
	repo int64
	ref  string
}

type reviewTopologyCounts struct{ claims, sum int64 }

const reviewTopologyMaxPull = int64(1<<31 - 1)
const reviewTopologyMaxSum = reviewTopologyMaxPull * (reviewTopologyMaxPull + 1) / 2

func (c reviewTopologyCounts) valid(k reviewTopologyKey) bool {
	return c.claims >= 0 && c.claims <= reviewTopologyMaxPull && c.sum >= 0 && c.sum <= reviewTopologyMaxSum &&
		c.sum <= c.claims*reviewTopologyMaxPull && (k.kind == "head" || k.kind == "all_head" && c.sum >= c.claims || k.kind == "delivery" && c.sum == 0)
}

func (c reviewTopologyCounts) plus(delta reviewTopologyCounts) reviewTopologyCounts {
	return reviewTopologyCounts{c.claims + delta.claims, c.sum + delta.sum}
}

const reviewTopologyVisiblePull = `SELECT v.state, v.metadata_json, typeof(v.delivery_selected), v.delivery_selected
 FROM (
  SELECT version_revision,end_revision FROM review_pull_memberships
  WHERE project_id=?1 AND number=?2 AND start_revision<=?3 ORDER BY start_revision DESC LIMIT 1
 ) AS p
 LEFT JOIN review_pull_versions v ON (v.project_id,v.number,v.version_revision)=(?1,?2,p.version_revision)
 WHERE (p.end_revision IS NULL OR p.end_revision>?3)
 AND NOT EXISTS (
  SELECT 1 FROM (
   SELECT end_revision FROM review_retired_memberships
   WHERE project_id=?1 AND number=?2 AND start_revision<=?3 ORDER BY start_revision DESC LIMIT 1
  ) AS retired WHERE retired.end_revision IS NULL OR retired.end_revision>?3
 )`

// readReviewTopologyAuthority reconstructs only one pull and its retirement
// at one revision. Use the newest start even if it has ended; never reseek an
// older interval. The caller proves the predecessor's non-overlap/cutoff.
func readReviewTopologyAuthority(ctx context.Context, q HistoryQuery, project string, pull, revision int64, record func(reviewTopologyKey, int64) error) error {
	if pull < 1 || pull > reviewTopologyMaxPull || revision < 1 {
		return historyInconsistent()
	}
	var state, raw, selectedType sql.NullString
	var selected sql.NullInt64
	err := q.QueryRowContext(ctx, reviewTopologyVisiblePull, project, pull, revision).Scan(&state, &raw, &selectedType, &selected)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !state.Valid || !raw.Valid || selectedType.String != "integer" || !selected.Valid || (selected.Int64 != 0 && selected.Int64 != 1) {
		return historyInconsistent()
	}
	if selected.Int64 == 0 {
		return nil
	}
	// The old queue reader validated selected, non-retired rows even if
	// terminal. Refuse a predecessor not proven by those same metadata rules.
	m, err := ReadPullMetadata(raw.String, state.String)
	if err != nil {
		return err
	}
	if m.Branches == nil {
		return nil
	}
	// Merged, closed and other terminal claims compete with a merged
	// ordering anchor. Keep them separate from active display topology.
	if err := record(reviewTopologyKey{"all_head", m.Branches.HeadRepositoryID, m.Branches.HeadRef}, pull); err != nil {
		return err
	}
	if state.String != "open" && state.String != "unknown" {
		return nil
	}
	representative := int64(0)
	if state.String == "open" {
		representative = pull
	}
	if err := record(reviewTopologyKey{"head", m.Branches.HeadRepositoryID, m.Branches.HeadRef}, representative); err != nil {
		return err
	}
	return record(reviewTopologyKey{"delivery", 0, m.Branches.DeliveryRef}, 0)
}

func (w *historySnapshotWrite) stageReviewTopology(ctx context.Context, tx *sql.Tx, previousRevision int64, keys []string) error {
	pulls := map[int64]struct{}{}
	for _, key := range keys {
		change := w.pending[key]
		if change.spec.current == historyPullRecord.current || change.spec.current == historyRetiredRecord.current {
			pull, ok := change.keys[0].(int64)
			if !ok {
				return historyInconsistent()
			}
			pulls[pull] = struct{}{}
		}
	}
	q := w.historyRead(tx)
	deltas := map[reviewTopologyKey]reviewTopologyCounts{}
	for pull := range pulls {
		for _, change := range []struct{ revision, sign int64 }{{previousRevision, -1}, {w.revision, 1}} {
			if change.revision == 0 {
				continue
			}
			if err := readReviewTopologyAuthority(ctx, q, w.project, pull, change.revision, func(key reviewTopologyKey, num int64) error {
				deltas[key] = deltas[key].plus(reviewTopologyCounts{change.sign, change.sign * num})
				return nil
			}); err != nil {
				return err
			}
		}
	}
	order := make([]reviewTopologyKey, 0, len(deltas))
	for key, delta := range deltas {
		if delta != (reviewTopologyCounts{}) {
			order = append(order, key)
		}
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		if a.repo != b.repo {
			return a.repo < b.repo
		}
		return a.ref < b.ref
	})
	for _, key := range order {
		var prior reviewTopologyCounts
		var start int64
		err := w.scan(ctx, tx, `SELECT start_revision,claims,sum_open_pull_numbers FROM review_topology_claims
 WHERE project_id=? AND kind=? AND repository_id=? AND ref=? AND end_revision IS NULL`,
			[]any{w.project, key.kind, key.repo, key.ref}, &start, &prior.claims, &prior.sum)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && (start < 1 || start > previousRevision || prior.claims < 1 || !prior.valid(key)) {
			return historyInconsistent()
		}
		next := prior.plus(deltas[key])
		if !next.valid(key) {
			return historyInconsistent()
		}
		if start != 0 {
			closed, err := w.exec(ctx, tx, `UPDATE review_topology_claims SET end_revision=?
 WHERE project_id=? AND kind=? AND repository_id=? AND ref=? AND start_revision=? AND end_revision IS NULL`,
				w.revision, w.project, key.kind, key.repo, key.ref, start)
			if err != nil {
				return err
			}
			if n, err := closed.RowsAffected(); err != nil || n != 1 {
				return historyInconsistent()
			}
		}
		if next.claims != 0 {
			if _, err := w.exec(ctx, tx, `INSERT INTO review_topology_claims VALUES(?,?,?,?,?,NULL,?,?)`,
				w.project, key.kind, key.repo, key.ref, w.revision, next.claims, next.sum); err != nil {
				return err
			}
		}
	}
	return nil
}

const reviewTopologyPage = 128

// Stage only real pull/retirement boundaries (plus the clipped floor) in
// private temporary storage. A long-lived pull is never joined to each
// unchanged snapshot or to every retained interval of its retirement.
func backfillReviewTopology(ctx context.Context, conn *sql.Conn) error {
	for _, statement := range []string{
		`CREATE TEMP TABLE fcd_topology_points(
 project TEXT NOT NULL, pull INTEGER NOT NULL CHECK(typeof(pull)='integer' AND pull BETWEEN 1 AND 2147483647),
 revision INTEGER NOT NULL CHECK(typeof(revision)='integer' AND revision>=1),
 floor INTEGER NOT NULL CHECK(typeof(floor)='integer' AND floor>=1),
 PRIMARY KEY(project,pull,revision)
) WITHOUT ROWID`,
		`CREATE TEMP TABLE fcd_topology_edges(
 project TEXT NOT NULL, kind TEXT NOT NULL, repo INTEGER NOT NULL, ref TEXT NOT NULL, revision INTEGER NOT NULL, claims INTEGER NOT NULL, sum_open INTEGER NOT NULL,
 PRIMARY KEY(project,kind,repo,ref,revision)
) WITHOUT ROWID`,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	floor := `COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='` + core.ReviewHistoryFloorPrefix + `'||m.project_id),1)`
	for _, table := range []string{"review_pull_memberships", "review_retired_memberships"} {
		// The canonical history and existing floors were checked before this
		// migration. The SELECT's table names and boundary expressions are fixed.
		for _, boundary := range []string{"max(m.start_revision," + floor + ")", "m.end_revision"} {
			if _, err := conn.ExecContext(ctx, `INSERT INTO temp.fcd_topology_points
 SELECT m.project_id,m.number,`+boundary+`,`+floor+`
 FROM `+table+` m WHERE (m.end_revision IS NULL OR m.end_revision>`+floor+`) AND `+boundary+` IS NOT NULL
 ON CONFLICT(project,pull,revision) DO NOTHING`); err != nil {
				return err
			}
		}
	}
	if err := stageReviewTopologyBackfill(ctx, conn); err != nil {
		return err
	}
	if err := publishReviewTopologyBackfill(ctx, conn); err != nil {
		return err
	}
	for _, name := range []string{"fcd_topology_edges", "fcd_topology_points"} {
		if _, err := conn.ExecContext(ctx, "DROP TABLE temp."+name); err != nil {
			return err
		}
	}
	return nil
}

func stageReviewTopologyBackfill(ctx context.Context, conn *sql.Conn) error {
	type point struct {
		project               string
		pull, revision, floor int64
	}
	var tail point
	for {
		page, err := readReviewTopologyPage(ctx, conn, `SELECT project,pull,revision,floor FROM temp.fcd_topology_points
 WHERE (project,pull,revision)>(?,?,?) ORDER BY project,pull,revision LIMIT ?`, func(p *point) []any {
			return []any{&p.project, &p.pull, &p.revision, &p.floor}
		}, tail.project, tail.pull, tail.revision)
		if err != nil {
			return err
		}
		for _, p := range page {
			tail = p
			for _, change := range []struct{ revision, sign int64 }{{p.revision - 1, -1}, {p.revision, 1}} {
				if change.revision < p.floor {
					continue
				}
				if err := readReviewTopologyAuthority(ctx, conn, p.project, p.pull, change.revision, func(key reviewTopologyKey, num int64) error {
					_, err := conn.ExecContext(ctx, `INSERT INTO temp.fcd_topology_edges VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(project,kind,repo,ref,revision) DO UPDATE SET claims=claims+excluded.claims,sum_open=sum_open+excluded.sum_open`,
						p.project, key.kind, key.repo, key.ref, p.revision, change.sign, change.sign*num)
					return err
				}); err != nil {
					return err
				}
			}
		}
		if len(page) < reviewTopologyPage {
			return nil
		}
	}
}

func publishReviewTopologyBackfill(ctx context.Context, conn *sql.Conn) error {
	type boundary struct {
		project string
		key     reviewTopologyKey
		rev     int64
		delta   reviewTopologyCounts
	}
	var tail, active boundary
	var values reviewTopologyCounts
	emit := func(end any) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO review_topology_claims VALUES(?,?,?,?,?,?,?,?)`,
			active.project, active.key.kind, active.key.repo, active.key.ref, active.rev, end, values.claims, values.sum)
		return err
	}
	for {
		page, err := readReviewTopologyPage(ctx, conn, `SELECT project,kind,repo,ref,revision,claims,sum_open FROM temp.fcd_topology_edges
 WHERE (project,kind,repo,ref,revision)>(?,?,?,?,?) ORDER BY project,kind,repo,ref,revision LIMIT ?`, func(b *boundary) []any {
			return []any{&b.project, &b.key.kind, &b.key.repo, &b.key.ref, &b.rev, &b.delta.claims, &b.delta.sum}
		}, tail.project, tail.key.kind, tail.key.repo, tail.key.ref, tail.rev)
		if err != nil {
			return err
		}
		for _, b := range page {
			tail = b
			same := active.project == b.project && active.key == b.key
			if !same || b.delta != (reviewTopologyCounts{}) {
				if values.claims != 0 {
					var end any
					if same {
						end = b.rev
					}
					if err := emit(end); err != nil {
						return err
					}
				}
				if !same {
					values = reviewTopologyCounts{}
				}
				values = values.plus(b.delta)
				if !values.valid(b.key) {
					return historyInconsistent()
				}
				active = b
			}
		}
		if len(page) < reviewTopologyPage {
			break
		}
	}
	if values.claims != 0 {
		return emit(nil)
	}
	return nil
}

func readReviewTopologyPage[T any](ctx context.Context, q HistoryQuery, query string, targets func(*T) []any, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, append(args, reviewTopologyPage)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make([]T, 0, reviewTopologyPage)
	for rows.Next() {
		var value T
		if err := rows.Scan(targets(&value)...); err != nil {
			return nil, err
		}
		page = append(page, value)
	}
	return page, rows.Err()
}

// ValidateReviewTopologyHistory compares retained intervals with independent
// half-open slices derived from pull and retirement boundaries. Call only after checking the current topology layout; backup also proves
// the independently retained metadata and floors before this validation. This read-only
// maintenance check visits boundaries, not every pull in every snapshot.
func ValidateReviewTopologyHistory(ctx context.Context, db HistoryQuery) error {
	for _, query := range []string{
		`SELECT 1 FROM review_topology_claims c LEFT JOIN review_workspace w USING(project_id)
 WHERE w.project_id IS NULL OR c.start_revision>w.revision OR c.end_revision>w.revision LIMIT 1`,
		`SELECT 1 FROM (
 SELECT start_revision,claims,sum_open_pull_numbers,
 LAG(end_revision) OVER scope AS prior_end,LAG(claims) OVER scope AS prior_count,
 LAG(sum_open_pull_numbers) OVER scope AS prior_sum,ROW_NUMBER() OVER scope AS ordinal
 FROM review_topology_claims WINDOW scope AS (PARTITION BY project_id,kind,repository_id,ref ORDER BY start_revision)
 ) WHERE ordinal>1 AND (
 prior_end IS NULL OR prior_end>start_revision
 OR (prior_end=start_revision AND prior_count=claims AND prior_sum=sum_open_pull_numbers)
 ) LIMIT 1`,
		`WITH windows AS (
 SELECT project_id,COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='` + core.ReviewHistoryFloorPrefix + `'||w.project_id),1) AS floor
 FROM review_workspace w
 ), relevant AS (
 SELECT m.project_id,number,max(start_revision,w.floor) AS lo,end_revision AS hi
 FROM review_pull_memberships m JOIN windows w USING(project_id) WHERE m.end_revision IS NULL OR m.end_revision>w.floor
 UNION ALL
 SELECT m.project_id,number,max(start_revision,w.floor),end_revision
 FROM review_retired_memberships m JOIN windows w USING(project_id) WHERE m.end_revision IS NULL OR m.end_revision>w.floor
 ), boundaries AS (
 SELECT project_id,number,lo AS revision FROM relevant
 UNION SELECT project_id,number,hi FROM relevant WHERE hi IS NOT NULL
 ), slices AS (
 SELECT project_id,number,revision AS lo,
 LEAD(revision) OVER (PARTITION BY project_id,number ORDER BY revision) AS hi
 FROM boundaries
 ), visible AS (
 SELECT s.project_id,s.lo,s.hi,
 json_extract(v.metadata_json,'$.branches.head_repository_id') AS repo,
 json_extract(v.metadata_json,'$.branches.head_ref') AS head,
 json_extract(v.metadata_json,'$.branches.delivery_ref') AS delivery,
 s.number,v.state,CASE v.state WHEN 'open' THEN s.number ELSE 0 END AS open_number
 FROM slices s JOIN review_pull_memberships m
 ON (m.project_id,m.number,m.start_revision)=(s.project_id,s.number,(
 SELECT max(p.start_revision) FROM review_pull_memberships p
 WHERE (p.project_id,p.number)=(s.project_id,s.number) AND p.start_revision<=s.lo))
 JOIN review_pull_versions v
 ON (v.project_id,v.number,v.version_revision)=(m.project_id,m.number,m.version_revision)
 WHERE (m.end_revision IS NULL OR m.end_revision>s.lo)
 AND v.delivery_selected=1
 AND NOT EXISTS (
 SELECT 1 FROM review_retired_memberships r WHERE (r.project_id,r.number,r.start_revision)=(s.project_id,s.number,(
 SELECT max(prior.start_revision) FROM review_retired_memberships prior
 WHERE (prior.project_id,prior.number)=(s.project_id,s.number) AND prior.start_revision<=s.lo))
 AND (r.end_revision IS NULL OR r.end_revision>s.lo))
 ), intervals AS (
 SELECT project_id,'all_head' AS kind,repo,head AS ref,lo,hi,1 AS claims,number AS open_sum FROM visible WHERE repo IS NOT NULL
 UNION ALL SELECT project_id,'head',repo,head,lo,hi,1,open_number FROM visible WHERE repo IS NOT NULL AND state IN ('open','unknown')
 UNION ALL SELECT project_id,'delivery',0,delivery,lo,hi,1,0 FROM visible WHERE repo IS NOT NULL AND state IN ('open','unknown')
 UNION ALL
 SELECT c.project_id,c.kind,c.repository_id,c.ref,max(c.start_revision,w.floor),c.end_revision,-c.claims,-c.sum_open_pull_numbers
 FROM review_topology_claims c JOIN windows w USING(project_id) WHERE c.end_revision IS NULL OR c.end_revision>w.floor
 ), edges AS (
 SELECT project_id,kind,repo,ref,lo AS revision,claims,open_sum FROM intervals
 UNION ALL SELECT project_id,kind,repo,ref,hi,-claims,-open_sum FROM intervals WHERE hi IS NOT NULL
 )
 SELECT 1 FROM edges GROUP BY project_id,kind,repo,ref,revision
 HAVING sum(claims)<>0 OR sum(open_sum)<>0 LIMIT 1`,
	} {
		var invalidRow int
		err := db.QueryRowContext(ctx, query).Scan(&invalidRow)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		return core.Fail("schema_incompatible", "The retained review topology does not match pull and retirement history; no changes were applied.", 500)
	}
	return nil
}
