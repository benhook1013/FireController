package coordimport

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strings"
)

func importVersion(ctx context.Context, db SnapshotReader) (int, error) {
	var raw string
	if err := db.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:coordination_import' AND typeof(value)='text'`).Scan(&raw); err != nil {
		return 0, err
	}
	switch raw {
	case "1":
		return 1, nil
	case "2":
		return 2, nil
	default:
		return 0, conflict()
	}
}

// sqliteImportDDLToken distinguishes tokens from quoted names, string literals
// and comments. Only catalog DDL already parsed by SQLite reaches this check.
var sqliteImportDDLToken = regexp.MustCompile("(?s:/\\*.*?\\*/)|--[^\\n]*|'(?:''|[^'])*'|\"(?:\"\"|[^\"])*\"|`(?:``|[^`])*`|\\[[^]]*\\]|[\\pL\\pN_$]+|[^ \\t\\r\\n\\f]")

func validateImportTableDDL(ctx context.Context, db SnapshotReader, table string) error {
	var definition sql.NullString
	err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
		FROM sqlite_schema WHERE type='table' AND name=?`, table).Scan(&definition)
	if err != nil {
		return err
	}
	if !definition.Valid {
		return conflict()
	}
	verifyCollation := table == "coordination_import_state" || table == "coordination_import_batches"
	wantBinary := false
	var tokens []string
	for _, token := range sqliteImportDDLToken.FindAllString(definition.String, -1) {
		if strings.HasPrefix(token, "--") || strings.HasPrefix(token, "/*") {
			continue
		}
		if wantBinary {
			switch strings.ToUpper(token) {
			case "BINARY", "\"BINARY\"", "`BINARY`", "[BINARY]", "'BINARY'":
			default:
				return conflict()
			}
			wantBinary = false
		} else if verifyCollation && strings.EqualFold(token, "COLLATE") {
			wantBinary = true
		}
		tokens = append(tokens, token)
	}
	if wantBinary {
		return conflict()
	}
	// Match the write constraints in the owning declarations in EnsureSchema,
	// independently of pragma_table_xinfo and pragma_foreign_key_list, which
	// omit CHECK expressions.
	switch table {
	case "coordination_import_state", "coordination_import_batches":
		want := []string{"CHECK", "(", "REVISION", ">", "=", "1", ")"}
		checks := 0
		for i, token := range tokens {
			if !strings.EqualFold(token, "CHECK") || i+1 == len(tokens) || tokens[i+1] != "(" {
				continue
			}
			if !importDDLClauseMatches(tokens[i:], want, 2) {
				return conflict()
			}
			checks++
		}
		if checks != 1 {
			return conflict()
		}
	case "coordination_import_records", "coordination_import_messages":
		// Neither mapping declaration owns a CHECK constraint. Keep this
		// independent of column collation and foreign-key timing; the key
		// inventory below admits the supported equivalent mapping layouts.
		for i, token := range tokens {
			if strings.EqualFold(token, "CHECK") && i+1 < len(tokens) && tokens[i+1] == "(" {
				return conflict()
			}
		}
	}
	return nil
}

// SQL keywords must be bare, but known column and table names may use the
// supported SQLite identifier quoting. Token boundaries remain significant.
func importDDLClauseMatches(tokens, want []string, identifiers ...int) bool {
	if len(tokens) < len(want) {
		return false
	}
	for i, expected := range want {
		token := tokens[i]
		if slices.Contains(identifiers, i) && len(token) >= 2 {
			first, last := token[0], token[len(token)-1]
			if first == last && (first == '"' || first == '`') || first == '[' && last == ']' {
				token = token[1 : len(token)-1]
			}
		}
		if !strings.EqualFold(token, expected) {
			return false
		}
	}
	return true
}

