package reviews

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

// HistoryQuery is satisfied by standard SQL databases, connections and
// transactions. Validation reads only; its caller owns the snapshot/deadline.
type HistoryQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ValidateHistoryReferences checks committed version-four membership graphs.
// Exact DDL and ordinary foreign-key checks remain the inspection owner's job.
// This does not turn imported display records into native capture authority.
func ValidateHistoryReferences(ctx context.Context, q HistoryQuery) error {
	for _, query := range historyReferenceQueries() {
		var found int
		err := q.QueryRowContext(ctx, query).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		return historyInconsistent()
	}
	return nil
}

// Startup migration reuses these exact checks inside its exclusive transaction.
func historyReferenceQueries() []string {
	queries := []string{
		// Anchor snapshots may survive below the floor; the published window
		// must be complete and the floor row itself must still exist.
		`SELECT 1 FROM metadata m
 LEFT JOIN review_workspace w ON w.project_id=substr(m.key,length('` + core.ReviewHistoryFloorPrefix + `')+1)
 LEFT JOIN review_snapshots f ON f.project_id=w.project_id AND f.revision=CAST(m.value AS INTEGER)
 WHERE m.key GLOB '` + core.ReviewHistoryFloorPrefix + `*'
 AND (w.project_id IS NULL OR f.project_id IS NULL OR f.revision<1 OR f.revision>w.revision
 OR CAST(f.revision AS TEXT)<>m.value OR
 (SELECT count(*) FROM review_snapshots s WHERE s.project_id=w.project_id AND s.revision BETWEEN f.revision AND w.revision
   AND typeof(s.revision)='integer')<>w.revision-f.revision+1) LIMIT 1`,
		`SELECT 1 FROM review_snapshots s LEFT JOIN review_workspace w ON w.project_id=s.project_id
 WHERE w.project_id IS NULL OR typeof(s.revision)!='integer' OR s.revision>w.revision LIMIT 1`,
		`SELECT 1 FROM review_workspace w LEFT JOIN review_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id WHERE s.project_id IS NULL OR s.revision!=w.revision LIMIT 1`,
	}
	equal := func(a, b string, columns []string) string {
		parts := []string{a + ".project_id=" + b + ".project_id"}
		for _, column := range columns {
			parts = append(parts, a+"."+column+"="+b+"."+column)
		}
		return strings.Join(parts, " AND ")
	}
	for _, spec := range []historyRecordSpec{historyPullRecord, historyRunRecord, historyAttemptRecord, historyRetiredRecord} {
		queries = append(queries, historyIntervalOverlapQuery(spec.memberships, spec.keys))
		// Logical-key overlap is already invalid. Any overlap at one placement
		// is therefore invalid too, without joining every historical pair.
		queries = append(queries, historyIntervalOverlapQuery(spec.memberships, spec.placement))
		membershipKey := append([]string{}, spec.keys...)
		membershipKey = append(membershipKey, "start_revision")
		membershipKey = append(membershipKey, spec.placement...)
		queries = append(queries, "SELECT 1 FROM "+spec.current+" c LEFT JOIN review_workspace w ON w.project_id=c.project_id LEFT JOIN "+spec.memberships+" m ON "+equal("c", "m", membershipKey)+" WHERE w.project_id IS NULL OR m.project_id IS NULL OR m.start_revision>w.revision OR (m.end_revision IS NOT NULL AND w.revision>=m.end_revision) LIMIT 1")
		queries = append(queries, "SELECT 1 FROM "+spec.memberships+" m JOIN review_workspace w ON w.project_id=m.project_id LEFT JOIN "+spec.current+" c ON "+equal("m", "c", membershipKey)+" WHERE m.start_revision<=w.revision AND (m.end_revision IS NULL OR w.revision<m.end_revision) AND c.project_id IS NULL LIMIT 1")
	}
	// Sweep visibility boundaries rather than joining each child to every
	// parent interval. Aggregate equal revisions first: intervals are half-open,
	// so adjacent parent versions cover a child without a gap at their boundary.
	for _, table := range []string{"review_run_memberships", "review_attempt_memberships"} {
		queries = append(queries, historyOwnerCoverageQueryAtFloor(table, "COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='"+core.ReviewHistoryFloorPrefix+"'||m.project_id),0)"))
	}
	return queries
}

