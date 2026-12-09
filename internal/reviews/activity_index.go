package reviews

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

const ActivityIndexDomain = "review_activity_index"

// ActivityIndexSchemaSQL is independently versioned: older signed artifacts
// must keep their original physical layout during inspection and restore.
func ActivityIndexSchemaSQL() []string {
	return []string{
		`CREATE TABLE review_activity_current (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('run','attempt')),
 source TEXT NOT NULL,
 identity TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number>0),
 finish_seconds INTEGER,
 finish_nanos INTEGER,
 channel TEXT NOT NULL CHECK(channel IN ('hosted','cli')),
 classification TEXT NOT NULL CHECK(classification IN ('complete','incomplete','failed','held','interrupted','unproven','undated')),
 PRIMARY KEY(project_id,kind,source,identity),
 CHECK((classification='undated' AND finish_seconds IS NULL AND finish_nanos IS NULL) OR
       (classification<>'undated' AND finish_seconds IS NOT NULL AND finish_nanos IS NOT NULL AND finish_nanos BETWEEN 0 AND 999999999))
 );`,
		`CREATE INDEX review_activity_project_time ON review_activity_current(project_id,kind,finish_seconds,finish_nanos) WHERE finish_seconds IS NOT NULL`,
		`CREATE INDEX review_activity_pull_time ON review_activity_current(project_id,kind,pull_number,finish_seconds,finish_nanos) WHERE finish_seconds IS NOT NULL`,
		`CREATE TABLE review_activity_undated (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('run','attempt')),
 pull_number INTEGER NOT NULL CHECK(pull_number>=0),
 count INTEGER NOT NULL CHECK(count>0),
 PRIMARY KEY(project_id,kind,pull_number)
 );`,
	}
}

type activityIndexWriter interface {
	HistoryQuery
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type activityIndexRow struct {
	project, kind, source, identity  string
	pull                             int64
	channel, state, reason, finished string
	complete                         bool
}

const activityRunSource = `SELECT c.project_id,'',c.id,c.pull_number,v.channel,v.outcome,'',v.complete,v.finished_at FROM review_current_runs c
 JOIN review_run_memberships m ON (m.project_id,m.id,m.start_revision)=(c.project_id,c.id,c.start_revision)
 JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision)=(m.project_id,m.id,m.version_revision)
 WHERE v.channel IN ('hosted','cli') AND (v.finished_at='' OR v.outcome='completed')`
const activityAttemptSource = `SELECT c.project_id,c.source,c.source_attempt_id,c.pull_number,v.channel,v.state,v.reason,0,v.finished_at FROM review_current_attempts c
 JOIN review_attempt_memberships m ON (m.project_id,m.source,m.source_attempt_id,m.start_revision)=(c.project_id,c.source,c.source_attempt_id,c.start_revision)
 JOIN review_attempt_versions v ON (v.project_id,v.source,v.source_attempt_id,v.version_revision)=(m.project_id,m.source,m.source_attempt_id,m.version_revision)
 WHERE v.channel IN ('hosted','cli') AND v.state IN ('failed','held','rate_limited','uncertain','unknown','skipped','cancelled')`

func (r *activityIndexRow) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&r.project, &r.source, &r.identity, &r.pull, &r.channel, &r.state, &r.reason, &r.complete, &r.finished)
}

func (r activityIndexRow) fields() (classification string, seconds, nanos sql.NullInt64, err error) {
	if r.finished == "" {
		return "undated", seconds, nanos, nil
	}
	at, err := parseTimestamp(r.finished, true)
	if err != nil {
		return "", seconds, nanos, historyInconsistent()
	}
	seconds = sql.NullInt64{Int64: at.Unix(), Valid: true}
	nanos = sql.NullInt64{Int64: int64(at.Nanosecond()), Valid: true}
	switch {
	case r.kind == "run" && r.complete:
		classification = "complete"
	case r.kind == "run":
		classification = "incomplete"
	case r.reason == "execution_interrupted":
		classification = "interrupted"
	case r.state == "failed":
		classification = "failed"
	case r.state == "held" || r.state == "rate_limited":
		classification = "held"
	default:
		classification = "unproven"
	}
	return classification, seconds, nanos, nil
}

