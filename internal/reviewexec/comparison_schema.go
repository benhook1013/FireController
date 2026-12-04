package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

// ComparisonSchemaSQL owns the native-only derived proof ledger. Invalidation
// never grants credit: supported mutations revalidate their source before commit.
func ComparisonSchemaSQL() []string {
	statements := []string{
		`CREATE TABLE review_comparison_proofs (
 operation_id TEXT NOT NULL PRIMARY KEY REFERENCES review_operations(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 pull_number INTEGER NOT NULL CHECK(pull_number>0),
 channel TEXT NOT NULL CHECK(channel IN ('cli','hosted')),
 state TEXT NOT NULL CHECK(state IN ('dirty','pending','ready')),
 repository_id INTEGER NOT NULL DEFAULT 0 CHECK(repository_id>=0),
 candidate_sha TEXT NOT NULL DEFAULT '',
 base_sha TEXT NOT NULL DEFAULT '',
 parent_sha TEXT NOT NULL DEFAULT '',
 parent_pull_number INTEGER NOT NULL DEFAULT 0 CHECK(parent_pull_number>=0),
 base_ref TEXT NOT NULL DEFAULT '',
 evidence_id TEXT NOT NULL DEFAULT ''
);`,
		`CREATE INDEX review_comparison_proofs_state ON review_comparison_proofs(project_id,pull_number,channel,state,operation_id);`,
		`CREATE INDEX review_comparison_proofs_anchor ON review_comparison_proofs(project_id,pull_number,channel,state,repository_id,candidate_sha,base_sha,parent_sha,parent_pull_number,base_ref,operation_id);`,
		`CREATE TRIGGER review_comparison_proofs_retain BEFORE DELETE ON review_comparison_proofs BEGIN SELECT RAISE(ABORT,'retain native comparison proof'); END;`,
	}
	// Both old and new relationships matter when inconsistent authority is
	// retagged directly. Queries start from completed native operations, including
	// completed operations that still have no capture. Imported rows cannot seed it.
	dependencies := []struct{ table, selectIDs string }{
		{"review_operations", `SELECT %s.id`},
		{"review_execution_attempts", `SELECT %s.operation_id`},
		{"review_execution_evidence", `SELECT %s.operation_id`},
		{"review_adjudication_state", `SELECT operation_id FROM review_execution_evidence WHERE id=%s.evidence_id`},
		{"review_finding_routes", `SELECT operation_id FROM review_execution_evidence WHERE id=%s.source_evidence_id`},
		{"review_finding_route_revisions", `SELECT e.operation_id FROM review_finding_routes r JOIN review_execution_evidence e ON e.id=r.source_evidence_id WHERE r.id=%s.route_id`},
	}
	for _, dependency := range dependencies {
		for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
			var ids []string
			if event != "INSERT" {
				ids = append(ids, strings.ReplaceAll(dependency.selectIDs, "%s", "OLD"))
			}
			if event != "DELETE" {
				ids = append(ids, strings.ReplaceAll(dependency.selectIDs, "%s", "NEW"))
			}
			query := strings.Join(ids, " UNION ")
			statements = append(statements, `CREATE TRIGGER review_comparison_dirty_`+dependency.table+`_`+strings.ToLower(event)+` AFTER `+event+` ON `+dependency.table+` BEGIN
 INSERT INTO review_comparison_proofs(operation_id,project_id,pull_number,channel,state)
 SELECT o.id,o.project_id,o.pull_number,o.channel,'dirty' FROM review_operations o
 WHERE o.id IN (`+query+`) AND (o.state='completed' OR EXISTS(SELECT 1 FROM review_comparison_proofs p WHERE p.operation_id=o.id))
 ON CONFLICT(operation_id) DO UPDATE SET project_id=excluded.project_id,pull_number=excluded.pull_number,channel=excluded.channel,state='dirty'; END;`)
		}
	}
	statements = append(statements, `CREATE TRIGGER review_comparison_repository_changed AFTER UPDATE OF github_repository_id ON projects WHEN OLD.github_repository_id IS NOT NEW.github_repository_id BEGIN UPDATE review_comparison_proofs SET state='dirty' WHERE project_id=OLD.id OR project_id=NEW.id; END;`)
	return statements
}

