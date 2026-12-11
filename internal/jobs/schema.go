package jobs

import (
	"context"
	"database/sql"
	"errors"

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
	if err := store.EnsureSchema(ctx, ProgressRetentionDomain, []string{ProgressRetentionIndexSQL}); err != nil {
		return err
	}
	return store.EnsureSchemaWithCompatibility(ctx, AssignmentProvenanceDomain, [][]string{AssignmentProvenanceSchemaSQL()},
		func(ctx context.Context, conn *sql.Conn, version int) error {
			if version != 0 {
				return validateAssignmentProvenanceLayout(ctx, conn)
			}
			return nil
		}, func(ctx context.Context, conn *sql.Conn) error {
			sequence, err := assignmentEventHighWater(ctx, conn)
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO job_assignment_cutover(singleton,legacy_through_sequence) VALUES(1,?)`, sequence); err != nil {
				return core.NormalizeStorageError(err)
			}
			return validateAssignmentProvenanceLayout(ctx, conn)
		})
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

// ValidateAssignmentProvenanceLayoutForBackup checks the writer's exact
// layout and allocator/cutover consistency without opening a Store. It returns
// typed errors for proven mismatches and preserves incomplete read errors.
func ValidateAssignmentProvenanceLayoutForBackup(ctx context.Context, q assignmentSchemaReader) error {
	return validateAssignmentProvenanceLayout(ctx, q)
}

// AssignmentProvenanceDomain is independent of the Jobs migration numbering.
const AssignmentProvenanceDomain = "job_assignment_provenance"

const assignmentCutoverDDL = `CREATE TABLE job_assignment_cutover (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 legacy_through_sequence INTEGER NOT NULL CHECK(legacy_through_sequence>=0)
) STRICT`

const assignmentProvenanceDDL = `CREATE TABLE job_assignment_provenance (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_principal_id TEXT NOT NULL CHECK(length(actor_principal_id)>0),
 actor_worker_id TEXT,
 previous_worker_id TEXT,
 next_worker_id TEXT,
 sender_omitted INTEGER NOT NULL DEFAULT 0 CHECK(sender_omitted IN (0,1) AND (sender_omitted=0 OR actor_worker_id IS NOT NULL)),
 PRIMARY KEY(project_id,job_id,revision),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id),
 FOREIGN KEY(project_id,actor_worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY(project_id,previous_worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY(project_id,next_worker_id) REFERENCES workers(project_id,id),
 CHECK(previous_worker_id IS NOT next_worker_id),
 CHECK(revision>1 OR previous_worker_id IS NULL),
 CHECK((previous_worker_id IS NOT NULL AND previous_worker_id IS NOT actor_worker_id)
    OR (next_worker_id IS NOT NULL AND next_worker_id IS NOT actor_worker_id))
) STRICT`

const assignmentCutoverInsertDDL = `CREATE TRIGGER job_assignment_cutover_insert BEFORE INSERT ON job_assignment_cutover
 WHEN EXISTS(SELECT 1 FROM job_assignment_cutover)
 BEGIN SELECT RAISE(ABORT,'assignment cutover is immutable'); END`
const assignmentCutoverUpdateDDL = `CREATE TRIGGER job_assignment_cutover_update BEFORE UPDATE ON job_assignment_cutover
 BEGIN SELECT RAISE(ABORT,'assignment cutover is immutable'); END`
const assignmentCutoverDeleteDDL = `CREATE TRIGGER job_assignment_cutover_delete BEFORE DELETE ON job_assignment_cutover
 BEGIN SELECT RAISE(ABORT,'assignment cutover is immutable'); END`

const assignmentProvenanceUpdateDDL = `CREATE TRIGGER job_assignment_provenance_update BEFORE UPDATE ON job_assignment_provenance
 BEGIN SELECT RAISE(ABORT,'assignment attribution is immutable'); END`

// No old binary can generate a new assignment notice merely by ignoring the
// new domain stamp. The writer must first stage an exact transition, and the
// physical event sequence (available AFTER INSERT) must follow the cutover.
// The writer stages the joint sender budget decision using canonical Go JSON;
// this guard enforces its exact envelope, while snapshot/replay independently
// recompute that decision from the witnessed immutable identities.
const assignmentProvenanceEventDDL = `CREATE TRIGGER job_assignment_provenance_event AFTER INSERT ON events
 WHEN NEW.event_type IN ('job.assigned','job.unassigned') AND NOT EXISTS(
  SELECT 1 FROM job_assignment_cutover c
  JOIN job_assignment_provenance p ON p.project_id=NEW.project_id AND p.job_id=NEW.resource_id AND p.revision=NEW.revision
  JOIN jobs j ON j.project_id=p.project_id AND j.id=p.job_id AND j.revision=p.revision AND j.worker_id IS p.next_worker_id
  JOIN job_history h ON h.project_id=p.project_id AND h.job_id=p.job_id AND h.revision=p.revision AND h.actor_id=p.actor_principal_id
  WHERE c.singleton=1 AND NEW.sequence>c.legacy_through_sequence AND p.actor_principal_id=NEW.actor_id
  AND CASE WHEN json_valid(NEW.payload_json) THEN
   json_type(NEW.payload_json)='object'
   AND json_type(NEW.payload_json,'$.recipient_worker_id')='text'
   AND json_extract(NEW.payload_json,'$.recipient_worker_id')=CASE NEW.event_type
    WHEN 'job.assigned' THEN p.next_worker_id ELSE p.previous_worker_id END
   AND json_extract(NEW.payload_json,'$.recipient_worker_id') IS NOT p.actor_worker_id
   AND (SELECT count(*) FROM json_each(NEW.payload_json))=CASE WHEN p.actor_worker_id IS NULL OR p.sender_omitted=1 THEN 1 ELSE 2 END
   AND CASE WHEN p.actor_worker_id IS NULL OR p.sender_omitted=1 THEN json_type(NEW.payload_json,'$.sender_worker_id') IS NULL
    ELSE json_type(NEW.payload_json,'$.sender_worker_id')='text'
     AND json_extract(NEW.payload_json,'$.sender_worker_id')=p.actor_worker_id END
  ELSE 0 END
 )
 BEGIN SELECT RAISE(ABORT,'assignment event has no exact attributed transition'); END`

// AssignmentProvenanceSchemaSQL is the canonical independent v1 layout. No retained
// proof row is keyed to job_history: those revisions can expire independently
// of both referenced events. A present row with NULL actor_worker_id means the
// admitted actor had no worker binding; legacy events do not acquire rows.
func AssignmentProvenanceSchemaSQL() []string {
	return []string{assignmentCutoverDDL, assignmentProvenanceDDL, assignmentCutoverInsertDDL, assignmentCutoverUpdateDDL, assignmentCutoverDeleteDDL, assignmentProvenanceUpdateDDL, assignmentProvenanceEventDDL}
}

type assignmentSchemaReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func assignmentSchemaInvalid() error {
	return core.Fail("schema_invalid", "The retained job assignment attribution layout is invalid.", 500)
}

func requireAssignmentDefinition(ctx context.Context, q assignmentSchemaReader, kind, name, table, ddl string) error {
	var actual sql.NullString
	// CAST to BLOB measures the database encoding; canonical DDL can occupy
	// twice its UTF-8 length on a UTF-16 store. Keep a bounded fetch and compare
	// the decoded text exactly, without normalizing the definition.
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(sql)='text' AND length(CAST(sql AS BLOB))<=? THEN sql END
 FROM sqlite_schema WHERE type=? AND name=? AND tbl_name=?`, 2*len(ddl), kind, name, table).Scan(&actual)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!actual.Valid || actual.String != ddl) {
		return assignmentSchemaInvalid()
	}
	return err
}

func assignmentEventHighWater(ctx context.Context, q assignmentSchemaReader) (int64, error) {
	// Match the core-owned physical source before trusting its allocator.
	// A MAX of retained events cannot stand in for the AUTOINCREMENT high
	// water after retention. MAX is used only to reject inconsistent state.
	const eventsDDL = `CREATE TABLE events(sequence INTEGER PRIMARY KEY AUTOINCREMENT,project_id TEXT NOT NULL REFERENCES projects(id),event_type TEXT NOT NULL,resource_id TEXT NOT NULL,revision INTEGER NOT NULL,actor_id TEXT NOT NULL,payload_json TEXT NOT NULL,created_at TEXT NOT NULL)`
	if err := requireAssignmentDefinition(ctx, q, "table", "events", "events", eventsDDL); err != nil {
		return 0, err
	}
	var rows, retained int64
	var sequence sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT count(*),MIN(CASE WHEN typeof(seq)='integer' AND seq>0 THEN seq END),
 (SELECT COALESCE(MAX(sequence),0) FROM events) FROM sqlite_sequence WHERE name='events'`).Scan(&rows, &sequence, &retained)
	if err != nil {
		return 0, err
	}
	if rows == 0 && retained == 0 {
		return 0, nil
	}
	if rows != 1 || !sequence.Valid || sequence.Int64 < retained {
		return 0, assignmentSchemaInvalid()
	}
	return sequence.Int64, nil
}

func validateAssignmentProvenanceLayout(ctx context.Context, q assignmentSchemaReader) error {
	for _, object := range []struct{ kind, name, table, ddl string }{
		{"table", "job_assignment_cutover", "job_assignment_cutover", assignmentCutoverDDL},
		{"table", "job_assignment_provenance", "job_assignment_provenance", assignmentProvenanceDDL},
		{"trigger", "job_assignment_cutover_insert", "job_assignment_cutover", assignmentCutoverInsertDDL},
		{"trigger", "job_assignment_cutover_update", "job_assignment_cutover", assignmentCutoverUpdateDDL},
		{"trigger", "job_assignment_cutover_delete", "job_assignment_cutover", assignmentCutoverDeleteDDL},
		{"trigger", "job_assignment_provenance_update", "job_assignment_provenance", assignmentProvenanceUpdateDDL},
		{"trigger", "job_assignment_provenance_event", "events", assignmentProvenanceEventDDL},
	} {
		if err := requireAssignmentDefinition(ctx, q, object.kind, object.name, object.table, object.ddl); err != nil {
			return err
		}
	}
	highWater, err := assignmentEventHighWater(ctx, q)
	if err != nil {
		return err
	}
	var cutover sql.NullInt64
	err = q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(legacy_through_sequence)='integer' THEN legacy_through_sequence END
 FROM job_assignment_cutover WHERE singleton=1`).Scan(&cutover)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!cutover.Valid || cutover.Int64 < 0 || cutover.Int64 > highWater) {
		return assignmentSchemaInvalid()
	}
	return err
}
