package core

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

const workersV6Columns = `(project_id TEXT NOT NULL REFERENCES projects(id),id TEXT NOT NULL,name TEXT NOT NULL,PRIMARY KEY(project_id,id))`

// SQLite quotes the destination table name after an ALTER TABLE RENAME.
// Use the same spelling when creating a new database.
const workersV6Table = `CREATE TABLE "workers"` + workersV6Columns
const workersV6NameIndex = `CREATE INDEX workers_project_name ON workers(project_id,name)`
const presentationWorkerDisplayNameIndex = "workers_project_display_name"
const presentationWorkerDisplayNameIndexDefinition = presentationWorkerDisplayNameIndex + ` ON workers(project_id,lower(name),id)`
const workerDisplayOrderDomain = "worker_display_order"

// PresentationWorkerDisplayNameIndexSQL is the optional Presentation v2
// ordering index. Startup, backup inspection and the owner share its exact DDL.
const PresentationWorkerDisplayNameIndexSQL = `CREATE INDEX ` + presentationWorkerDisplayNameIndexDefinition

// PresentationWorkerDisplayNameIndexInstallSQL also adopts the exact index
// from an older Presentation v2/v3 store. Validate the name/layout first.
const PresentationWorkerDisplayNameIndexInstallSQL = `CREATE INDEX IF NOT EXISTS ` + presentationWorkerDisplayNameIndexDefinition

func (s *Store) ensureWorkerDisplayOrder(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, workerDisplayOrderDomain, [][]string{{PresentationWorkerDisplayNameIndexInstallSQL}},
		func(ctx context.Context, conn *sql.Conn, version int) error {
			var presentationAlreadyIndexed bool
			if version == 0 {
				if err := conn.QueryRowContext(ctx, `SELECT EXISTS(
					SELECT 1 FROM metadata WHERE key='schema:project_presentation' AND value IN ('2','3'))`).Scan(&presentationAlreadyIndexed); err != nil {
					return storageError(err)
				}
			}
			return ValidateWorkerDisplayOrderIndex(ctx, conn, version == 1 || presentationAlreadyIndexed)
		},
		func(ctx context.Context, conn *sql.Conn) error {
			return ValidateWorkerDisplayOrderIndex(ctx, conn, true)
		})
}