// ValidatePhysicalSchema verifies the declared columns and key identities that
// make later import CAS and source-to-job mappings enforceable. Backup inventory
// separately owns table/column inventory and foreign-key targets/actions.
func ValidatePhysicalSchema(ctx context.Context, db SnapshotReader) error {
	version, err := importVersion(ctx, db)
	if err != nil {
		return err
	}
	var hasMessages bool
	if err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='coordination_import_messages' COLLATE NOCASE AND type='table')`).Scan(&hasMessages); err != nil {
		return err
	}
	if hasMessages != (version == 2) {
		return conflict()
	}
	type column struct {
		name, kind  string
		notNull, pk int
	}
	tables := []struct {
		name    string
		columns []column
	}{
		{"coordination_import_state", []column{
			{"project_id", "TEXT", 0, 1}, {"revision", "INTEGER", 1, 0},
		}},
		{"coordination_import_records", []column{
			{"project_id", "TEXT", 1, 1}, {"source", "TEXT", 1, 2}, {"source_key", "TEXT", 1, 3},
			{"job_id", "TEXT", 1, 0}, {"import_revision", "INTEGER", 1, 0}, {"item_sha256", "TEXT", 1, 0},
			{"source_sha256", "TEXT", 1, 0}, {"item_json", "TEXT", 1, 0}, {"created_at", "TEXT", 1, 0},
		}},
		{"coordination_import_batches", []column{
			{"project_id", "TEXT", 1, 1}, {"revision", "INTEGER", 1, 2}, {"source", "TEXT", 1, 0},
			{"source_sha256", "TEXT", 1, 0}, {"payload_sha256", "TEXT", 1, 0}, {"actor_id", "TEXT", 1, 0},
			{"worker_id", "TEXT", 1, 0}, {"created_at", "TEXT", 1, 0},
		}},
	}
	if version == 2 {
		tables = append(tables, struct {
			name    string
			columns []column
		}{"coordination_import_messages", []column{
			{"project_id", "TEXT", 1, 1}, {"source", "TEXT", 1, 2}, {"source_key", "TEXT", 1, 3},
			{"message_id", "TEXT", 1, 0}, {"conversation_id", "TEXT", 1, 0}, {"reply_message_id", "TEXT", 1, 0},
			{"import_revision", "INTEGER", 1, 0}, {"item_sha256", "TEXT", 1, 0}, {"source_sha256", "TEXT", 1, 0}, {"item_json", "TEXT", 1, 0}, {"created_at", "TEXT", 1, 0},
		}})
	}
	for _, table := range tables {
		rows, err := db.QueryContext(ctx, `SELECT cid,name,type,"notnull",pk,hidden FROM pragma_table_xinfo(?) ORDER BY cid`, table.name)
		if err != nil {
			return err
		}
		count := 0
		for rows.Next() {
			var cid, hidden int
			var got column
			if err = rows.Scan(&cid, &got.name, &got.kind, &got.notNull, &got.pk, &hidden); err != nil {
				break
			}
			if hidden != 0 || count >= len(table.columns) || cid != count || got != table.columns[count] {
				err = conflict()
				break
			}
			count++
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		if count != len(table.columns) {
			return conflict()
		}
		// A BINARY key does not override ordinary comparisons against state
		// and batch columns. Historical mapping tables independently pin
		// their key/index and use explicit BINARY comparisons and cursors.
		if err := validateImportTableDDL(ctx, db, table.name); err != nil {
			return err
		}
		keys := [][]string{}
		for _, c := range table.columns {
			if c.pk > 0 {
				if len(keys) == 0 {
					keys = append(keys, []string{})
				}
				keys[0] = append(keys[0], c.name)
			}
		}
		if table.name == "coordination_import_records" {
			keys = append(keys, []string{"project_id", "job_id"})
		}
		if table.name == "coordination_import_messages" {
			keys = append(keys, []string{"project_id", "message_id"})
		}
		// More unique keys than the writer owns can reject otherwise valid
		// imports. Allow ordinary lookup indexes, but not expressions or
		// partial predicates that must evaluate on the import write path.
		var unsupportedLookup bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pragma_index_list(?) i WHERE i."unique"=0
			AND (i.partial<>0 OR EXISTS(
				SELECT 1 FROM pragma_index_xinfo(i.name) x WHERE x.key=1 AND x.cid<0
			))
		)`, table.name).Scan(&unsupportedLookup); err != nil {
			return err
		}
		if unsupportedLookup {
			return conflict()
		}
		var uniqueKeys int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_index_list(?) WHERE "unique"=1`, table.name).Scan(&uniqueKeys); err != nil {
			return err
		}
		if uniqueKeys != len(keys) {
			return conflict()
		}
		for keyIndex, names := range keys {
			query := `SELECT EXISTS(SELECT 1 FROM pragma_index_list(?) i WHERE i."unique"=1 AND i.partial=0`
			args := []any{table.name}
			if keyIndex == 0 {
				query += ` AND i.origin='pk'`
			}
			query += ` AND (SELECT count(*) FROM pragma_index_xinfo(i.name) WHERE key=1)=?`
			args = append(args, len(names))
			for position, name := range names {
				cid := -1
				for i, c := range table.columns {
					if c.name == name {
						cid = i
						break
					}
				}
				query += ` AND EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND seqno=? AND name=? AND cid=? AND coll COLLATE NOCASE='BINARY' AND "desc"=0)`
				args = append(args, position, name, cid)
			}
			query += `)`
			var valid bool
			if err := db.QueryRowContext(ctx, query, args...).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return conflict()
			}
		}
		// SQLite affinity does not prohibit BLOB keys in TEXT columns. Refuse
		// noncanonical storage classes before keyset paging or text selectors:
		// scanning a BLOB into a Go string would hide that identity difference.
		checks := make([]string, len(table.columns))
		args := make([]any, 0, len(table.columns))
		for i, c := range table.columns {
			checks[i] = `typeof("` + c.name + `")<>?`
			if c.pk > 0 && c.kind == "TEXT" {
				// The initial cursor precedes every valid mapping key.
				checks[i] += ` OR "` + c.name + `" COLLATE BINARY=''`
			}
			args = append(args, strings.ToLower(c.kind))
		}
		var invalidType bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "`+table.name+`" WHERE `+strings.Join(checks, " OR ")+`)`, args...).Scan(&invalidType); err != nil {
			return err
		}
		if invalidType {
			return conflict()
		}
	}
	return ctx.Err()
}
