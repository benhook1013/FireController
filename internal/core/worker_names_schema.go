package core

import (
	"context"
	"database/sql"
	"errors"
)

const workersV6Columns = `(project_id TEXT NOT NULL REFERENCES projects(id),id TEXT NOT NULL,name TEXT NOT NULL,PRIMARY KEY(project_id,id))`

// SQLite quotes the destination table name after an ALTER TABLE RENAME.
// Use the same spelling when creating a new database.
const workersV6Table = `CREATE TABLE "workers"` + workersV6Columns
const workersV6NameIndex = `CREATE INDEX workers_project_name ON workers(project_id,name)`

// WorkerSchemaV6SQL supplies the canonical physical definitions to backup
// inspection. Active-name uniqueness uses the worker retirement domain.
func WorkerSchemaV6SQL() []string {
	return []string{workersV6Table, workersV6NameIndex}
}

type workerSchemaReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ValidateWorkerSchemaV6 keeps startup and backup inspection on the same
// physical contract. Only the primary key may impose an unconditional unique
// index; the name index must not block reuse after a worker retires.
func ValidateWorkerSchemaV6(ctx context.Context, q workerSchemaReader) error {
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='workers'
			AND length(CAST(sql AS BLOB))<=16384 AND sql=?)
		AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name='workers_project_name'
			AND tbl_name='workers' AND length(CAST(sql AS BLOB))<=16384 AND sql=?)
		AND NOT EXISTS(SELECT 1 FROM pragma_index_list('workers') WHERE "unique"=1 AND origin<>'pk')`,
		workersV6Table, workersV6NameIndex).Scan(&valid)
	if err != nil {
		return storageError(err)
	}
	if !valid {
		return Fail("schema_invalid", "The worker schema layout is invalid.", 500)
	}
	return ValidateActiveWorkerNames(ctx, q)
}

// ValidateActiveWorkerNames checks the retained data independently of its
// versioned DDL, including before an older backup is opened by the v6 migration.
func ValidateActiveWorkerNames(ctx context.Context, q workerSchemaReader) error {
	var hasRetirements bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='worker_retirements')`).Scan(&hasRetirements); err != nil {
		return storageError(err)
	}
	query := `SELECT EXISTS(SELECT 1 FROM workers w`
	if hasRetirements {
		query += ` WHERE NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)`
	}
	query += ` GROUP BY w.project_id,w.name HAVING count(*)>1)`
	var duplicate bool
	if err := q.QueryRowContext(ctx, query).Scan(&duplicate); err != nil {
		return storageError(err)
	}
	if duplicate {
		return Fail("schema_invalid", "Active worker names are not unique within a project.", 500)
	}
	return nil
}

func migrateWorkerNames(ctx context.Context, conn *sql.Conn) error {
	for _, statement := range []string{
		"CREATE TABLE workers_v6" + workersV6Columns,
		"INSERT INTO workers_v6(project_id,id,name) SELECT project_id,id,name FROM workers",
		"DROP TABLE workers",
		// Existing triggers may refer to the original workers name, which
		// temporarily does not exist between DROP and RENAME.
		"PRAGMA legacy_alter_table=ON",
		"ALTER TABLE workers_v6 RENAME TO workers",
		"PRAGMA legacy_alter_table=OFF",
		workersV6NameIndex,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return storageError(err)
		}
	}
	var table, parent string
	var rowID sql.NullInt64
	var keyID int
	err := conn.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&table, &rowID, &parent, &keyID)
	if err == nil {
		return Fail("schema_invalid", "Worker name migration would leave an invalid retained reference. (table="+workerMigrationTableClass(table)+", parent="+workerMigrationTableClass(parent)+")", 500)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return storageError(err)
	}
	return nil
}

// The foreign-key check can report unexpected schema names from a retained
// database. Only disclose bounded, canonical table classes, never arbitrary
// identifiers, row locations, or data from the failing relationship.
func workerMigrationTableClass(name string) string {
	switch name {
	case "projects", "workers", "credentials", "grants", "connector_credentials",
		"worker_retirements", "events", "receipts",
		"jobs", "job_history", "job_checkpoints", "job_updates", "job_checklists", "job_checklist_history",
		"worker_primary_jobs", "worker_primary_job_history", "worker_pause_state", "worker_pause_history",
		"notes", "note_revisions", "inbox_conversations", "inbox_messages", "inbox_recipient_state":
		return name
	default:
		return "unknown"
	}
}
