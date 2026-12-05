package core

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
)

const projectManageGrantColumnV1 = `can_manage INTEGER NOT NULL DEFAULT 0 CHECK(can_manage IN(0,1) AND (can_manage=0 OR (can_read=1 AND can_write=1)))`

const projectGrantsTablePrefix = `CREATE TABLE grants(credential_id TEXT NOT NULL REFERENCES credentials(id),project_id TEXT NOT NULL REFERENCES projects(id),can_read INTEGER NOT NULL CHECK(can_read IN(0,1)),can_write INTEGER NOT NULL CHECK(can_write IN(0,1)),`
const projectLegacyGrantsTable = projectGrantsTablePrefix + `PRIMARY KEY(credential_id,project_id))`
const projectManageGrantsTableV1 = projectGrantsTablePrefix + ` ` + projectManageGrantColumnV1 + `,PRIMARY KEY(credential_id,project_id))`

// Project management is an explicit grant alongside read/write, never an
// instance-administrator credential or an automatic upgrade of existing writers.
func (s *Store) ensureProjectManagement(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, "project_management", [][]string{{
		`ALTER TABLE grants ADD COLUMN ` + projectManageGrantColumnV1,
	}}, checkAdministrationVersions, nil)
}

// Before each administration migration writes, check both formats under its own
// exclusive writer transaction. This preserves independent domain commits.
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
	// Check the installed table definition, not just column presence. The
	// startup and backup paths accept the same shipped v1 layout.
	var validManagementLayout bool
	err := conn.QueryRowContext(ctx, `SELECT CASE
        WHEN EXISTS(SELECT 1 FROM metadata WHERE key='schema:project_management')
          THEN EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='grants'
            AND length(CAST(sql AS BLOB))<=16384 AND sql=?)
        ELSE EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='grants'
            AND length(CAST(sql AS BLOB))<=16384 AND sql=?)
        END`, projectManageGrantsTableV1, projectLegacyGrantsTable).Scan(&validManagementLayout)
	if err != nil {
		return storageError(err)
	}
	if !validManagementLayout {
		return Fail("schema_invalid", "The project management schema layout is invalid.", 500)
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