func activityIndexBump(ctx context.Context, q activityIndexWriter, project, kind string, pull int64, add bool) error {
	if pull < 1 {
		return historyInconsistent()
	}
	// Each undated identity contributes to the project-wide and pull totals.
	// Change both buckets together rather than submitting the same indexed
	// operation per scope. Keep a strict two-row conservation check.
	if add {
		writes, err := q.ExecContext(ctx, `INSERT INTO review_activity_undated VALUES(?1,?2,0,1),(?1,?2,?3,1)
 ON CONFLICT(project_id,kind,pull_number) DO UPDATE SET count=count+1
 WHERE typeof(count)='integer' AND count BETWEEN 1 AND 9223372036854775806`, project, kind, pull)
		if err != nil {
			return err
		}
		if n, err := writes.RowsAffected(); err != nil {
			return err
		} else if n != 2 {
			return historyInconsistent()
		}
		return nil
	}
	gone, err := q.ExecContext(ctx, `DELETE FROM review_activity_undated
 WHERE project_id=? AND kind=? AND pull_number IN (0,?) AND typeof(count)='integer' AND count=1`, project, kind, pull)
	if err != nil {
		return err
	}
	deleted, err := gone.RowsAffected()
	if err != nil {
		return err
	}
	if deleted == 2 {
		return nil
	}
	updated, err := q.ExecContext(ctx, `UPDATE review_activity_undated SET count=count-1
 WHERE project_id=? AND kind=? AND pull_number IN (0,?) AND typeof(count)='integer' AND count>1`, project, kind, pull)
	if err != nil {
		return err
	}
	if n, err := updated.RowsAffected(); err != nil {
		return err
	} else if deleted+n != 2 {
		return historyInconsistent()
	}
	return nil
}

func activityIndexInsert(ctx context.Context, q activityIndexWriter, r activityIndexRow) error {
	class, sec, nano, err := r.fields()
	if err != nil {
		return err
	}
	if _, err = q.ExecContext(ctx, `INSERT INTO review_activity_current VALUES(?,?,?,?,?,?,?,?,?)`, r.project, r.kind, r.source, r.identity, r.pull, sec, nano, r.channel, class); err != nil {
		return err
	}
	if class == "undated" {
		return activityIndexBump(ctx, q, r.project, r.kind, r.pull, true)
	}
	return nil
}

func activityIndexSource(kind string) string {
	if kind == "run" {
		return activityRunSource
	}
	return activityAttemptSource
}

func activityIndexKey(change historyCurrentChange) (kind, source, identity string) {
	switch change.spec.current {
	case historyRunRecord.current:
		return "run", "", change.keys[0].(string)
	case historyAttemptRecord.current:
		return "attempt", change.keys[0].(string), change.keys[1].(string)
	default:
		return "", "", ""
	}
}

// Synchronize the current-only projection inside the authoritative pointer
// transaction, after its changes. Earlier versions remain entirely untouched.
func updateActivityIndex(ctx context.Context, q activityIndexWriter, project string, change historyCurrentChange) error {
	kind, source, id := activityIndexKey(change)
	if kind == "" {
		return nil
	}
	var pull int64
	var class string
	err := q.QueryRowContext(ctx, `DELETE FROM review_activity_current
 WHERE project_id=? AND kind=? AND source=? AND identity=? RETURNING pull_number,classification`, project, kind, source, id).Scan(&pull, &class)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && class == "undated" {
		if err = activityIndexBump(ctx, q, project, kind, pull, false); err != nil {
			return err
		}
	}
	if change.values == nil {
		return nil
	}
	r := activityIndexRow{kind: kind}
	query := activityIndexSource(kind) + " AND c.project_id=?"
	args := []any{project}
	if kind == "run" {
		query += " AND c.id=?"
		args = append(args, id)
	} else {
		query += " AND c.source=? AND c.source_attempt_id=?"
		args = append(args, source, id)
	}
	if err = r.scan(q.QueryRowContext(ctx, query, args...)); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	return activityIndexInsert(ctx, q, r)
}

func walkActivityIndexSource(ctx context.Context, q HistoryQuery, fn func(activityIndexRow) error) error {
	for _, kind := range []string{"run", "attempt"} {
		if err := func() error {
			rows, err := q.QueryContext(ctx, activityIndexSource(kind))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				row := activityIndexRow{kind: kind}
				if err := row.scan(rows); err != nil {
					return err
				}
				if err := fn(row); err != nil {
					return err
				}
			}
			return rows.Err()
		}(); err != nil {
			return err
		}
	}
	return nil
}

