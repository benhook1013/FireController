package projectmap

import (
	"context"
	"database/sql"
	"errors"

	"github.com/benhook1013/FireController/internal/core"
)

// ImportFirstCaptureSchemaSQL defines the independent v10 lookup for the true
// first capture of each edited entry revision. The live planner proves that
// row against both the approval index and the canonical source record.
func ImportFirstCaptureSchemaSQL() string {
	return `CREATE TABLE project_map_import_first_captures (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=2),
 entry_id TEXT NOT NULL,
 source_revision INTEGER NOT NULL CHECK(source_revision>=2),
 PRIMARY KEY(project_id,source_key,item_key,entry_revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision)
 )`
}

const importFirstCaptureSourceRevisionIndexDDL = `CREATE INDEX project_map_first_capture_source_revision ON project_map_import_first_captures(project_id,source_key,source_revision)`

// ImportFirstCaptureSourceRevisionIndexSchemaSQL is the derived v10 lookup
// for source revision evidence independent of the earlier approval catalogs.
func ImportFirstCaptureSourceRevisionIndexSchemaSQL() string {
	return importFirstCaptureSourceRevisionIndexDDL
}

func requireImportFirstCaptureTable(ctx context.Context, q mapSchemaReader) error {
	ok, err := mapSchemaDefinitionMatches(ctx, q, "project_map_import_first_captures", "table", ImportFirstCaptureSchemaSQL())
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if !ok {
		return core.Fail("schema_invalid", "The required project-map first-capture table is missing or incompatible.", 500)
	}
	return nil
}

func insertImportFirstCapture(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, project, source string, m ImportMapping) error {
	// Only the first verified capture creates this independent witness.
	// A prior row at this key is inconsistent, not a replay receipt.
	result, err := q.ExecContext(ctx, `INSERT INTO project_map_import_first_captures(project_id,source_key,item_key,entry_revision,entry_id,source_revision)
 VALUES(?,?,?,?,?,?) ON CONFLICT(project_id,source_key,item_key,entry_revision) DO NOTHING`,
		project, source, m.SourceKey, m.EntryRevision, m.EntryID, m.SourceRevision)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return unavailable()
	}
	return nil
}

func readImportFirstCapture(ctx context.Context, q importIdentityReader, project, source string, m ImportMapping) (ImportMapping, error) {
	first := m
	var entry sql.NullString
	var sourceRev sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(entry_id)='text' AND octet_length(entry_id)<=128 THEN entry_id END,`+importSourceRevisionProjection+`
 FROM project_map_import_first_captures WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=?`,
		project, source, m.SourceKey, m.EntryRevision).Scan(&entry, &sourceRev)
	if errors.Is(err, sql.ErrNoRows) {
		return ImportMapping{}, unavailable()
	}
	if err != nil {
		return ImportMapping{}, err
	}
	if !entry.Valid || entry.String != m.EntryID || !sourceRev.Valid || sourceRev.Int64 < 2 || sourceRev.Int64 > m.SourceRevision {
		return ImportMapping{}, unavailable()
	}
	first.EntryID, first.SourceRevision = entry.String, sourceRev.Int64
	return first, nil
}

const importInitialCaptureSourceRevisionIndexDDL = `CREATE INDEX project_map_initial_capture_source_revision
 ON project_map_import_initial_captures(project_id,source_key,source_revision)`

func ImportInitialCaptureSourceRevisionIndexSchemaSQL() string {
	return importInitialCaptureSourceRevisionIndexDDL
}

// ImportInitialCaptureSchemaSQL is the independent v11 creation witness.
// Keep the v10 edited-revision table and its authenticated layout unchanged.
func ImportInitialCaptureSchemaSQL() string {
	return `CREATE TABLE project_map_import_initial_captures (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision=1),
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision)
 )`
}

func requireImportInitialCaptureTable(ctx context.Context, q mapSchemaReader) error {
	ok, err := mapSchemaDefinitionMatches(ctx, q, "project_map_import_initial_captures", "table", ImportInitialCaptureSchemaSQL())
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if !ok {
		return core.Fail("schema_invalid", "The required project-map initial-capture table is missing or incompatible.", 500)
	}
	return nil
}

func insertImportInitialCapture(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, project, source string, m ImportMapping) error {
	result, err := q.ExecContext(ctx, `INSERT INTO project_map_import_initial_captures(project_id,source_key,item_key,entry_id,entry_revision,source_revision)
 VALUES(?,?,?,?,?,?) ON CONFLICT(project_id,source_key,item_key) DO NOTHING`,
		project, source, m.SourceKey, m.EntryID, m.EntryRevision, m.SourceRevision)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return unavailable()
	}
	return nil
}

func readImportInitialCapture(ctx context.Context, q importIdentityReader, project, source, item string) (ImportMapping, bool, error) {
	m := ImportMapping{SourceKey: item}
	var entry sql.NullString
	var entryRev, sourceRev sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(entry_id)='text' AND octet_length(entry_id)<=128 THEN entry_id END,`+importApprovalRevisionsProjection+`
 FROM project_map_import_initial_captures WHERE project_id=? AND source_key=? AND item_key=?`,
		project, source, item).Scan(&entry, &entryRev, &sourceRev)
	if errors.Is(err, sql.ErrNoRows) {
		return ImportMapping{}, false, nil
	}
	if err != nil {
		return ImportMapping{}, false, err
	}
	if !entry.Valid || entry.String == "" || !entryRev.Valid || entryRev.Int64 != 1 || !sourceRev.Valid || sourceRev.Int64 < 1 {
		return ImportMapping{}, false, unavailable()
	}
	m.EntryID, m.EntryRevision, m.SourceRevision = entry.String, entryRev.Int64, sourceRev.Int64
	return m, true, nil
}
