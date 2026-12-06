// Package projectmap implements project-scoped editorial maps and independent job references.
package projectmap

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

const mapEntriesVersionOneDDL = `CREATE TABLE project_map_entries (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('workstream','return_point')),
 title TEXT NOT NULL,
 state TEXT NOT NULL,
 archived INTEGER NOT NULL CHECK(archived IN (0,1)),
 revision INTEGER NOT NULL CHECK(revision>=1),
 state_json TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 );`
const mapImportItemsVersionTwoDDL = `CREATE TABLE project_map_import_items (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=1),
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision)
 );`

const editorialLegacyIndexDDL = `CREATE INDEX project_map_entries_editorial_order ON project_map_entries(project_id,archived,COALESCE(json_extract(state_json,'$.position'),0),id);`
const editorialIndexDDL = `CREATE INDEX project_map_entries_editorial_order ON project_map_entries(project_id,archived,` + editorialPositionSQL + `,id);`

func mapEntriesSectionDDL() string {
	return strings.Replace(mapEntriesVersionOneDDL, "CHECK(kind IN ('workstream','return_point'))", "CHECK(kind IN ('workstream','return_point','section'))", 1)
}

// ImportApprovalRevisionIndexSchemaSQL is the optional derived v9 index.
// Backup validates this exact definition when present on a retained database.
func ImportApprovalRevisionIndexSchemaSQL() string {
	return importApprovalRevisionIndexDDL
}

const importApprovalEntryRevisionIndexDDL = `CREATE INDEX project_map_approval_entry_revision ON project_map_import_approval_history(project_id,source_key,item_key,entry_revision,source_revision)`

// ImportApprovalEntryRevisionIndexSchemaSQL is the derived v9 lookup for the
// first approval of an exact captured entry revision. Read-only inspection of
// authenticated older v9 backups may see it absent; startup installs it.
func ImportApprovalEntryRevisionIndexSchemaSQL() string {
	return importApprovalEntryRevisionIndexDDL
}

const importLatestApprovalSourceRevisionIndexDDL = `CREATE INDEX project_map_latest_approval_source_revision ON project_map_import_approvals(project_id,source_key,source_revision)`

// ImportLatestApprovalSourceRevisionIndexSchemaSQL is the derived v9
// lookup that makes a surviving latest approval independent head evidence.
func ImportLatestApprovalSourceRevisionIndexSchemaSQL() string {
	return importLatestApprovalSourceRevisionIndexDDL
}