func historyIntervalOverlapQuery(table string, keys []string) string {
	partition := strings.Join(append([]string{"project_id"}, keys...), ",")
	// ROW_NUMBER distinguishes the first row from a prior open-ended interval;
	// NULL is never replaced with a finite revision sentinel. If any intervals
	// overlap, an adjacent ordered pair overlaps, even for nested intervals.
	return `SELECT 1 FROM (
 SELECT start_revision,LAG(end_revision) OVER scope AS previous_end,ROW_NUMBER() OVER scope AS ordinal
 FROM ` + table + ` WINDOW scope AS (PARTITION BY ` + partition + ` ORDER BY start_revision)
) WHERE ordinal>1 AND (previous_end IS NULL OR start_revision<previous_end) LIMIT 1`
}

func historyOwnerCoverageQuery(table string) string {
	return historyOwnerCoverageQueryAtFloor(table, "0")
}

func historyOwnerCoverageQueryAtFloor(table, floor string) string {
	return `WITH parents AS (
 SELECT m.*,` + floor + ` AS floor FROM review_pull_memberships m
 WHERE m.end_revision IS NULL OR m.end_revision>` + floor + `
), dependents AS (
 SELECT m.*,` + floor + ` AS floor FROM ` + table + ` m
 WHERE m.end_revision IS NULL OR m.end_revision>` + floor + `
), events AS (
 SELECT project_id,number AS pull_number,max(start_revision,floor) AS revision,1 AS parent_delta,0 AS child_delta FROM parents
 UNION ALL SELECT project_id,number,end_revision,-1,0 FROM parents WHERE end_revision IS NOT NULL
 UNION ALL SELECT project_id,pull_number,max(start_revision,floor),0,1 FROM dependents
 UNION ALL SELECT project_id,pull_number,end_revision,0,-1 FROM dependents WHERE end_revision IS NOT NULL
), boundaries AS (
 SELECT project_id,pull_number,revision,SUM(parent_delta) AS parent_delta,SUM(child_delta) AS child_delta
 FROM events GROUP BY project_id,pull_number,revision
), visibility AS (
 SELECT SUM(parent_delta) OVER scope AS parents,SUM(child_delta) OVER scope AS children
 FROM boundaries WINDOW scope AS (PARTITION BY project_id,pull_number ORDER BY revision ROWS UNBOUNDED PRECEDING)
)
SELECT 1 FROM visibility WHERE children>0 AND parents=0 LIMIT 1`
}

