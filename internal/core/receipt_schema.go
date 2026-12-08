package core

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

const receiptBeforeTimestamp = `(instance_id TEXT NOT NULL,principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL,`
const receiptTimestampDefinition = `created_at TEXT NOT NULL DEFAULT ''`
const receiptTimestampColumn = receiptTimestampDefinition + `,`
const maxRetainedReceiptDefinitionBytes = 16384
const receiptPrimaryKey = `PRIMARY KEY(instance_id,principal_id,project_id,operation,target,key))`
const receiptV2Columns = receiptBeforeTimestamp + receiptPrimaryKey
const receiptCurrentTable = `CREATE TABLE receipts` + receiptBeforeTimestamp + receiptTimestampColumn + receiptPrimaryKey

type receiptSchemaReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ValidateRetainedReceiptSchema pins both the columns' lookup collation and
// the primary-key collation. PRAGMA table_xinfo omits the former and inspecting
// just the index would miss a column with a different default. Match only
// the forms emitted by fresh creation and the supported SQLite migrations.
func ValidateRetainedReceiptSchema(ctx context.Context, q receiptSchemaReader, version int) error {
	canonical := `CREATE TABLE receipts` + receiptV2Columns
	decodedLimit := maxRetainedReceiptDefinitionBytes
	if version >= 3 {
		canonical = receiptCurrentTable
		decodedLimit = maxCurrentDDLDecodedBytes
	}
	// Current lookup indexes may only use collations SQLite provides on
	// every Controller connection; an externally registered collation is
	// not a supported dependency of receipt insertion.
	var definition sql.NullString
	var fitsAlter, indexesValid bool
	suffix := ""
	if version < 3 {
		suffix = ", " + receiptTimestampDefinition
	}
	err := q.QueryRowContext(ctx, `SELECT
		CASE WHEN length(CAST(sql AS BLOB))<=? THEN sql END,
		CASE WHEN length(CAST(sql AS BLOB))<=?
			THEN length(CAST(sql || ? AS BLOB))<=? ELSE 0 END,
		NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND tbl_name='receipts' COLLATE NOCASE)
		AND NOT EXISTS(SELECT 1 FROM pragma_index_list('receipts') i
			WHERE (i."unique"=1 AND i.origin<>'pk') OR i.partial=1
			OR EXISTS(SELECT 1 FROM pragma_index_xinfo(i.name) WHERE key=1 AND
				(cid<0 OR (? AND (coll IS NULL OR coll COLLATE NOCASE NOT IN ('BINARY','NOCASE','RTRIM'))))))
		FROM sqlite_schema WHERE type='table' AND name='receipts' COLLATE NOCASE`, maxRetainedReceiptDefinitionBytes, maxRetainedReceiptDefinitionBytes, suffix,
		maxRetainedReceiptDefinitionBytes, version >= 3).Scan(&definition, &fitsAlter, &indexesValid)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return storageError(err)
	}
	if !definition.Valid || !fitsAlter || !indexesValid || !retainedReceiptDefinitionMatches(definition.String, canonical, decodedLimit) {
		return Fail("schema_invalid", "The retained receipt schema layout is invalid.", 500)
	}
	if version == 2 {
		return validateReceiptSchemaDependencies(ctx, q)
	}
	return nil
}

// BINARY is the default lookup collation. Allow explicitly declaring it once
// per column without permitting it elsewhere or changing the canonical key.
func retainedReceiptDefinitionMatches(definition, canonical string, decodedLimit int) bool {
	const identifiers = "RECEIPTS INSTANCE_ID PRINCIPAL_ID PROJECT_ID OPERATION TARGET KEY FINGERPRINT RESPONSE_JSON CREATED_AT BINARY"
	return retainedBinaryTextDefinitionMatches(definition, canonical, identifiers, decodedLimit)
}

func retainedBinaryTextDefinitionMatches(definition, canonical, identifiers string, decodedLimit int) bool {
	actual, ok := retainedSchemaTokensWithLimit(definition, identifiers, true, decodedLimit)
	if !ok {
		return false
	}
	want, ok := retainedSchemaTokens(canonical, identifiers)
	if !ok {
		return false
	}
	j := 0
	skipBinary := func() bool {
		if j+1 >= len(actual) || actual[j] != "COLLATE" || actual[j+1] != "BINARY" {
			return false
		}
		j += 2
		return true
	}
	explicit := false
	for i, token := range want {
		if j >= len(actual) || actual[j] != token {
			return false
		}
		j++
		switch {
		case token == "TEXT":
			explicit = skipBinary()
		case token == "NULL" && i >= 2 && want[i-1] == "NOT" && want[i-2] == "TEXT" && !explicit:
			skipBinary()
		}
	}
	return j == len(actual)
}