// Rebuilding the attempts table in execution migration nine drops its three
// dirty-proof triggers. A versioned repair also covers already-upgraded stores;
// the migration backfill re-derives proofs that may have missed invalidation.
func comparisonAttemptTriggerRepairSQL() []string {
	var statements []string
	const prefix = "CREATE TRIGGER review_comparison_dirty_review_execution_attempts_"
	for _, statement := range ComparisonSchemaSQL() {
		if strings.HasPrefix(statement, prefix) {
			name := strings.Fields(statement)[2]
			statements = append(statements, "DROP TRIGGER IF EXISTS "+name, statement)
		}
	}
	return statements
}

func comparisonSchemaMigrations() [][]string {
	return [][]string{ComparisonSchemaSQL(), comparisonAttemptTriggerRepairSQL()}
}

// Execution migrations can rebuild a table owned by comparison triggers. Refuse
// unknown or damaged comparison authority before touching that shared schema.
func retainedComparisonSchema(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	// One statement gives both schema facts the same SQLite read snapshot,
	// including when another startup commits the domain concurrently.
	var marker sql.NullString
	var installed bool
	err := q.QueryRowContext(ctx, `SELECT (SELECT value FROM metadata WHERE key='schema:review_comparison'), EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_comparison_proofs')`).Scan(&marker, &installed)
	if err != nil {
		return false, core.NormalizeStorageError(err)
	}
	if !marker.Valid {
		if installed {
			return false, core.Fail("schema_invalid", "Retained comparison proof table is missing schema metadata.", 500)
		}
		return false, nil
	}
	raw := marker.String
	version, err := strconv.Atoi(raw)
	if err != nil || version < 1 || strconv.Itoa(version) != raw {
		return false, core.Fail("schema_invalid", "Domain schema version metadata is invalid.", 500)
	}
	if version > len(comparisonSchemaMigrations()) {
		return false, core.Fail("schema_unsupported", "A domain schema is newer than this service; use a compatible binary.", 500)
	}
	if !installed {
		return false, core.Fail("schema_invalid", "Retained comparison schema is missing its proof table.", 500)
	}
	return true, nil
}

func ensureComparisonSchema(ctx context.Context, store *core.Store) error {
	if err := store.EnsureSchemaWithBackfill(ctx, "review_comparison", comparisonSchemaMigrations(), backfillComparisonProofs); err != nil {
		return err
	}
	if err := ensureComparisonAttemptTriggers(ctx, store); err != nil {
		return err
	}
	return store.EnsureSchema(ctx, "review_applicability", ApplicabilitySchemaSQL())
}

// Rebuilding the attempts parent removes its attached SQLite triggers. Restore
// only these canonical invalidators after the table exists, including startup
// after a previously committed rebuild. Existing differing definitions fail.
func ensureComparisonAttemptTriggers(ctx context.Context, store *core.Store) error {
	return store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return ensureComparisonAttemptTriggersTx(ctx, tx)
	})
}

// Share canonical definition checks with the exclusive execution migration.
// Existing differing definitions remain errors; only absent triggers are added.
func ensureComparisonAttemptTriggersTx(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) error {
	for _, statement := range ComparisonSchemaSQL() {
		if !strings.HasPrefix(statement, "CREATE TRIGGER review_comparison_dirty_review_execution_attempts_") {
			continue
		}
		name := strings.Fields(statement)[2]
		var kind, table, definition string
		err := db.QueryRowContext(ctx, `SELECT type,tbl_name,sql FROM sqlite_schema WHERE name=?`, name).Scan(&kind, &table, &definition)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if kind != "trigger" || table != "review_execution_attempts" || strings.TrimSuffix(strings.TrimSpace(definition), ";") != strings.TrimSuffix(strings.TrimSpace(statement), ";") {
			return core.Fail("schema_invalid", "Native comparison attempt invalidation is inconsistent.", 500)
		}
	}
	return nil
}

func backfillComparisonProofs(ctx context.Context, conn *sql.Conn) error {
	last := ""
	for {
		rows, err := conn.QueryContext(ctx, `SELECT id,project_id FROM review_operations WHERE state='completed' AND id>? ORDER BY id LIMIT 128`, last)
		if err != nil {
			return err
		}
		type selected struct{ id, project string }
		var page []selected
		for rows.Next() {
			var row selected
			if err = rows.Scan(&row.id, &row.project); err != nil {
				break
			}
			page = append(page, row)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, row := range page {
			if err := refreshComparisonProof(ctx, conn, row.project, row.id); err != nil {
				return err
			}
			last = row.id
		}
		if len(page) < 128 {
			break
		}
	}
	// Each inserted proof was already derived from retained authority above.
	// Under the exclusive migration transaction, only the set check remains;
	// backup validation still independently re-derives every retained proof.
	return validateComparisonProofSet(ctx, conn)
}
