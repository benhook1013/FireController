package jobs

import (
	"context"
	"database/sql"

	"github.com/benhook1013/FireController/internal/core"
)

// WorkerStatusIndexSQL is the canonical jobs v10 index. Equality selectors
// precede the continuation key so a page never walks another worker or status.
const WorkerStatusIndexSQL = `CREATE INDEX jobs_project_worker_status_order ON jobs(project_id,worker_id,status,id)`

// These expressions normalize RFC3339Nano without rounding fractional seconds.
const progressTimestampZone = "CASE WHEN substr(created_at,-1)='Z' THEN 1 ELSE 6 END"
const ProgressTimestampSeconds = "unixepoch(substr(created_at,1,19)||substr(created_at,-(" + progressTimestampZone + ")))"
const ProgressTimestampNanos = "CAST(substr((CASE WHEN substr(created_at,20,1)='.' THEN substr(created_at,21,length(created_at)-20-(" + progressTimestampZone + ")) ELSE '' END)||'000000000',1,9) AS INTEGER)"

// Treat rows without a parseable second as protected, as the old retention
// ranking did. One sentinel past SQLite's date range keeps them first.
const ProgressRetentionSeconds = "COALESCE(" + ProgressTimestampSeconds + ",253402300800)"
const ProgressRetentionDomain = "job_progress_retention"
const ProgressRetentionIndexSQL = "CREATE INDEX job_progress_history_retention ON job_progress_history(project_id,job_id,job_revision," + ProgressRetentionSeconds + " DESC," + ProgressTimestampNanos + " DESC)"

const workerStatusIndexName = "jobs_project_worker_status_order"

// EnsureSchema installs the jobs tables during exclusive startup, before the
// API begins serving requests. Runtime handlers never perform schema changes.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	// Conversion belongs only to the migration introducing unified progress (v8).
	// Capture the retained version inside the same exclusive transaction; later
	// migrations must not replay legacy archives over already-authored progress.
	convertLegacy := false
	if err := store.EnsureSchemaWithCompatibility(ctx, "jobs", schemaMigrations(), func(_ context.Context, _ *sql.Conn, version int) error {
		convertLegacy = version < 8
		return nil
	}, func(ctx context.Context, conn *sql.Conn) error {
		if !convertLegacy {
			return nil
		}
		return migrateProgress(ctx, conn)
	}); err != nil {
		return err
	}
	return store.EnsureSchema(ctx, ProgressRetentionDomain, []string{ProgressRetentionIndexSQL})
}

func schemaMigrations() [][]string {
	return [][]string{
		{
			`CREATE TABLE IF NOT EXISTS jobs (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 title TEXT NOT NULL,
 brief TEXT NOT NULL,
 worker_id TEXT,
 status TEXT NOT NULL CHECK (status IN ('active', 'parked', 'blocked', 'completed')),
 revision INTEGER NOT NULL CHECK (revision >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY (project_id, id),
 FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
 FOREIGN KEY (project_id, worker_id) REFERENCES workers(project_id, id)
);`,
			`CREATE INDEX IF NOT EXISTS jobs_project_order ON jobs(project_id, id);`,
			`CREATE INDEX IF NOT EXISTS jobs_project_worker_order ON jobs(project_id, worker_id, id);`,
			`CREATE INDEX IF NOT EXISTS jobs_project_status_order ON jobs(project_id, status, id);`,
			`CREATE TABLE IF NOT EXISTS job_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id, job_id, revision),
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
);`,
		}, {
			`CREATE TABLE IF NOT EXISTS job_checkpoints (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 done TEXT NOT NULL,
 next TEXT NOT NULL,
 blocker TEXT NOT NULL,
 evidence_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
);`,
			`CREATE INDEX IF NOT EXISTS job_checkpoints_project_job_sequence ON job_checkpoints(project_id, job_id, sequence DESC);`,
		}, {
			`CREATE TABLE job_updates (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 body TEXT NOT NULL,
 evidence_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
);`,
			`CREATE INDEX job_updates_project_job_sequence ON job_updates(project_id,job_id,sequence DESC);`,
			`CREATE TABLE job_checklists (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 items_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id),
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
);`,
			`CREATE TABLE job_checklist_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 items_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id,revision),
 FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id) ON DELETE CASCADE
);`,
		}, {
			`CREATE TABLE worker_primary_jobs (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_id TEXT,
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id)
);`,
			`CREATE TABLE worker_primary_job_history (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_id TEXT,
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 reason TEXT NOT NULL CHECK (reason IN ('selected','cleared','job_reassigned')),
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,worker_id,revision),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id)
);`,
		}, {
			`CREATE TABLE worker_pause_state (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 paused INTEGER NOT NULL CHECK (paused IN (0,1)),
 reason TEXT NOT NULL CHECK (paused = 1 OR reason = ''),
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
);`,
			`CREATE TABLE worker_pause_history (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 paused INTEGER NOT NULL CHECK (paused IN (0,1)),
 reason TEXT NOT NULL CHECK (paused = 1 OR reason = ''),
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,worker_id,revision),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
);`,
		}, {
			`CREATE TABLE notes (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 worker_id TEXT,
 job_id TEXT,
 phase TEXT NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('reminder','source')),
 body TEXT NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('pending','consumed','dismissed')),
 status_reason TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY (project_id,id),
 FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id)
);`,
			`CREATE INDEX notes_project_created ON notes(project_id,created_at DESC,id DESC);`,
			`CREATE INDEX notes_project_status_created ON notes(project_id,status,created_at DESC,id DESC);`,
			`CREATE INDEX notes_project_worker_created ON notes(project_id,worker_id,created_at DESC,id DESC);`,
			`CREATE INDEX notes_project_job_created ON notes(project_id,job_id,created_at DESC,id DESC);`,
			`CREATE TABLE note_revisions (
 project_id TEXT NOT NULL,
 note_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 worker_id TEXT,
 job_id TEXT,
 phase TEXT NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('reminder','source')),
 body TEXT NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('pending','consumed','dismissed')),
 status_reason TEXT NOT NULL,
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 recorded_at TEXT NOT NULL,
 PRIMARY KEY (project_id,note_id,revision),
 FOREIGN KEY (project_id,note_id) REFERENCES notes(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id)
);`,
		}, {
			`CREATE TABLE job_summaries (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 title TEXT NOT NULL,
 body TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE
);`,
			`CREATE TABLE job_summary_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 job_revision INTEGER NOT NULL CHECK (job_revision >= 1),
 title TEXT NOT NULL,
 body TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id,revision),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE
);`,
		}, ProgressSchemaSQL(), {
			`CREATE TABLE job_blockers (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 blocker_job_id TEXT NOT NULL,
 PRIMARY KEY (project_id,job_id,blocker_job_id),
 CHECK (job_id <> blocker_job_id),
 FOREIGN KEY (project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY (project_id,blocker_job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE
);`,
			`CREATE INDEX job_blockers_project_blocker ON job_blockers(project_id,blocker_job_id);`,
		}, {WorkerStatusIndexSQL}}
}

// BackupOwnedMigrationSQL returns the precise additive declarations for
// backup inventory of the retained Jobs summary and blocker layouts.
func BackupOwnedMigrationSQL(version int) []string {
	if version != 7 && version != 9 {
		return nil
	}
	return schemaMigrations()[version-1]
}