// ValidateWorkerDisplayOrderIndex rejects a reserved name with other DDL, or
// a stamped index that is absent. IF NOT EXISTS may only adopt this layout.
func ValidateWorkerDisplayOrderIndex(ctx context.Context, q workerSchemaReader, required bool) error {
	var matching, exact int
	err := q.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(
		CASE WHEN type='index' AND name=? AND tbl_name='workers'
			AND length(CAST(sql AS BLOB))<=16384 AND sql=? THEN 1 ELSE 0 END),0)
		FROM sqlite_schema WHERE name=? COLLATE NOCASE`,
		presentationWorkerDisplayNameIndex, PresentationWorkerDisplayNameIndexSQL, presentationWorkerDisplayNameIndex).Scan(&matching, &exact)
	if err != nil {
		return storageError(err)
	}
	if (matching != 1 || exact != 1) && (required || matching != 0) {
		return Fail("schema_invalid", "Worker display name index is unavailable.", 500)
	}
	return nil
}

// WorkerSchemaV6SQL supplies the canonical physical definitions to backup
// inspection. Active-name uniqueness uses the worker retirement domain.
func WorkerSchemaV6SQL() []string {
	return []string{workersV6Table, workersV6NameIndex}
}

type workerSchemaReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type workerDataReader interface {
	workerSchemaReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ValidateWorkerSchemaV6 keeps startup and backup inspection on the same
// physical contract. Only the primary key may impose an unconditional unique
// index; the name index must not block reuse after a worker retires.
// Additional ordinary lookup indexes are harmless, but SQLite evaluates
// expressions, partial predicates, and collations when writing a worker.
func ValidateWorkerSchemaV6(ctx context.Context, q workerDataReader) error {
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='workers'
			AND length(CAST(sql AS BLOB))<=16384 AND sql=?)
		AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name='workers_project_name'
			AND tbl_name='workers' AND length(CAST(sql AS BLOB))<=16384 AND sql=?)
		AND NOT EXISTS(SELECT 1 FROM pragma_index_list('workers') i
			WHERE (i."unique"=1 AND i.origin<>'pk')
                OR EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND coalesce(upper(coll),'') NOT IN ('BINARY','NOCASE','RTRIM'))
				OR ((i.name=? COLLATE NOCASE OR i.partial=1
					OR EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND cid=-2))
					AND NOT (i."unique"=0 AND i.partial=0 AND EXISTS(
						SELECT 1 FROM sqlite_schema WHERE type='index' AND name=i.name
							AND name=? AND tbl_name='workers' AND length(CAST(sql AS BLOB))<=16384 AND sql=?))))`,
		workersV6Table, workersV6NameIndex, presentationWorkerDisplayNameIndex,
		presentationWorkerDisplayNameIndex, PresentationWorkerDisplayNameIndexSQL).Scan(&valid)
	if err != nil {
		return storageError(err)
	}
	if !valid {
		return Fail("schema_invalid", "The worker schema layout is invalid.", 500)
	}
	valid, err = presentationV3WorkerTriggersValid(ctx, q, "workers",
		presentationV3CreateTriggerName, ProjectPresentationV3CreateTriggerSQL,
		presentationV3RenameTriggerName, ProjectPresentationV3RenameTriggerSQL)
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
func ValidateActiveWorkerNames(ctx context.Context, q workerDataReader) error {
	if err := validateWorkerStorageClasses(ctx, q); err != nil {
		return err
	}
	var hasRetirements bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='worker_retirements')`).Scan(&hasRetirements); err != nil {
		return storageError(err)
	}
	query := `SELECT EXISTS(SELECT 1 FROM workers w`
	if hasRetirements {
		if err := ValidateWorkerRetirementsSnapshot(ctx, q); err != nil {
			return NormalizeStorageError(err)
		}
		query += ` WHERE NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)`
	}
	query += ` GROUP BY w.project_id COLLATE BINARY,w.name COLLATE BINARY HAVING count(*)>1)`
	var duplicate bool
	if err := q.QueryRowContext(ctx, query).Scan(&duplicate); err != nil {
		return storageError(err)
	}
	if duplicate {
		return Fail("schema_invalid", "Active worker names are not unique within a project.", 500)
	}
	return nil
}

// Reject instead of coercing retained identifiers to text during rebuild.
func validateWorkerStorageClasses(ctx context.Context, q workerSchemaReader) error {
	var invalid bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workers
		WHERE typeof(project_id)<>'text' OR typeof(id)<>'text' OR typeof(name)<>'text')`).Scan(&invalid); err != nil {
		return storageError(err)
	}
	if invalid {
		return Fail("schema_invalid", "The retained worker identities or names are not text.", 500)
	}
	return nil
}

// Retained predecessors have the same project relationship and identity
// key. The optional name constraint is deliberately replaced in v6. Also
// allow the supported nullable name and NOCASE name layouts; retained values
// are checked separately and an existing uniqueness rule must use BINARY.
func predecessorWorkerDefinitionMatches(definition string) bool {
	const prefix = `CREATE TABLE workers(project_id TEXT NOT NULL REFERENCES projects(id),id TEXT`
	const primary = `,PRIMARY KEY(project_id,id)`
	const nameUnique = `,UNIQUE(project_id,name)`
	const binaryNameUnique = `,UNIQUE(project_id,name COLLATE BINARY)`
	const identifiers = "WORKERS PROJECT_ID PROJECTS ID NAME BINARY NOCASE"
	actual, ok := retainedSchemaTokensWithComments(definition, identifiers, true)
	if !ok {
		return false
	}
	matches := func(canonical string) bool {
		want, ok := retainedSchemaTokens(canonical, identifiers)
		return ok && slices.Equal(actual, want)
	}
	for _, keyConstraints := range []string{" NOT NULL", " NOT NULL COLLATE BINARY", " COLLATE BINARY NOT NULL"} {
		start := prefix + keyConstraints + ",name "
		for _, name := range []string{"TEXT NOT NULL", "TEXT"} {
			for _, unique := range []string{"", nameUnique, binaryNameUnique} {
				if matches(start + name + primary + unique + ")") {
					return true
				}
			}
		}
		if matches(start + `TEXT COLLATE NOCASE NOT NULL` + primary + binaryNameUnique + ")") {
			return true
		}
	}
	return false
}

