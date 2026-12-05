// Package presentation owns provider-free project appearance and immutable history.
package presentation

import (
	"context"

	"github.com/benhook1013/FireController/internal/core"
)

func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "project_presentation", []string{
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
	}, []string{WorkerDisplayNameIndexSQL}, activeWorkerDisplayMigration())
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
		`CREATE TRIGGER active_worker_display_create AFTER INSERT ON workers
 WHEN NOT EXISTS(SELECT 1 FROM worker_retirements WHERE project_id=NEW.project_id AND worker_id=NEW.id)
 BEGIN INSERT INTO active_worker_display(project_id,id,name) VALUES(NEW.project_id,NEW.id,NEW.name); END`,
		`CREATE TRIGGER active_worker_display_rename AFTER UPDATE OF name ON workers
 BEGIN UPDATE active_worker_display SET name=NEW.name WHERE project_id=OLD.project_id AND id=OLD.id; END`,
		`CREATE TRIGGER active_worker_display_retire AFTER INSERT ON worker_retirements
 BEGIN DELETE FROM active_worker_display WHERE project_id=NEW.project_id AND id=NEW.worker_id; END`,
		`CREATE TRIGGER active_worker_display_unretire AFTER DELETE ON worker_retirements
 BEGIN INSERT INTO active_worker_display(project_id,id,name)
  SELECT project_id,id,name FROM workers WHERE project_id=OLD.project_id AND id=OLD.worker_id; END`,
	}
}

func activeWorkerDisplayMigration() []string {
	return append(ActiveWorkerDisplaySchemaSQL(),
		`INSERT INTO active_worker_display(project_id,id,name)
 SELECT w.project_id,w.id,w.name FROM workers w WHERE NOT EXISTS(
  SELECT 1 FROM worker_retirements r WHERE r.project_id=w.project_id AND r.worker_id=w.id)`)
}