func ensureImportApprovalIndexes(ctx context.Context, c *sql.Conn) error {
	for _, table := range []struct{ name, ddl string }{
		{"project_map_import_approval_history", ImportApprovalHistorySchemaSQL()},
		{"project_map_import_approvals", ImportApprovalSchemaSQL()},
	} {
		ok, err := mapSchemaDefinitionMatches(ctx, c, table.name, "table", table.ddl)
		if err != nil {
			return core.NormalizeStorageError(err)
		}
		if !ok {
			return core.Fail("schema_invalid", "A project-map approval table is incompatible.", 500)
		}
	}
	for _, index := range []struct{ name, ddl string }{
		{"project_map_approval_source_revision", importApprovalRevisionIndexDDL},
		{"project_map_approval_entry_revision", importApprovalEntryRevisionIndexDDL},
		{"project_map_latest_approval_source_revision", importLatestApprovalSourceRevisionIndexDDL},
	} {
		if _, err := c.ExecContext(ctx, strings.Replace(index.ddl, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS ", 1)); err != nil {
			return core.NormalizeStorageError(err)
		}
		ok, err := mapSchemaDefinitionMatches(ctx, c, index.name, "index", index.ddl)
		if err != nil {
			return core.NormalizeStorageError(err)
		}
		if !ok {
			return core.Fail("schema_invalid", "A project-map approval index is incompatible.", 500)
		}
	}
	return nil
}

// EnsureSchema runs during exclusive startup, after jobs.EnsureSchema.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	migrations := [][]string{{
		mapEntriesVersionOneDDL,
		`CREATE INDEX project_map_entries_order ON project_map_entries(project_id,archived,id);`,
		`CREATE INDEX project_map_entries_kind_order ON project_map_entries(project_id,archived,kind,id);`,
		`CREATE TABLE project_map_entry_history (
 project_id TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,entry_id,revision),
 FOREIGN KEY(project_id,entry_id) REFERENCES project_map_entries(project_id,id) ON DELETE CASCADE
 );`,
		`CREATE TABLE job_workstreams (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 workstream_id TEXT,
 workstream_title TEXT NOT NULL,
 PRIMARY KEY(project_id,job_id),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,workstream_id) REFERENCES project_map_entries(project_id,id)
 );`,
		`CREATE TABLE job_workstream_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 workstream_id TEXT,
 workstream_title TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 job_revision INTEGER NOT NULL CHECK(job_revision>=1),
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,job_id,revision),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,workstream_id) REFERENCES project_map_entries(project_id,id)
 );`,
	}, {
		`CREATE TABLE project_map_import_sources (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 record_json TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 );
 CREATE TABLE project_map_import_history (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 record_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key,revision),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE
 );`,
		mapImportItemsVersionTwoDDL,
	}}
	migrations = append(migrations, sectionMigration(migrations[0]))
	migrations = append(migrations, []string{ImportIdentitySchemaSQL()}, []string{ImportApprovalSchemaSQL()}, []string{ImportMembershipSchemaSQL()}, []string{ImportApprovalHistorySchemaSQL()}, []string{"DROP INDEX IF EXISTS project_map_entries_editorial_order", editorialIndexDDL}, []string{ImportSourceProofSchemaSQL()}, []string{ImportFirstCaptureSchemaSQL()})
	var predecessor int
	return store.EnsureSchemaWithCompatibility(ctx, "project_map", migrations, func(ctx context.Context, c *sql.Conn, version int) error {
		predecessor = version
		// v8 installed this index, and v9 does not rebuild it. Prove its
		// retained layout before applying any further DDL or version stamp.
		if version >= 7 {
			if err := requireSectionTable(ctx, c); err != nil {
				return err
			}
		}
		if version >= 8 {
			if err := requireCurrentEditorialIndex(ctx, c); err != nil {
				return err
			}
		}
		if version >= 9 {
			ok, err := mapSchemaDefinitionMatches(ctx, c, "project_map_import_source_proofs", "table", ImportSourceProofSchemaSQL())
			if err != nil {
				return core.NormalizeStorageError(err)
			}
			if !ok {
				return core.Fail("schema_invalid", "The required project-map import proof table is missing or incompatible.", 500)
			}
			// The derived indexes may be absent from authenticated older
			// v9 backups. Startup never rewrites approval/receipt bytes.
			if version >= 10 {
				if err := requireImportFirstCaptureTable(ctx, c); err != nil {
					return err
				}
			}
			return ensureImportApprovalIndexes(ctx, c)
		}
		return nil
	}, func(ctx context.Context, c *sql.Conn) error {
		if err := requireSectionTable(ctx, c); err != nil {
			return err
		}
		if err := requireCurrentEditorialIndex(ctx, c); err != nil {
			return err
		}
		if err := ensureImportApprovalIndexes(ctx, c); err != nil {
			return err
		}
		if predecessor < 5 {
			if err := backfillImportIndexes(ctx, c, predecessor >= 4); err != nil {
				return err
			}
		}
		var seedApprovals *sql.Conn
		if predecessor < 7 {
			seedApprovals = c
		}
		var seedProofs *sql.Conn
		if predecessor < 9 {
			seedProofs = c
		}
		return validateImportInventory(ctx, c, seedApprovals, predecessor < 6, seedProofs, c)
	})
}

type mapSchemaReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func mapSchemaDefinitionMatches(ctx context.Context, q mapSchemaReader, name, kind, expected string) (bool, error) {
	var ddl sql.NullString
	table := "project_map_entries"
	if kind == "index" && (name == "project_map_approval_source_revision" || name == "project_map_approval_entry_revision") {
		table = "project_map_import_approval_history"
	}
	if kind == "index" && name == "project_map_latest_approval_source_revision" {
		table = "project_map_import_approvals"
	}
	if kind == "table" {
		table = name
	}
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
		FROM sqlite_schema WHERE name=? AND type=? AND tbl_name=?`, name, kind, table).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return ddl.Valid && SchemaDefinitionsMatch(ddl.String, expected), nil
}

// SchemaDefinitionsMatch is the Project Map startup and backup rule for
// definitions that allow equivalent SQLite ASCII whitespace formatting.
func SchemaDefinitionsMatch(stored, expected string) bool {
	return normalizeMapSchemaSQL(stored) == normalizeMapSchemaSQL(expected)
}

// Collapse SQLite's ASCII whitespace outside quoted tokens only. Unicode
// whitespace can be part of an unquoted token; quote contents are literal.
func normalizeMapSchemaSQL(sql string) string {
	const whitespace = " \t\n\r\f"
	sql = strings.Trim(sql, whitespace)
	sql = strings.TrimSuffix(sql, ";")
	var out strings.Builder
	var closeQuote byte
	space := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if closeQuote != 0 {
			out.WriteByte(c)
			if c == closeQuote {
				closeQuote = 0
			}
			continue
		}
		if strings.IndexByte(whitespace, c) >= 0 {
			space = out.Len() != 0
			continue
		}
		if space {
			out.WriteByte(' ')
			space = false
		}
		switch c {
		case '\'', '"', 96:
			closeQuote = c
		case '[':
			closeQuote = ']'
		}
		out.WriteByte(c)
	}
	return out.String()
}

func requireSectionTable(ctx context.Context, q mapSchemaReader) error {
	ok, err := mapSchemaDefinitionMatches(ctx, q, "project_map_entries", "table", mapEntriesSectionDDL())
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if !ok {
		return core.Fail("schema_invalid", "The required project-map section table is missing or incompatible.", 500)
	}
	return nil
}

func requireCurrentEditorialIndex(ctx context.Context, q mapSchemaReader) error {
	ok, err := mapSchemaDefinitionMatches(ctx, q, "project_map_entries_editorial_order", "index", editorialIndexDDL)
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if !ok {
		return core.Fail("schema_invalid", "The required project-map editorial index is missing or incompatible.", 500)
	}
	return nil
}

// SQLite cannot widen a CHECK in place. Keep every dependent row in private
// temporary tables before dropping the FK children, then rebuild with FKs on.
// EnsureSchema executes this entire group under one exclusive transaction.
func sectionMigration(versionOne []string) []string {
	tables := []struct{ name, columns string }{
		{"project_map_entries", "project_id,id,kind,title,state,archived,revision,state_json"},
		{"project_map_entry_history", "project_id,entry_id,revision,actor_id,state_json,created_at"},
		{"job_workstreams", "project_id,job_id,revision,workstream_id,workstream_title"},
		{"job_workstream_history", "project_id,job_id,revision,workstream_id,workstream_title,actor_id,job_revision,created_at"},
		{"project_map_import_items", "project_id,source_key,item_key,entry_id,entry_revision,source_revision"},
	}
	statements := make([]string, 0, 32)
	for _, table := range tables {
		statements = append(statements, "CREATE TEMP TABLE section_copy_"+table.name+" AS SELECT "+table.columns+" FROM "+table.name)
	}
	for _, table := range []string{"project_map_import_items", "job_workstream_history", "job_workstreams", "project_map_entry_history", "project_map_entries"} {
		statements = append(statements, "DROP TABLE "+table)
	}
	for _, statement := range versionOne {
		if statement == mapEntriesVersionOneDDL {
			statement = mapEntriesSectionDDL()
		}
		statements = append(statements, statement)
	}
	statements = append(statements, mapImportItemsVersionTwoDDL)
	for _, table := range tables {
		statements = append(statements, "INSERT INTO "+table.name+"("+table.columns+") SELECT "+table.columns+" FROM section_copy_"+table.name, "DROP TABLE section_copy_"+table.name)
	}
	// The final v8 index is built once, after all intermediate migrations.
	return statements
}