func predecessorWorkerNameUsesNoCase(definition string) bool {
	tokens, _ := retainedSchemaTokensWithComments(definition, "WORKERS PROJECT_ID PROJECTS ID NAME BINARY NOCASE", true)
	return slices.Contains(tokens, "NOCASE")
}

// ValidatePredecessorWorkerIndexes requires a supported physical table and a destination-compatible primary
// key and allows the legacy table-declared worker-name constraint. The
// canonical workers_project_name index is the only explicit index the writer
// can recreate. Refuse unrecognized indexes before dropping the table: their
// definitions and retained dependencies are not part of this migration. A
// worker-owned trigger would also be dropped, so inspect and startup both refuse it.
func ValidatePredecessorWorkerIndexes(ctx context.Context, q interface {
	workerSchemaReader
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) error {
	var unexpected bool
	var definition, retiredIndex sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT
		(SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
		 FROM sqlite_schema WHERE type='table' AND name='workers' COLLATE NOCASE),
		(SELECT name FROM pragma_index_list('workers') WHERE origin='u'),
		NOT EXISTS(
		SELECT 1 FROM pragma_index_list('workers') i
		WHERE i.origin='pk' AND i."unique"=1 AND i.partial=0
			AND (SELECT count(*) FROM pragma_index_xinfo(i.name) WHERE key=1)=2
			AND EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name)
				WHERE key=1 AND seqno=0 AND name='project_id' COLLATE NOCASE AND coll='BINARY' COLLATE NOCASE)
			AND EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name)
				WHERE key=1 AND seqno=1 AND name='id' COLLATE NOCASE AND coll='BINARY' COLLATE NOCASE)
		) OR EXISTS(
		SELECT 1 FROM pragma_index_list('workers') i
		WHERE i."unique"=1 AND i.origin<>'pk' AND NOT (
			i.origin='u' AND i.partial=0
			AND (SELECT count(*) FROM pragma_index_xinfo(i.name) WHERE key=1)=2
			AND EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name)
				WHERE key=1 AND seqno=0 AND name='project_id' COLLATE NOCASE AND coll='BINARY' COLLATE NOCASE)
			AND EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name)
				WHERE key=1 AND seqno=1 AND name='name' COLLATE NOCASE AND coll='BINARY' COLLATE NOCASE)
		)) OR EXISTS(
		SELECT 1 FROM sqlite_schema WHERE type='index' AND tbl_name='workers' COLLATE NOCASE
		AND sql IS NOT NULL AND (name<>'workers_project_name' OR sql<>?)
		) OR EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND tbl_name='workers' COLLATE NOCASE)`, workersV6NameIndex).Scan(&definition, &retiredIndex, &unexpected); err != nil {
		return storageError(err)
	}
	if unexpected || !definition.Valid || !predecessorWorkerDefinitionMatches(definition.String) {
		return Fail("schema_invalid", "The worker schema layout is invalid.", 500)
	}
	// Of the supported definitions, only the predecessor name column can
	// contain NOCASE. The replacement uses BINARY. A retained view/trigger
	// that may read workers (including through a view chain or SELECT *)
	// can therefore silently change behavior. Refuse potential dependencies
	// rather than evaluating retained SQL or trying to prove it harmless.
	if predecessorWorkerNameUsesNoCase(definition.String) {
		var mayDependOnWorkerComparison bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE type IN ('view','trigger') AND instr(lower(sql),'workers')>0)`).Scan(&mayDependOnWorkerComparison); err != nil {
			return storageError(err)
		}
		if mayDependOnWorkerComparison {
			return Fail("schema_invalid", "Worker name migration would change comparisons used by retained schema.", 500)
		}
	}
	if !retiredIndex.Valid {
		return nil
	}
	// A trigger on another table or a view survives the rebuild. SQLite
	// resolves INDEXED BY when the object is used, so the rebuild and its
	// foreign-key check can succeed while leaving that object unusable.
	rows, err := q.QueryContext(ctx, `SELECT sql FROM sqlite_schema
		WHERE type IN ('view','trigger') AND instr(lower(sql),lower(?))>0`, retiredIndex.String)
	if err != nil {
		return storageError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ddl string
		if err := rows.Scan(&ddl); err != nil {
			return storageError(err)
		}
		if workerDDLUsesIndex(ddl, retiredIndex.String) {
			return Fail("schema_invalid", "Worker name migration would remove an index required by retained schema.", 500)
		}
	}
	if err := rows.Err(); err != nil {
		return storageError(err)
	}
	return nil
}

