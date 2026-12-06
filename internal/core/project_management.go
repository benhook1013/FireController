package core

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
)

// Keep the bounded SQL read identical before and after migration.
const boundedProjectGrantsDefinition = `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
	FROM sqlite_schema WHERE type='table' AND name='grants'`

const maxProjectGrantsDefinitionBytes = 16384

const projectManageGrantColumnV1 = `can_manage INTEGER NOT NULL DEFAULT 0 CHECK(can_manage IN(0,1) AND (can_manage=0 OR (can_read=1 AND can_write=1)))`

const projectGrantsTablePrefix = `CREATE TABLE grants(credential_id TEXT NOT NULL REFERENCES credentials(id),project_id TEXT NOT NULL REFERENCES projects(id),can_read INTEGER NOT NULL CHECK(can_read IN(0,1)),can_write INTEGER NOT NULL CHECK(can_write IN(0,1)),`
const projectLegacyGrantsTable = projectGrantsTablePrefix + `PRIMARY KEY(credential_id,project_id))`
const projectManageGrantsTableV1 = projectGrantsTablePrefix + ` ` + projectManageGrantColumnV1 + `,PRIMARY KEY(credential_id,project_id))`

// ProjectGrantsDefinitionMatches checks the expected grant constraints and key,
// allowing SQL formatting but not removing token boundaries. The canonical
// definitions contain no quoted literals or identifiers.
func ProjectGrantsDefinitionMatches(definition string, current bool) bool {
	if len(definition) > maxProjectGrantsDefinitionBytes {
		return false
	}
	canonical := projectLegacyGrantsTable
	if current {
		canonical = projectManageGrantsTableV1
	}
	normalize := func(sql string) string {
		var b strings.Builder
		space, previousPunctuation := false, true
		for i := range len(sql) {
			c := sql[i]
			if strings.IndexByte(" \t\r\n\f", c) >= 0 {
				space = true
				continue
			}
			punctuation := strings.IndexByte("(),=", c) >= 0
			if space && !previousPunctuation && !punctuation {
				b.WriteByte(' ')
			}
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			b.WriteByte(c)
			space, previousPunctuation = false, punctuation
		}
		return b.String()
	}
	return normalize(definition) == normalize(canonical)
}

// Project management is an explicit grant alongside read/write, never an
// instance-administrator credential or an automatic upgrade of existing writers.
func (s *Store) ensureProjectManagement(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, "project_management", [][]string{{
		`ALTER TABLE grants ADD COLUMN ` + projectManageGrantColumnV1,
	}}, checkAdministrationVersions, func(ctx context.Context, conn *sql.Conn) error {
		// SQLite preserves the predecessor formatting when it appends the
		// column. Validate the actual stored definition before the exclusive
		// transaction commits either the ALTER or its version stamp.
		return ValidateProjectGrantsDefinition(ctx, conn, true)
	})
}

// ValidateProjectGrantsDefinition reads only a bounded canonical definition.
// Unstamped predecessors also need headroom for SQLite's actual ALTER TABLE.
func ValidateProjectGrantsDefinition(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, current bool) error {
	var definition sql.NullString
	if err := q.QueryRowContext(ctx, boundedProjectGrantsDefinition).Scan(&definition); err != nil {
		return storageError(err)
	}
	return checkProjectGrantsDefinition(definition, current)
}

func checkProjectGrantsDefinition(definition sql.NullString, current bool) error {
	if !definition.Valid || !ProjectGrantsDefinitionMatches(definition.String, current) {
		return Fail("schema_invalid", "The project management schema layout is invalid.", 500)
	}
	// SQLite retains predecessor formatting and appends the new column with
	// a comma and space. Apply the same cap before startup and restoration.
	if !current && len(definition.String) > maxProjectGrantsDefinitionBytes-len(", "+projectManageGrantColumnV1) {
		return Fail("schema_invalid", "The legacy project grants definition is too large to migrate.", 500)
	}
	return nil
}

// Check retained administration layouts before the base upgrade and again
// under each administration migration's exclusive writer transaction.
func checkAdministrationVersions(ctx context.Context, conn *sql.Conn, _ int) error {
	for _, domain := range []string{"project_management", "worker_retirements"} {
		var raw string
		err := conn.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", "schema:"+domain).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return storageError(err)
		}
		version, err := strconv.Atoi(raw)
		if err != nil || version < 1 || strconv.Itoa(version) != raw {
			return Fail("schema_invalid", "Domain schema version metadata is invalid.", 500)
		}
		if version > 1 {
			return Fail("schema_unsupported", "A domain schema is newer than this service; use a compatible binary.", 500)
		}
	}
	// A predecessor can use equivalent whitespace and keyword casing. Match
	// full tokens, including every constraint, before and after adding the
	// management column, and use the same stamped-layout check in backup.
	var grantsDefinition sql.NullString
	var managementStamped bool
	err := conn.QueryRowContext(ctx, `SELECT
		(`+boundedProjectGrantsDefinition+`),
		EXISTS(SELECT 1 FROM metadata WHERE key='schema:project_management')`).Scan(&grantsDefinition, &managementStamped)
	if err != nil {
		return storageError(err)
	}
	if err = checkProjectGrantsDefinition(grantsDefinition, managementStamped); err != nil {
		return err
	}
	// A version stamp is insufficient when the retirement table has been
	// omitted or replaced. Keep runtime startup aligned with backup validation.
	var definition sql.NullString
	err = conn.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
        FROM sqlite_schema WHERE type='table' AND name='worker_retirements'
        AND EXISTS(SELECT 1 FROM metadata WHERE key='schema:worker_retirements')`).Scan(&definition)
	if errors.Is(err, sql.ErrNoRows) {
		var stamped, hasObject bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key='schema:worker_retirements'),
            EXISTS(SELECT 1 FROM sqlite_schema WHERE lower(name)='worker_retirements')`).Scan(&stamped, &hasObject); err != nil {
			return storageError(err)
		}
		if stamped {
			return Fail("schema_invalid", "The worker retirement schema is missing.", 500)
		}
		if hasObject {
			return Fail("schema_invalid", "The worker retirement schema has no version stamp.", 500)
		}
	} else if err != nil {
		return storageError(err)
	} else if !definition.Valid || definition.String != workerRetirementsV1Table {
		return Fail("schema_invalid", "The worker retirement schema layout is invalid.", 500)
	}
	return nil
}
