package core

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// Keep the bounded SQL read identical before and after migration.
const boundedProjectGrantsDefinition = `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
	FROM sqlite_schema WHERE type='table' AND name='grants' COLLATE NOCASE`

const maxProjectGrantsDefinitionBytes = 16384

// A bounded SQLite UTF-16 definition can take up to three decoded UTF-8
// bytes per two stored bytes. The stored catalog cap remains authoritative.
const maxCurrentDDLDecodedBytes = 3 * maxProjectGrantsDefinitionBytes / 2

const projectManageGrantColumnV1 = `can_manage INTEGER NOT NULL DEFAULT 0 CHECK(can_manage IN(0,1) AND (can_manage=0 OR (can_read=1 AND can_write=1)))`

const projectGrantsTablePrefix = `CREATE TABLE grants(credential_id TEXT NOT NULL REFERENCES credentials(id),project_id TEXT NOT NULL REFERENCES projects(id),can_read INTEGER NOT NULL CHECK(can_read IN(0,1)),can_write INTEGER NOT NULL CHECK(can_write IN(0,1)),`
const projectLegacyGrantsTable = projectGrantsTablePrefix + `PRIMARY KEY(credential_id,project_id))`
const projectManageGrantsTableV1 = projectGrantsTablePrefix + ` ` + projectManageGrantColumnV1 + `,PRIMARY KEY(credential_id,project_id))`

// ProjectGrantsDefinitionMatches allows whitespace, SQL comments, and known
// quoted identifiers without treating quoted keywords or literals as SQL tokens.
func ProjectGrantsDefinitionMatches(definition string, current bool) bool {
	canonical := projectLegacyGrantsTable
	decodedLimit := maxProjectGrantsDefinitionBytes
	if current {
		canonical = projectManageGrantsTableV1
		decodedLimit = maxCurrentDDLDecodedBytes
	}
	return retainedBinaryTextDefinitionMatches(definition, canonical, "GRANTS CREDENTIAL_ID CREDENTIALS ID PROJECT_ID PROJECTS CAN_READ CAN_WRITE CAN_MANAGE BINARY", decodedLimit)
}

func retainedSchemaDefinitionMatches(definition, canonical, identifiers string) bool {
	return retainedSchemaDefinitionMatchesWithComments(definition, canonical, identifiers, false)
}

func retainedSchemaDefinitionMatchesWithComments(definition, canonical, identifiers string, allowComments bool) bool {
	actual, ok := retainedSchemaTokensWithComments(definition, identifiers, allowComments)
	if !ok {
		return false
	}
	want, ok := retainedSchemaTokens(canonical, identifiers)
	return ok && slices.Equal(actual, want)
}

// Tokenize only the syntax used by these bounded, canonical layouts. Keep
// adjacent tokens separate, and recognize quotes only around listed simple
// identifiers. The only supported string literal is the exact empty default.
// Stored SQL is never executed to classify it.
func retainedSchemaTokens(definition, identifiers string) ([]string, bool) {
	return retainedSchemaTokensWithComments(definition, identifiers, false)
}

func retainedSchemaTokensWithComments(definition, identifiers string, allowComments bool) ([]string, bool) {
	return retainedSchemaTokensWithLimit(definition, identifiers, allowComments, maxProjectGrantsDefinitionBytes)
}