// workerDDLUsesIndex recognizes an INDEXED BY clause without compiling or
// executing retained SQL. Match whole identifiers and skip trivia so a
// comment or string that merely mentions the removed index is harmless.
func workerDDLUsesIndex(ddl, index string) bool {
	state := 0
	for len(ddl) > 0 {
		c := ddl[0]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f':
			ddl = ddl[1:]
			continue
		case strings.HasPrefix(ddl, "\uFEFF"):
			ddl = ddl[len("\uFEFF"):]
			continue
		case strings.HasPrefix(ddl, "--"):
			end := strings.IndexByte(ddl, '\n')
			if end < 0 {
				return false
			}
			ddl = ddl[end+1:]
			continue
		case strings.HasPrefix(ddl, "/*"):
			end := strings.Index(ddl[2:], "*/")
			if end < 0 {
				return false
			}
			ddl = ddl[end+4:]
			continue
		}
		var token string
		quoted := c == '"' || c == '\'' || c == '`' || c == '['
		switch {
		case quoted:
			end := c
			if c == '[' {
				end = ']'
			}
			i := 1
			for i < len(ddl) {
				if ddl[i] == end {
					if c != '[' && i+1 < len(ddl) && ddl[i+1] == end {
						i += 2
						continue
					}
					break
				}
				i++
			}
			if i == len(ddl) {
				return false
			}
			token, ddl = ddl[1:i], ddl[i+1:]
		case workerDDLIdentifierByte(c):
			i := 1
			for i < len(ddl) && workerDDLIdentifierByte(ddl[i]) {
				i++
			}
			token, ddl = ddl[:i], ddl[i:]
		default:
			ddl = ddl[1:]
		}
		switch {
		case state == 2 && strings.EqualFold(token, index):
			return true
		case !quoted && strings.EqualFold(token, "INDEXED"):
			state = 1
		case state == 1 && !quoted && strings.EqualFold(token, "BY"):
			state = 2
		default:
			state = 0
		}
	}
	return false
}

func workerDDLIdentifierByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func migrateWorkerNames(ctx context.Context, conn *sql.Conn) error {
	// The rebuild copies only these three ordinary columns. Refuse unknown
	// fields (including generated/hidden columns) before DROP. The shared
	// index validator also rejects worker-owned triggers.
	var unexpected bool
	if err := conn.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM pragma_table_xinfo('workers'))<>3
		OR EXISTS(SELECT 1 FROM pragma_table_xinfo('workers')
			WHERE name COLLATE NOCASE NOT IN ('project_id','id','name') OR hidden<>0)`).Scan(&unexpected); err != nil {
		return storageError(err)
	}
	if unexpected {
		return Fail("schema_invalid", "The worker schema layout is invalid.", 500)
	}
	if err := ValidatePredecessorWorkerIndexes(ctx, conn); err != nil {
		return err
	}
	if err := validateWorkerStorageClasses(ctx, conn); err != nil {
		return err
	}
	// A foreign key to the legacy name cannot be checked after the rebuild:
	// SQLite reports a mismatch instead of a violation row once its unique
	// parent key disappears. Refuse it while the original table is intact.
	var referencesName bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM sqlite_schema AS s, pragma_foreign_key_list(s.name) AS f
		WHERE s.type='table' AND f."table"='workers' COLLATE NOCASE AND f."to"='name' COLLATE NOCASE
	)`).Scan(&referencesName); err != nil {
		return mutationError(ctx, err)
	}
	if referencesName {
		return Fail("schema_invalid", "Worker name migration would remove the key of a retained worker-name reference.", 500)
	}
	for _, statement := range []string{
		"CREATE TABLE workers_v6" + workersV6Columns,
		// The supported predecessor is an ordinary rowid table with no
		// shadowing column. Retained views and triggers may use that identity.
		"INSERT INTO workers_v6(rowid,project_id,id,name) SELECT rowid,project_id,id,name FROM workers",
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
		return mutationError(ctx, err)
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
