// Package presentation owns provider-free project appearance and immutable history.
package presentation

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchemaWithCompatibility(ctx, "project_presentation", [][]string{{
		`CREATE TABLE project_presentations (
 project_id TEXT PRIMARY KEY NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 state_json TEXT NOT NULL,
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 );`,
		`CREATE TABLE project_presentation_history (
 project_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,revision),
 FOREIGN KEY(project_id) REFERENCES project_presentations(project_id) ON DELETE CASCADE
 );`,
	}, {core.PresentationWorkerDisplayNameIndexInstallSQL}, activeWorkerDisplayMigration()}, func(ctx context.Context, conn *sql.Conn, version int) error {
		if err := core.ValidateWorkerDisplayOrderIndex(ctx, conn, version >= 2); err != nil {
			return err
		}
		if version < 3 {
			return ValidateActiveWorkerDisplayPredecessor(ctx, conn)
		}
		if err := ValidateActiveWorkerDisplaySchema(ctx, conn); err != nil {
			return err
		}
		return ValidateActiveWorkerDisplayRows(ctx, conn)
	}, nil)
}

// ValidateActiveWorkerDisplayPredecessor ensures the projection names are
// vacant before Presentation 3 can create their canonical objects. SQLite
// object names compare case-insensitively; the owner or type of a collision
// cannot make it safe to accept in a predecessor.
func ValidateActiveWorkerDisplayPredecessor(ctx context.Context, reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	for _, expected := range ActiveWorkerDisplaySchemaSQL() {
		name := strings.Fields(expected)[2]
		var occupied bool
		if err := reader.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM sqlite_schema WHERE name=? COLLATE NOCASE)`, name).Scan(&occupied); err != nil {
			return core.NormalizeStorageError(err)
		}
		if occupied {
			return core.Fail("schema_invalid", "Active worker display predecessor occupies a reserved projection name.", 500)
		}
	}
	return nil
}

// ValidateActiveWorkerDisplaySchema checks the exact current projection
// definitions for both startup and backup admission.
func ValidateActiveWorkerDisplaySchema(ctx context.Context, reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	for _, expected := range ActiveWorkerDisplaySchemaSQL() {
		fields := strings.Fields(expected)
		kind, name := strings.ToLower(fields[1]), fields[2]
		var ddl sql.NullString
		err := reader.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
     FROM sqlite_schema WHERE type=? AND name=?`, kind, name).Scan(&ddl)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return core.NormalizeStorageError(err)
		}
		if !ddl.Valid || ddl.String != expected {
			return core.Fail("schema_invalid", "Active worker display projection is unavailable.", 500)
		}
	}
	// The canonical table declares the only implicit index; the explicit
	// ordering index is verified above. Additional attached objects can
	// impose constraints or extend writes from ordinary worker operations.
	var extras bool
	if err := reader.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM sqlite_schema WHERE tbl_name='active_worker_display' COLLATE NOCASE
		AND type IN ('index','trigger') AND NOT (
			type='index' AND (sql IS NULL OR name='active_worker_display_order')
		))`).Scan(&extras); err != nil {
		return core.NormalizeStorageError(err)
	}
	if extras {
		return core.Fail("schema_invalid", "Active worker display projection has unexpected schema objects.", 500)
	}
	return nil
}

// ValidateActiveWorkerDisplayRows requires an exact derived copy in both
// directions, within the same snapshot as startup or backup schema inspection.
func ValidateActiveWorkerDisplayRows(ctx context.Context, reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	var mismatch bool
	if err := reader.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM workers w
		WHERE NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)
		AND NOT EXISTS(SELECT 1 FROM active_worker_display a WHERE a.project_id=w.project_id AND a.id=w.id))
		OR EXISTS(
		SELECT 1 FROM active_worker_display a
		LEFT JOIN workers w ON w.project_id=a.project_id AND w.id=a.id
		WHERE w.id IS NULL OR a.name IS NOT w.name COLLATE BINARY
		OR EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=a.project_id AND r.worker_id=a.id))`).Scan(&mismatch); err != nil {
		return core.NormalizeStorageError(err)
	}
	if mismatch {
		return core.Fail("schema_invalid", "Active worker display projection is unavailable.", 500)
	}
	return nil
}

// ActiveWorkerDisplaySchemaSQL identifies the versioned projection used by
// active worker listings. Backup validation also uses these exact definitions.
func ActiveWorkerDisplaySchemaSQL() []string {
	return []string{
		`CREATE TABLE active_worker_display (
 project_id TEXT NOT NULL,id TEXT NOT NULL,name TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id,id) REFERENCES workers(project_id,id) ON DELETE CASCADE
)`,
		`CREATE INDEX active_worker_display_order ON active_worker_display(project_id,lower(name),id)`,
		core.ProjectPresentationV3CreateTriggerSQL,
		core.ProjectPresentationV3RenameTriggerSQL,
		core.ProjectPresentationV3RetireTriggerSQL,
		core.ProjectPresentationV3UnretireTriggerSQL,
	}
}

func activeWorkerDisplayMigration() []string {
	return append(ActiveWorkerDisplaySchemaSQL(),
		`INSERT INTO active_worker_display(project_id,id,name)
 SELECT w.project_id,w.id,w.name FROM workers w WHERE NOT EXISTS(
  SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)`)
}
