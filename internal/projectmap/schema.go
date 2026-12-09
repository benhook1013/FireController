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

// ImportItemTableSchemaSQL is the canonical import-item definition since v2.
// The v3 rebuild reuses it, and backup inspection validates retained tables.
func ImportItemTableSchemaSQL() string { return mapImportItemsVersionTwoDDL }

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

const importItemSourceRevisionIndexDDL = `CREATE INDEX project_map_import_item_source_revision ON project_map_import_items(project_id,source_key,source_revision)`

// ImportItemSourceRevisionIndexSchemaSQL is the derived v11 lookup for surviving live mappings.
func ImportItemSourceRevisionIndexSchemaSQL() string {
	return importItemSourceRevisionIndexDDL
}

func ensureImportItemSourceRevisionIndex(ctx context.Context, c *sql.Conn) error {
	const name = "project_map_import_item_source_revision"
	if _, err := c.ExecContext(ctx, strings.Replace(importItemSourceRevisionIndexDDL, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS ", 1)); err != nil {
		return core.NormalizeStorageError(err)
	}
	ok, err := mapSchemaDefinitionMatches(ctx, c, name, "index", importItemSourceRevisionIndexDDL)
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if !ok {
		return core.Fail("schema_invalid", "The project-map import item source revision index is incompatible.", 500)
	}
	return nil
}

const importMembershipSourceRevisionIndexDDL = `CREATE INDEX project_map_import_membership_source_revision ON project_map_import_membership(project_id,source_key,source_revision)`

// ImportMembershipSourceRevisionIndexSchemaSQL is the derived v11 retained membership lookup.
func ImportMembershipSourceRevisionIndexSchemaSQL() string {
	return importMembershipSourceRevisionIndexDDL
}

// Existing v11 backups can omit this derived index. A reserved name on an old
// marker or a different schema object is not evidence of a supported install.
func ensureImportMembershipSourceRevisionIndex(ctx context.Context, c *sql.Conn, version int) error {
	var name, kind, owner string
	var count int64
	var ddl sql.NullString
	err := c.QueryRowContext(ctx, `SELECT name,type,tbl_name,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END,COUNT(*) OVER ()
		FROM sqlite_schema WHERE name='project_map_import_membership_source_revision' COLLATE NOCASE`).Scan(&name, &kind, &owner, &ddl, &count)
	if errors.Is(err, sql.ErrNoRows) {
		if version < 11 {
			return nil
		}
		_, err = c.ExecContext(ctx, importMembershipSourceRevisionIndexDDL)
		return core.NormalizeStorageError(err)
	}
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if version < 11 || count != 1 || name != "project_map_import_membership_source_revision" || kind != "index" || owner != "project_map_import_membership" || !ddl.Valid ||
		!SchemaDefinitionsMatch(ddl.String, importMembershipSourceRevisionIndexDDL) {
		return core.Fail("schema_invalid", "The project-map import membership source revision index is incompatible.", 500)
	}
	return nil
}

func ensureImportInitialCaptureIndex(ctx context.Context, c *sql.Conn) error {
	const name = "project_map_initial_capture_source_revision"
	if _, err := c.ExecContext(ctx, strings.Replace(importInitialCaptureSourceRevisionIndexDDL, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS ", 1)); err != nil {
		return core.NormalizeStorageError(err)
	}
	ok, err := mapSchemaDefinitionMatches(ctx, c, name, "index", importInitialCaptureSourceRevisionIndexDDL)
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if !ok {
		return core.Fail("schema_invalid", "The project-map initial-capture source revision index is incompatible.", 500)
	}
	return nil
}

func ensureImportFirstCaptureIndex(ctx context.Context, c *sql.Conn) error {
	const name = "project_map_first_capture_source_revision"
	if _, err := c.ExecContext(ctx, strings.Replace(importFirstCaptureSourceRevisionIndexDDL, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS ", 1)); err != nil {
		return core.NormalizeStorageError(err)
	}
	ok, err := mapSchemaDefinitionMatches(ctx, c, name, "index", importFirstCaptureSourceRevisionIndexDDL)
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if !ok {
		return core.Fail("schema_invalid", "The project-map first-capture source revision index is incompatible.", 500)
	}
	return nil
}

// ValidateImportLatestOccurrenceCatalog checks the exact v12 table and
// revision index. Older versions reserve both names, even for other SQLite
// object kinds or mixed-case spellings.
func ValidateImportLatestOccurrenceCatalog(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, version int) error {
	const table = "project_map_import_latest_occurrences"
	for _, expected := range []struct{ name, kind, ddl string }{
		{table, "table", ImportLatestOccurrenceSchemaSQL()},
		{"project_map_import_latest_occurrence_source_revision", "index", ImportLatestOccurrenceSourceRevisionIndexSchemaSQL()},
	} {
		var name, kind, owner string
		var ddl sql.NullString
		var count int
		err := q.QueryRowContext(ctx, `SELECT name,type,tbl_name,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END,COUNT(*) OVER ()
 FROM sqlite_schema WHERE name=? COLLATE NOCASE`, expected.name).Scan(&name, &kind, &owner, &ddl, &count)
		if errors.Is(err, sql.ErrNoRows) && version < 12 {
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return core.NormalizeStorageError(err)
		}
		if err != nil || version < 12 || count != 1 || name != expected.name || kind != expected.kind || owner != table ||
			!ddl.Valid || !SchemaDefinitionsMatch(ddl.String, expected.ddl) {
			return core.Fail("schema_invalid", "The Project Map latest occurrence catalog does not match its retained version.", 500)
		}
	}
	// Besides the table-owned primary key, only the canonical non-unique
	// revision index can participate in latest-occurrence writes.
	if version >= 12 {
		var extraIndex, extraTrigger bool
		err := q.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM pragma_index_list(?) WHERE name NOT IN (?, ?)),
			EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND tbl_name=? COLLATE NOCASE)`,
			table, "sqlite_autoindex_"+table+"_1", "project_map_import_latest_occurrence_source_revision", table).Scan(&extraIndex, &extraTrigger)
		if err != nil {
			return core.NormalizeStorageError(err)
		}
		if extraIndex {
			return core.Fail("schema_invalid", "The Project Map latest occurrence catalog has an unexpected index.", 500)
		}
		if extraTrigger {
			return core.Fail("schema_invalid", "The Project Map latest occurrence catalog has an unexpected trigger.", 500)
		}
	}
	return nil
}

// A later migration replaces the editorial index by name. Before any DDL,
// ensure that name does not belong to a surviving unrelated object.
func validatePreEditorialIndexOwner(ctx context.Context, q mapSchemaReader, version int) error {
	const name = "project_map_entries_editorial_order"
	var kind, owner string
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT type,tbl_name,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
 FROM sqlite_schema WHERE name=? COLLATE NOCASE AND type IN ('table','index','view')`, name).Scan(&kind, &owner, &ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if kind == "index" {
		// v3 drops these v1/v2 tables and their indexes before the
		// replacement runs. Do not require a specific obsolete definition.
		if version > 0 && version < 3 {
			switch owner {
			case "project_map_entries", "project_map_entry_history", "job_workstreams", "job_workstream_history":
				return nil
			case "project_map_import_items":
				if version == 2 {
					return nil
				}
			}
		}
		if version >= 3 && owner == "project_map_entries" && ddl.Valid && SchemaDefinitionsMatch(ddl.String, editorialLegacyIndexDDL) {
			return nil
		}
	}
	return core.Fail("schema_invalid", "The retained Project Map editorial index name is owned by an incompatible object.", 500)
}

// ImportSourceTableSchemaSQL is the retained source pointer shared by startup and backup.
func ImportSourceTableSchemaSQL() string {
	return `CREATE TABLE project_map_import_sources (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 record_json TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 );`
}

// ImportHistoryTableSchemaSQL is the immutable source-revision table shared by startup and backup.
func ImportHistoryTableSchemaSQL() string {
	return `CREATE TABLE project_map_import_history (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 record_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key,revision),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE
 );`
}

const mapEntryHistoryDDL = `CREATE TABLE project_map_entry_history (
 project_id TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,entry_id,revision),
 FOREIGN KEY(project_id,entry_id) REFERENCES project_map_entries(project_id,id) ON DELETE CASCADE
 );`

// EnsureSchema runs during exclusive startup, after jobs.EnsureSchema.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	migrations := [][]string{{
		mapEntriesVersionOneDDL,
		`CREATE INDEX project_map_entries_order ON project_map_entries(project_id,archived,id);`,
		`CREATE INDEX project_map_entries_kind_order ON project_map_entries(project_id,archived,kind,id);`,
		mapEntryHistoryDDL,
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
		ImportSourceTableSchemaSQL(),
		ImportHistoryTableSchemaSQL(),
		mapImportItemsVersionTwoDDL,
	}}
	migrations = append(migrations, sectionMigration(migrations[0]))
	migrations = append(migrations, []string{ImportIdentitySchemaSQL()}, []string{ImportApprovalSchemaSQL()}, []string{ImportMembershipSchemaSQL()}, []string{ImportApprovalHistorySchemaSQL()}, []string{"DROP INDEX IF EXISTS project_map_entries_editorial_order", editorialIndexDDL}, []string{ImportSourceProofSchemaSQL()}, []string{ImportFirstCaptureSchemaSQL()}, []string{ImportInitialCaptureSchemaSQL()}, []string{ImportLatestOccurrenceSchemaSQL(), ImportLatestOccurrenceSourceRevisionIndexSchemaSQL()})
	var predecessor int
	return store.EnsureSchemaWithCompatibility(ctx, "project_map", migrations, func(ctx context.Context, c *sql.Conn, version int) error {
		predecessor = version
		if version < 8 {
			if err := validatePreEditorialIndexOwner(ctx, c, version); err != nil {
				return err
			}
		}
		if err := ValidateImportLatestOccurrenceCatalog(ctx, c, version); err != nil {
			return err
		}
		if version >= 6 {
			ok, err := mapSchemaDefinitionMatches(ctx, c, "project_map_import_membership", "table", ImportMembershipSchemaSQL())
			if err != nil {
				return core.NormalizeStorageError(err)
			}
			if !ok {
				return core.Fail("schema_invalid", "The required project-map import membership table is missing or incompatible.", 500)
			}
		}
		if err := ensureImportMembershipSourceRevisionIndex(ctx, c, version); err != nil {
			return err
		}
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
		if version >= 12 {
			if err := ValidateCurrentImportWriteIndexes(ctx, c); err != nil {
				return err
			}
		}
		if version >= 11 {
			if err := requireImportInitialCaptureTable(ctx, c); err != nil {
				return err
			}
			if err := ensureImportInitialCaptureIndex(ctx, c); err != nil {
				return err
			}
			if err := ensureImportItemSourceRevisionIndex(ctx, c); err != nil {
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
				if err := ensureImportFirstCaptureIndex(ctx, c); err != nil {
					return err
				}
			}
			return ensureImportApprovalIndexes(ctx, c)
		}
		return nil
	}, func(ctx context.Context, c *sql.Conn) error {
		if err := ValidateCurrentImportWriteIndexes(ctx, c); err != nil {
			return err
		}
		if err := requireSectionTable(ctx, c); err != nil {
			return err
		}
		if err := requireCurrentEditorialIndex(ctx, c); err != nil {
			return err
		}
		if err := ensureImportApprovalIndexes(ctx, c); err != nil {
			return err
		}
		if err := ensureImportFirstCaptureIndex(ctx, c); err != nil {
			return err
		}
		if err := ensureImportInitialCaptureIndex(ctx, c); err != nil {
			return err
		}
		if err := ensureImportItemSourceRevisionIndex(ctx, c); err != nil {
			return err
		}
		if predecessor < 5 {
			if err := backfillImportIndexes(ctx, c, predecessor >= 4); err != nil {
				return err
			}
		}

		if err := ensureImportMembershipSourceRevisionIndex(ctx, c, 11); err != nil {
			return err
		}
		var seedApprovals *sql.Conn
		if predecessor < 7 {
			seedApprovals = c
		}
		var seedProofs *sql.Conn
		if predecessor < 9 {
			seedProofs = c
		}
		var seedFirstCaptures *sql.Conn
		if predecessor < 10 {
			seedFirstCaptures = c
		}
		var seedInitialCaptures *sql.Conn
		if predecessor < 11 {
			seedInitialCaptures = c
		}
		return validateImportInventory(ctx, c, seedApprovals, predecessor < 6, seedProofs, seedFirstCaptures, seedInitialCaptures, c)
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
	if kind == "index" && name == "project_map_first_capture_source_revision" {
		table = "project_map_import_first_captures"
	}
	if kind == "index" && name == "project_map_initial_capture_source_revision" {
		table = "project_map_import_initial_captures"
	}
	if kind == "index" && name == "project_map_import_item_source_revision" {
		table = "project_map_import_items"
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

// Tokenize formatting boundaries around the punctuation and comparison
// operators in the canonical DDL. Keep other token boundaries and quoted
// bytes, and never combine two operators separated by input whitespace.
func normalizeMapSchemaSQL(sql string) string {
	const whitespace = " \t\n\r\f"
	sql = strings.Trim(sql, whitespace)
	sql = strings.TrimSuffix(sql, ";")
	var out strings.Builder
	needsSeparator := false
	for i := 0; i < len(sql); {
		c := sql[i]
		if strings.IndexByte(whitespace, c) >= 0 {
			i++
			continue
		}
		if needsSeparator {
			out.WriteByte(0)
		}
		needsSeparator = true
		start := i
		switch {
		case strings.IndexByte("(),", c) >= 0:
			i++
		case strings.IndexByte("=<>!", c) >= 0:
			i++
			if i < len(sql) && (sql[i] == '=' || c == '<' && sql[i] == '>') {
				i++
			}
		default:
			for i < len(sql) && strings.IndexByte(whitespace+"(),=<>!", sql[i]) < 0 {
				c = sql[i]
				i++
				if strings.IndexByte("'\"`[", c) < 0 {
					continue
				}
				closeQuote := c
				if c == '[' {
					closeQuote = ']'
				}
				for i < len(sql) {
					c = sql[i]
					i++
					if c == closeQuote {
						if closeQuote != ']' && i < len(sql) && sql[i] == closeQuote {
							i++
							continue
						}
						break
					}
				}
			}
		}
		out.WriteString(sql[start:i])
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
	extraUnique, err := mapExtraUnique(ctx, q, "project_map_entries")
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if extraUnique {
		return core.Fail("schema_invalid", "The project-map section table has an incompatible unique index.", 500)
	}
	return nil
}

// Only the primary key is unique in the authored table definition. Other
// unique indexes can disallow supported writes even on internally valid maps.
func mapExtraUnique(ctx context.Context, q mapSchemaReader, table string) (bool, error) {
	var extra bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_index_list(?) WHERE "unique"=1 AND origin!='pk')`, table).Scan(&extra)
	return extra, err
}

// ValidateCurrentImportWriteIndexes checks current retained table contracts
// and write-affecting indexes and triggers for startup and backup admission.
func ValidateCurrentImportWriteIndexes(ctx context.Context, q mapSchemaReader) error {
	for _, table := range []struct{ name, ddl, label string }{
		{"project_map_entry_history", mapEntryHistoryDDL, "entry history"},
		{"project_map_import_sources", ImportSourceTableSchemaSQL(), "import source"},
		{"project_map_import_items", ImportItemTableSchemaSQL(), "import item"},
		{"project_map_import_history", ImportHistoryTableSchemaSQL(), "import history"},
		{"project_map_import_identities", ImportIdentitySchemaSQL(), "import identity"},
	} {
		ok, err := mapSchemaDefinitionMatches(ctx, q, table.name, "table", table.ddl)
		if err != nil {
			return core.NormalizeStorageError(err)
		}
		if !ok {
			return core.Fail("schema_invalid", "The required project-map "+table.label+" table is missing or incompatible.", 500)
		}
	}
	// These authored tables have no trigger programs. The latest-occurrence
	// catalog verifies its own trigger inventory separately.
	var extraTrigger bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
		WHERE type='trigger' AND tbl_name COLLATE NOCASE IN (
			'project_map_entries', 'project_map_entry_history',
			'project_map_import_sources', 'project_map_import_items', 'project_map_import_history',
			'project_map_import_identities', 'project_map_import_membership',
			'project_map_import_source_proofs', 'project_map_import_approvals',
			'project_map_import_approval_history', 'project_map_import_initial_captures',
			'project_map_import_first_captures'
		))`).Scan(&extraTrigger); err != nil {
		return core.NormalizeStorageError(err)
	}
	if extraTrigger {
		return core.Fail("schema_invalid", "A project-map import write table has an unexpected trigger.", 500)
	}
	for _, table := range []string{
		"project_map_import_sources", "project_map_import_items",
		"project_map_import_history", "project_map_entry_history",
		"project_map_import_source_proofs",
		"project_map_import_approvals", "project_map_import_approval_history",
		"project_map_import_initial_captures", "project_map_import_first_captures",
	} {
		extra, err := mapExtraUnique(ctx, q, table)
		if err != nil {
			return core.NormalizeStorageError(err)
		}
		if extra {
			return core.Fail("schema_invalid", "A project-map write table has an incompatible unique index.", 500)
		}
	}
	// Membership and identities both have an authored UNIQUE constraint.
	// Keep those table-owned indexes; refuse only additional explicit ones.
	for _, table := range []string{"project_map_import_membership", "project_map_import_identities"} {
		var extra bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pragma_index_list(?) WHERE "unique"=1 AND origin='c'
		)`, table).Scan(&extra); err != nil {
			return core.NormalizeStorageError(err)
		}
		if extra {
			return core.Fail("schema_invalid", "A project-map write table has an incompatible unique index.", 500)
		}
	}
	// SQLite evaluates indexed expressions and partial predicates on writes,
	// even for non-unique indexes. Startup and backup separately prove the
	// exact editorial index DDL, so only that full index may use an expression.
	for _, layout := range []struct{ table, expressionIndex, message string }{
		{"project_map_import_sources", "", "The project-map source table has an incompatible computed index."},
		{"project_map_import_items", "", "The project-map mapping table has an incompatible computed index."},
		{"project_map_import_membership", "", "The project-map membership table has an incompatible computed index."},
		{"project_map_import_identities", "", "The project-map identity table has an incompatible computed index."},
		{"project_map_import_history", "", "The project-map import history table has an incompatible computed index."},
		{"project_map_entry_history", "", "The project-map entry history table has an incompatible computed index."},
		{"project_map_import_source_proofs", "", "The project-map import proof table has an incompatible computed index."},
		{"project_map_import_approvals", "", "The project-map approval table has an incompatible computed index."},
		{"project_map_import_approval_history", "", "The project-map approval history table has an incompatible computed index."},
		{"project_map_import_initial_captures", "", "The project-map initial-capture table has an incompatible computed index."},
		{"project_map_import_first_captures", "", "The project-map first-capture table has an incompatible computed index."},
		{"project_map_entries", "project_map_entries_editorial_order", "The project-map section table has an incompatible computed index."},
	} {
		var derived bool
		err := q.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pragma_index_list(?) i
			WHERE i.partial=1 OR (i.name<>? AND EXISTS(
				SELECT 1 FROM pragma_index_xinfo(i.name) x WHERE x.key=1 AND x.cid=-2
			))
		)`, layout.table, layout.expressionIndex).Scan(&derived)
		if err != nil {
			return core.NormalizeStorageError(err)
		}
		if derived {
			return core.Fail("schema_invalid", layout.message, 500)
		}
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
