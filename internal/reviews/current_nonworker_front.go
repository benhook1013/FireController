package reviews

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

const CurrentNonworkerFrontDomain = "review_current_nonworker_front"

// Limit only the one-time lazy enrollment of a retained pull. Once enrolled,
// the index follows ordinary bounded writes; retained history has no run cap.
const currentNonworkerFrontEnrollLimit = 512

func CurrentNonworkerFrontSchemaSQL() []string {
	return []string{
		`CREATE TABLE review_nonworker_front_pulls (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 pull_number INTEGER NOT NULL CHECK(pull_number BETWEEN 1 AND 2147483647),
 indexed INTEGER NOT NULL CHECK(indexed IN (0,1)),
 PRIMARY KEY(project_id,pull_number)
 );`,
		`CREATE TABLE review_nonworker_run_front (
 project_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL,
 id TEXT NOT NULL,
 start_revision INTEGER NOT NULL CHECK(start_revision>0),
 physical_order INTEGER NOT NULL CHECK(physical_order>=0),
 event_known INTEGER NOT NULL CHECK(event_known IN (0,1)),
 event_seconds INTEGER NOT NULL,
 event_nanos INTEGER NOT NULL CHECK(event_nanos BETWEEN 0 AND 999999999),
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id,pull_number) REFERENCES review_nonworker_front_pulls(project_id,pull_number) ON DELETE CASCADE,
 CHECK(event_known=1 OR (event_seconds=0 AND event_nanos=0))
 );`,
		`CREATE INDEX review_nonworker_run_chronological ON review_nonworker_run_front(
 project_id,pull_number,event_known DESC,event_seconds DESC,event_nanos DESC,physical_order DESC,id DESC
 );`,
	}
}

func currentNonworkerFrontInstalled(ctx context.Context, q HistoryQuery) (bool, error) {
	var enabled bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key='schema:'||? AND value='1')`, CurrentNonworkerFrontDomain).Scan(&enabled)
	return enabled, err
}

func currentNonworkerFrontReady(ctx context.Context, q HistoryQuery, project string, pull int64) (bool, error) {
	enabled, err := currentNonworkerFrontInstalled(ctx, q)
	if err != nil || !enabled {
		return false, err
	}
	var ready bool
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_nonworker_front_pulls WHERE project_id=? AND pull_number=? AND indexed=1)`, project, pull).Scan(&ready)
	return ready, err
}

type nonworkerFrontMember struct {
	id, source, started, finished string
	pull, revision, order         int64
}

func (m nonworkerFrontMember) install(ctx context.Context, q activityIndexWriter, project string) error {
	known, seconds, nanos := producerEventTime(m.started, m.finished)
	if !known && (m.started != "" || m.finished != "") {
		return historyInconsistent()
	}
	_, err := q.ExecContext(ctx, `INSERT INTO review_nonworker_run_front
 (project_id,pull_number,id,start_revision,physical_order,event_known,event_seconds,event_nanos) VALUES(?,?,?,?,?,?,?,?)`,
		project, m.pull, m.id, m.revision, m.order, known, seconds, nanos)
	return err
}

const nonworkerFrontMemberSQL = `SELECT c.id,v.source,v.started_at,v.finished_at,c.pull_number,c.start_revision,c.run_order` + currentRecentRunFrom

// The source check preserves the existing worker/nonworker *ordering tie*.
// This projection confers neither a producer capability nor an order band.
func syncCurrentNonworkerFront(ctx context.Context, q activityIndexWriter, project, id string) error {
	if _, err := q.ExecContext(ctx, `DELETE FROM review_nonworker_run_front WHERE project_id=? AND id=?`, project, id); err != nil {
		return err
	}
	var m nonworkerFrontMember
	err := q.QueryRowContext(ctx, nonworkerFrontMemberSQL+`
 WHERE c.project_id=? AND c.id=? AND EXISTS(SELECT 1 FROM review_nonworker_front_pulls p
 WHERE (p.project_id,p.pull_number)=(c.project_id,c.pull_number) AND p.indexed=1)`, project, id).
		Scan(&m.id, &m.source, &m.started, &m.finished, &m.pull, &m.revision, &m.order)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || m.source == subagentSource {
		return err
	}
	return m.install(ctx, q, project)
}

