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

func rememberImportFirstCapture(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, project, source string, m ImportMapping) error {
	// Only a verified chronological migration or the owning apply
	// transaction can install a witness. Recaptures never replace it.
	_, err := q.ExecContext(ctx, `INSERT INTO project_map_import_first_captures(project_id,source_key,item_key,entry_revision,entry_id,source_revision)
 VALUES(?,?,?,?,?,?) ON CONFLICT(project_id,source_key,item_key,entry_revision) DO NOTHING`,
		project, source, m.SourceKey, m.EntryRevision, m.EntryID, m.SourceRevision)
	return err
}

func readImportFirstCapture(ctx context.Context, q importIdentityReader, project, source string, m ImportMapping) (ImportMapping, error) {
	first := m
	var entry sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(entry_id AS BLOB))<=128 THEN entry_id END,source_revision
 FROM project_map_import_first_captures WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=?`,
		project, source, m.SourceKey, m.EntryRevision).Scan(&entry, &first.SourceRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ImportMapping{}, unavailable()
	}
	if err != nil {
		return ImportMapping{}, err
	}
	if !entry.Valid || entry.String != m.EntryID || first.SourceRevision < 2 || first.SourceRevision > m.SourceRevision {
		return ImportMapping{}, unavailable()
	}
	first.EntryID = entry.String
	return first, nil
}