func checkActivityIndex(ctx context.Context, conn *sql.Conn, version int) error {
	if version == 0 {
		return nil
	}
	for _, definition := range ActivityIndexSchemaSQL() {
		parts := strings.Fields(definition)
		var retained string
		err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type=? AND name=?`, strings.ToLower(parts[1]), parts[2]).Scan(&retained)
		if errors.Is(err, sql.ErrNoRows) {
			return historyInconsistent()
		}
		if err != nil {
			return err
		}
		if retained != strings.TrimSuffix(definition, ";") {
			return historyInconsistent()
		}
	}
	return ValidateActivityIndex(ctx, conn)
}

func backfillActivityIndex(ctx context.Context, conn *sql.Conn) error {
	return walkActivityIndexSource(ctx, conn, func(r activityIndexRow) error { return activityIndexInsert(ctx, conn, r) })
}

// ValidateActivityIndex proves the signed current projection from immutable
// retained records. Verification is maintenance, never part of an HTTP read.
func ValidateActivityIndex(ctx context.Context, q HistoryQuery) error {
	switch q := q.(type) {
	case *sql.DB:
		// A source cursor stays open during exact projection checks. Reserve
		// one snapshot rather than asking the pool for a second connection.
		tx, err := q.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return validateActivityIndex(ctx, tx)
	case *sql.Tx, *sql.Conn:
		return validateActivityIndex(ctx, q)
	default:
		return errors.New("activity validation requires a database or connection-bound snapshot")
	}
}

// q must be bound to the caller's existing snapshot on one connection.
func validateActivityIndex(ctx context.Context, q HistoryQuery) error {
	type scope struct {
		project, kind string
		pull          int64
	}
	undated := map[scope]int64{}
	var expected, actual int64
	// Batch exact comparisons against the projection. Keep both the SQL size
	// and transient argument storage bounded independently of archive size.
	const batchRows = 64
	const rowArgs = 9
	const tuple = "(?,?,?,?,?,?,?,?,?),"
	args := make([]any, 0, batchRows*rowArgs)
	verifyBatch := func() error {
		if len(args) == 0 {
			return nil
		}
		var matches int
		query := `WITH expected(project_id,kind,source,identity,pull_number,channel,classification,finish_seconds,finish_nanos) AS (VALUES ` +
			strings.TrimSuffix(strings.Repeat(tuple, len(args)/rowArgs), ",") + `)
 SELECT count(*) FROM expected e JOIN review_activity_current a
 ON (a.project_id,a.kind,a.source,a.identity)=(e.project_id,e.kind,e.source,e.identity)
 AND (a.pull_number,a.channel,a.classification)=(e.pull_number,e.channel,e.classification)
 AND a.finish_seconds IS e.finish_seconds AND a.finish_nanos IS e.finish_nanos`
		if err := q.QueryRowContext(ctx, query, args...).Scan(&matches); err != nil {
			return err
		}
		if matches != len(args)/rowArgs {
			return historyInconsistent()
		}
		clear(args)
		args = args[:0]
		return nil
	}
	if err := walkActivityIndexSource(ctx, q, func(r activityIndexRow) error {
		class, sec, nano, err := r.fields()
		if err != nil {
			return err
		}
		args = append(args, r.project, r.kind, r.source, r.identity, r.pull, r.channel, class, sec, nano)
		expected++
		if class == "undated" {
			undated[scope{r.project, r.kind, r.pull}]++
			undated[scope{r.project, r.kind, 0}]++
		}
		if len(args) == cap(args) {
			return verifyBatch()
		}
		return nil
	}); err != nil {
		return err
	}
	if err := verifyBatch(); err != nil {
		return err
	}
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM review_activity_current").Scan(&actual); err != nil {
		return err
	}
	if actual != expected {
		return historyInconsistent()
	}
	rows, err := q.QueryContext(ctx, `SELECT project_id,kind,pull_number,count,typeof(count) FROM review_activity_undated`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var s scope
		var n int64
		var storageType string
		if err := rows.Scan(&s.project, &s.kind, &s.pull, &n, &storageType); err != nil {
			return err
		}
		if storageType != "integer" || undated[s] != n || n < 1 {
			return historyInconsistent()
		}
		delete(undated, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(undated) != 0 {
		return historyInconsistent()
	}
	return nil
}