// ReviewSizeCompletionLayout checks exact additive objects without changing
// the independent v4–v15 history definitions. Backup calls this with the
// retained reviews version and separately validates the interval contents.
func ReviewSizeCompletionLayout(ctx context.Context, q HistoryQuery, required bool) error {
	incompatible := func() error {
		return core.Fail("schema_incompatible", "The retained review size witness does not match its schema version.", 500)
	}
	for _, ddl := range ReviewSizeCompletionSchemaSQL() {
		parts := strings.Fields(ddl)
		kind, name := strings.ToLower(parts[1]), parts[2]
		if kind == "unique" {
			kind, name = "index", parts[3]
		}
		var actualKind, actualDDL string
		var matches int
		err := q.QueryRowContext(ctx, `SELECT type,CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql ELSE '' END,
 COUNT(*) OVER () FROM sqlite_schema WHERE name=? COLLATE NOCASE LIMIT 1`, name).Scan(&actualKind, &actualDDL, &matches)
		if errors.Is(err, sql.ErrNoRows) && !required {
			continue
		}
		if errors.Is(err, sql.ErrNoRows) {
			return incompatible()
		}
		if err != nil {
			return err
		}
		if !required || matches != 1 || kind != actualKind || reviewSchemaDefinition(ddl) != reviewSchemaDefinition(actualDDL) {
			return incompatible()
		}
	}
	var unexpected bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE tbl_name='review_size_completions' COLLATE NOCASE
 AND sql IS NOT NULL AND NOT ((type='table' AND name='review_size_completions')
 OR (type='index' AND name IN ('review_size_completions_open','review_size_completions_ended'))))`).Scan(&unexpected); err != nil {
		return err
	}
	if unexpected {
		return incompatible()
	}
	return nil
}

// ValidateReviewSizeCompletion proves the retained sparse result from the
// authoritative membership edges, without using the writer's state machine.
// For a given pull, the visible-owner count and eligible-run count are
// functions of the signed revision. Checking their net boundary deltas proves
// equality over the complete retained window, including a genuine zero and a
// witness that began before the retention floor. This is maintenance, never a
// queue/page read. Call after validating the canonical history and floor.
func ValidateReviewSizeCompletion(ctx context.Context, q HistoryQuery) error {
	for _, query := range []string{
		`SELECT 1 FROM review_size_completions c
 LEFT JOIN review_workspace w ON w.project_id=c.project_id
 WHERE w.project_id IS NULL OR typeof(c.project_id)!='text' OR typeof(c.pull_number)!='integer'
 OR c.pull_number NOT BETWEEN 1 AND 2147483647 OR typeof(c.start_revision)!='integer'
 OR c.start_revision<1 OR c.start_revision>w.revision OR typeof(c.completed_count)!='integer'
 OR c.completed_count<0 OR (c.end_revision IS NOT NULL AND (typeof(c.end_revision)!='integer'
 OR c.end_revision<=c.start_revision OR c.end_revision>w.revision)) LIMIT 1`,
		historyIntervalOverlapQuery("review_size_completions", []string{"pull_number"}),
		`WITH window AS (
  SELECT w.project_id,COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='` + core.ReviewHistoryFloorPrefix + `'||w.project_id),1) AS floor
  FROM review_workspace w
 ), intervals AS (
  SELECT m.project_id,m.number AS pull,max(m.start_revision,w.floor) AS lo,m.end_revision AS hi,1 AS owners,0 AS runs
  FROM window w JOIN review_pull_memberships m USING(project_id) WHERE m.end_revision IS NULL OR m.end_revision>w.floor
  UNION ALL
  SELECT m.project_id,m.pull_number,max(m.start_revision,w.floor),m.end_revision,0,1
  FROM window w JOIN review_run_memberships m USING(project_id)
  JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision,v.pull_number)=(m.project_id,m.id,m.version_revision,m.pull_number)
  WHERE (m.end_revision IS NULL OR m.end_revision>w.floor) AND v.outcome='completed' AND v.complete=1 AND v.attributable=1
  UNION ALL
  SELECT c.project_id,c.pull_number,max(c.start_revision,w.floor),c.end_revision,-1,-c.completed_count
  FROM window w JOIN review_size_completions c USING(project_id) WHERE c.end_revision IS NULL OR c.end_revision>w.floor
 ), edges AS (
  SELECT project_id,pull,lo AS revision,owners,runs FROM intervals
  UNION ALL SELECT project_id,pull,hi,-owners,-runs FROM intervals WHERE hi IS NOT NULL
 )
 SELECT 1 FROM edges GROUP BY project_id,pull,revision HAVING sum(owners)<>0 OR sum(runs)<>0 LIMIT 1`,
	} {
		var damaged int
		err := q.QueryRowContext(ctx, query).Scan(&damaged)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		return historyInconsistent()
	}
	return nil
}