// Before changing the v2 table shape, refuse schema objects whose observable
// behavior may change. A simple explicit-column view stays supported because
// adding a column cannot change its input or output. More complex definitions
// are not interpreted or executed to try to prove them harmless.
func validateReceiptSchemaDependencies(ctx context.Context, q receiptSchemaReader) error {
	const maxObjects = 256
	rows, err := q.QueryContext(ctx, `SELECT type,
		CASE WHEN length(CAST(name AS BLOB))<=? THEN name END,
		CASE WHEN length(CAST(sql AS BLOB))<=? THEN sql END
		FROM sqlite_schema WHERE type IN ('trigger','view')
		AND sql GLOB '*[Rr][Ee][Cc][Ee][Ii][Pp][Tt][Ss]*'
		LIMIT ?`, maxRetainedReceiptDefinitionBytes, maxRetainedReceiptDefinitionBytes, maxObjects+1)
	if err != nil {
		return storageError(err)
	}
	defer rows.Close()
	invalid := func() error {
		return Fail("schema_invalid", "The retained receipt migration cannot verify a view or trigger dependency.", 500)
	}
	for n := 0; rows.Next(); n++ {
		var kind string
		var name, definition sql.NullString
		if err := rows.Scan(&kind, &name, &definition); err != nil {
			return storageError(err)
		}
		if n >= maxObjects || !name.Valid || !definition.Valid {
			return invalid()
		}
		tokens, ok := retainedDependencyIdentifiers(definition.String)
		if !ok {
			return invalid()
		}
		if _, references := tokens["receipts"]; references &&
			(kind != "view" || !stableReceiptProjectionView(name.String, definition.String)) {
			return invalid()
		}
	}
	if err := rows.Err(); err != nil {
		return storageError(err)
	}
	return nil
}

// Views of views are covered at the direct source: a direct view either
// preserves this explicit result contract or causes the migration to refuse.
func stableReceiptProjectionView(name, definition string) bool {
	const columns = "INSTANCE_ID PRINCIPAL_ID PROJECT_ID OPERATION TARGET KEY FINGERPRINT RESPONSE_JSON"
	if name == "" || strings.IndexFunc(name, func(r rune) bool {
		return !(r == '_' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9')
	}) >= 0 {
		return false
	}
	name = strings.ToUpper(name)
	tokens, ok := retainedSchemaTokensWithComments(definition, "RECEIPTS "+columns+" "+name, true)
	if !ok || len(tokens) < 8 || tokens[0] != "CREATE" || tokens[1] != "VIEW" || tokens[2] != name ||
		tokens[3] != "AS" || tokens[4] != "SELECT" || tokens[len(tokens)-2] != "FROM" || tokens[len(tokens)-1] != "RECEIPTS" {
		return false
	}
	projection := tokens[5 : len(tokens)-2]
	for i, token := range projection {
		if (i%2 == 1 && token != ",") || (i%2 == 0 && !strings.Contains(" "+columns+" ", " "+token+" ")) {
			return false
		}
	}
	return len(projection)%2 == 1
}

func sqliteASCIILower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// Over-approximate identifiers, not SQL grammar: SQLite sometimes accepts
// single-quoted strings as identifiers. Treat all quoted names or literals as
// possible references rather than claiming such an ambiguous dependency safe.
func retainedDependencyIdentifiers(definition string) (map[string]struct{}, bool) {
	if len(definition) > maxRetainedReceiptDefinitionBytes || strings.IndexByte(definition, 0) >= 0 {
		return nil, false
	}
	found := map[string]struct{}{}
	isWord := func(c byte) bool {
		return c >= 0x80 || c == '$' || c == '_' ||
			(c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	}
	for i := 0; i < len(definition); {
		c := definition[i]
		switch {
		case strings.HasPrefix(definition[i:], "--"):
			end := strings.IndexByte(definition[i+2:], '\n')
			if end < 0 {
				return found, true
			}
			i += 2 + end + 1
		case strings.HasPrefix(definition[i:], "/*"):
			end := strings.Index(definition[i+2:], "*/")
			if end < 0 {
				return nil, false
			}
			i += 2 + end + 2
		case c == '\'' || c == '"' || c == '`' || c == '[':
			closeQuote := c
			if c == '[' {
				closeQuote = ']'
			}
			i++
			var token strings.Builder
			closed := false
			for i < len(definition) {
				b := definition[i]
				i++
				if b == closeQuote {
					if c == '[' || i == len(definition) || definition[i] != closeQuote {
						closed = true
						break
					}
					i++
				}
				token.WriteByte(b)
			}
			if !closed {
				return nil, false
			}
			found[sqliteASCIILower(token.String())] = struct{}{}
		case isWord(c):
			start := i
			for i < len(definition) && isWord(definition[i]) {
				i++
			}
			found[sqliteASCIILower(definition[start:i])] = struct{}{}
		default:
			i++
		}
	}
	return found, true
}