// Enroll at most one untouched pull per writer transaction, after installing
// current references. Oversized legacy pulls retain the checked legacy path
// without repeating the enrollment probe on every future attempt update.
func enrollCurrentNonworkerFront(ctx context.Context, q activityIndexWriter, project string, pull int64) (bool, error) {
	var known bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_nonworker_front_pulls WHERE project_id=? AND pull_number=?)`, project, pull).Scan(&known); err != nil || known {
		return false, err
	}
	rows, err := q.QueryContext(ctx, nonworkerFrontMemberSQL+
		` WHERE c.project_id=? AND c.pull_number=? ORDER BY c.run_order DESC LIMIT ?`, project, pull, currentNonworkerFrontEnrollLimit+1)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var members []nonworkerFrontMember
	for rows.Next() {
		var m nonworkerFrontMember
		if err := rows.Scan(&m.id, &m.source, &m.started, &m.finished, &m.pull, &m.revision, &m.order); err != nil {
			return false, err
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	indexed := len(members) <= currentNonworkerFrontEnrollLimit
	if _, err := q.ExecContext(ctx, `INSERT INTO review_nonworker_front_pulls VALUES(?,?,?)`, project, pull, indexed); err != nil {
		return false, err
	}
	if indexed {
		for _, m := range members {
			if m.source != subagentSource {
				if err := m.install(ctx, q, project); err != nil {
					return false, err
				}
			}
		}
	}
	return true, nil
}

func checkCurrentNonworkerFront(ctx context.Context, conn *sql.Conn, version int) error {
	if version == 0 {
		return nil
	}
	for _, definition := range CurrentNonworkerFrontSchemaSQL() {
		parts := strings.Fields(definition)
		var retained string
		err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type=? AND name=?`, strings.ToLower(parts[1]), parts[2]).Scan(&retained)
		if errors.Is(err, sql.ErrNoRows) || err == nil && retained != strings.TrimSuffix(definition, ";") {
			return historyInconsistent()
		}
		if err != nil {
			return err
		}
	}
	return ValidateCurrentNonworkerFront(ctx, conn)
}

// ValidateCurrentNonworkerFront compares selected rows with the authoritative
// current membership. Missing enrollment is supported legacy state; an
// enrolled pull must have an exact derived row for every nonworker member.
func ValidateCurrentNonworkerFront(ctx context.Context, q HistoryQuery) error {
	for _, query := range []string{
		`SELECT EXISTS(SELECT 1 FROM review_nonworker_run_front f
 LEFT JOIN review_nonworker_front_pulls p ON (p.project_id,p.pull_number)=(f.project_id,f.pull_number)
 LEFT JOIN review_current_runs c ON (c.project_id,c.id)=(f.project_id,f.id)
 WHERE p.indexed IS NOT 1 OR c.pull_number IS NOT f.pull_number
 OR c.start_revision IS NOT f.start_revision OR c.run_order IS NOT f.physical_order
 OR typeof(f.event_seconds)<>'integer')`,
		`SELECT EXISTS(SELECT 1 FROM review_nonworker_front_pulls p
 CROSS JOIN review_current_runs c ON (c.project_id,c.pull_number)=(p.project_id,p.pull_number)
 CROSS JOIN review_run_memberships m ON (m.project_id,m.id,m.start_revision)=(c.project_id,c.id,c.start_revision)
 CROSS JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision)=(m.project_id,m.id,m.version_revision)
 LEFT JOIN review_nonworker_run_front f ON (f.project_id,f.id)=(c.project_id,c.id)
 WHERE p.indexed=1 AND ((v.source<>'worker-subagent' AND f.id IS NULL) OR (v.source='worker-subagent' AND f.id IS NOT NULL)))`,
	} {
		var inconsistent bool
		if err := q.QueryRowContext(ctx, query).Scan(&inconsistent); err != nil {
			return err
		}
		if inconsistent {
			return historyInconsistent()
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT v.started_at,v.finished_at,f.event_known,f.event_seconds,f.event_nanos
 FROM review_nonworker_run_front f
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
		if known != k || seconds != s || nanos != n || !known && (started != "" || finished != "") {
			return historyInconsistent()
		}
	}
	return rows.Err()
}