func retainedSchemaTokensWithLimit(definition, identifiers string, allowComments bool, decodedLimit int) ([]string, bool) {
	if len(definition) > decodedLimit {
		return nil, false
	}
	var tokens []string
	isWord := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
	}
	for i := 0; i < len(definition); {
		c := definition[i]
		switch {
		case strings.IndexByte(" \t\r\n\f", c) >= 0:
			i++
		case allowComments && strings.HasPrefix(definition[i:], "/*"):
			comment := definition[i+2:]
			end := strings.Index(comment, "*/")
			if end < 0 || strings.IndexByte(comment[:end], 0) >= 0 {
				return nil, false
			}
			i += end + 4
		case allowComments && strings.HasPrefix(definition[i:], "--"):
			comment := definition[i+2:]
			end := strings.IndexByte(comment, '\n')
			if end < 0 {
				end = len(comment)
			}
			if strings.IndexByte(comment[:end], 0) >= 0 {
				return nil, false
			}
			i += end + 2
		case strings.IndexByte("(),=", c) >= 0:
			tokens = append(tokens, definition[i:i+1])
			i++
		case isWord(c):
			start := i
			for i < len(definition) && isWord(definition[i]) {
				i++
			}
			tokens = append(tokens, strings.ToUpper(definition[start:i]))
		case c == '"' || c == '`' || c == '[':
			close := c
			if c == '[' {
				close = ']'
			}
			i++
			start := i
			for i < len(definition) && isWord(definition[i]) {
				i++
			}
			if i == start || i == len(definition) || definition[i] != close {
				return nil, false
			}
			identifier := strings.ToUpper(definition[start:i])
			if !strings.Contains(" "+identifiers+" ", " "+identifier+" ") {
				return nil, false
			}
			tokens = append(tokens, identifier)
			i++
		case c == '\'' && i+1 < len(definition) && definition[i+1] == '\'':
			tokens = append(tokens, "''")
			i += 2
		default:
			return nil, false
		}
	}
	return tokens, true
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
	var fitsAlter, indexesValid, noTriggers bool
	suffix := ""
	if !current {
		suffix = ", " + projectManageGrantColumnV1
	}
	// CAST to BLOB uses SQLite's database encoding, unlike Go string length.
	// Check the projected ALTER only after the current definition is bounded.
	err := q.QueryRowContext(ctx, `SELECT
		CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END,
		CASE WHEN length(CAST(sql AS BLOB))<=16384
			THEN length(CAST(sql || ? AS BLOB))<=16384 ELSE 0 END,
		NOT EXISTS(SELECT 1 FROM pragma_index_list('grants') i
			WHERE i.origin<>'pk' AND (i."unique"=1 OR i.partial=1 OR EXISTS(
				SELECT 1 FROM pragma_index_xinfo(i.name) x WHERE x.key=1 AND x.cid<0))),
		NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND tbl_name='grants' COLLATE NOCASE)
		FROM sqlite_schema WHERE type='table' AND name='grants' COLLATE NOCASE`, suffix).Scan(&definition, &fitsAlter, &indexesValid, &noTriggers)
	if errors.Is(err, sql.ErrNoRows) {
		return Fail("schema_invalid", "The project management schema layout is invalid.", 500)
	}
	if err != nil {
		return storageError(err)
	}
	if err = checkProjectGrantsDefinition(definition, current); err != nil {
		return err
	}
	if !indexesValid || !noTriggers {
		return Fail("schema_invalid", "The project management schema layout is invalid.", 500)
	}
	if !fitsAlter {
		return Fail("schema_invalid", "The legacy project grants definition is too large to migrate.", 500)
	}
	return nil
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
	var managementStamped, retirementStamped bool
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
		switch domain {
		case "project_management":
			managementStamped = true
		case "worker_retirements":
			retirementStamped = true
		}
	}
	// A predecessor can use equivalent whitespace and keyword casing. Match
	// full tokens, including every constraint, before and after adding the
	// management column, and use the same stamped-layout check in backup.
	if err := ValidateProjectGrantsDefinition(ctx, conn, managementStamped); err != nil {
		return err
	}
	// A version stamp is insufficient when the retirement table has been
	// omitted or replaced. Keep runtime startup aligned with backup validation.
	if retirementStamped {
		valid, err := WorkerRetirementTableValid(ctx, conn)
		if err != nil {
			return storageError(err)
		}
		if !valid {
			return Fail("schema_invalid", "The worker retirement schema layout is invalid.", 500)
		}
	} else {
		var hasObject bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE lower(name)='worker_retirements')`).Scan(&hasObject); err != nil {
			return storageError(err)
		}
		if hasObject {
			return Fail("schema_invalid", "The worker retirement schema has no version stamp.", 500)
		}
	}
	return nil
}

const (
	presentationV3RetireTriggerName   = "active_worker_display_retire"
	presentationV3UnretireTriggerName = "active_worker_display_unretire"
	presentationV3CreateTriggerName   = "active_worker_display_create"
	presentationV3RenameTriggerName   = "active_worker_display_rename"
	// These definitions belong to the v3 active-worker projection shared by
	// its package migration and the core startup physical checks.
	ProjectPresentationV3CreateTriggerSQL = `CREATE TRIGGER ` + presentationV3CreateTriggerName + ` AFTER INSERT ON workers
 WHEN NOT EXISTS(SELECT 1 FROM worker_retirements WHERE project_id=NEW.project_id AND worker_id=NEW.id)
 BEGIN INSERT INTO active_worker_display(project_id,id,name) VALUES(NEW.project_id,NEW.id,NEW.name); END`
	ProjectPresentationV3RenameTriggerSQL = `CREATE TRIGGER ` + presentationV3RenameTriggerName + ` AFTER UPDATE OF name ON workers
 BEGIN UPDATE active_worker_display SET name=NEW.name WHERE project_id=OLD.project_id AND id=OLD.id; END`
	// ProjectPresentationV3RetireTriggerSQL is shared with the SQLite migration
	// which owns the trigger; core also checks it before opening retained data.
	ProjectPresentationV3RetireTriggerSQL = `CREATE TRIGGER ` + presentationV3RetireTriggerName + ` AFTER INSERT ON worker_retirements
 BEGIN DELETE FROM active_worker_display WHERE project_id=NEW.project_id AND id=NEW.worker_id; END`
	// ProjectPresentationV3UnretireTriggerSQL is the companion delete trigger.
	ProjectPresentationV3UnretireTriggerSQL = `CREATE TRIGGER ` + presentationV3UnretireTriggerName + ` AFTER DELETE ON worker_retirements
 BEGIN INSERT INTO active_worker_display(project_id,id,name)
  SELECT project_id,id,name FROM workers WHERE project_id=OLD.project_id AND id=OLD.worker_id; END`
)

// WorkerRetirementTableValid is the shared startup and backup physical layout test.
func WorkerRetirementTableValid(ctx context.Context, q projectHandleReader) (bool, error) {
	valid, err := exactTableWithoutExplicitIndexes(ctx, q, "worker_retirements", workerRetirementsV1Table)
	if err != nil || !valid {
		return valid, err
	}
	return presentationV3WorkerTriggersValid(ctx, q, "worker_retirements",
		presentationV3RetireTriggerName, ProjectPresentationV3RetireTriggerSQL,
		presentationV3UnretireTriggerName, ProjectPresentationV3UnretireTriggerSQL)
}

// Version 3 installs a known trigger pair on each owner table together with
// the marker. No earlier supported layout permits table-owned triggers.
func presentationV3WorkerTriggersValid(ctx context.Context, q workerSchemaReader, table, firstName, firstSQL, secondName, secondSQL string) (bool, error) {
	var valid bool
	err := q.QueryRowContext(ctx, `WITH owner_triggers AS (
		SELECT name,sql FROM sqlite_schema WHERE type='trigger' AND tbl_name=? COLLATE NOCASE LIMIT 3
	)
	SELECT CASE WHEN EXISTS(SELECT 1 FROM metadata WHERE key='schema:project_presentation' AND value='3')
	THEN (SELECT count(*)=2 FROM owner_triggers)
		AND EXISTS(SELECT 1 FROM owner_triggers WHERE name=? AND sql=?)
		AND EXISTS(SELECT 1 FROM owner_triggers WHERE name=? AND sql=?)
	ELSE NOT EXISTS(SELECT 1 FROM owner_triggers) END`,
		table, firstName, firstSQL, secondName, secondSQL).Scan(&valid)
	return valid, err
}

func exactTableWithoutSideEffects(ctx context.Context, q projectHandleReader, name, definition string) (bool, error) {
	valid, err := exactTableWithoutExplicitIndexes(ctx, q, name, definition)
	if err != nil || !valid {
		return valid, err
	}
	err = q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM sqlite_schema
		WHERE type='trigger' AND tbl_name=? COLLATE NOCASE)`, name).Scan(&valid)
	return valid, err
}

// The expected table DDL already identifies its implicit indexes; any explicit
// index is outside these domains' contracts and can change accepted writes.
func exactTableWithoutExplicitIndexes(ctx context.Context, q projectHandleReader, name, definition string) (bool, error) {
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
		WHERE type='table' AND name=? AND tbl_name=? AND length(CAST(sql AS BLOB))<=16384 AND sql=?)
		AND NOT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND tbl_name=? AND sql IS NOT NULL)`,
		name, name, definition, name).Scan(&valid)
	return valid, err
}
