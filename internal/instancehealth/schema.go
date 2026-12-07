// Package instancehealth records instance-level problems (backups, restarts,
// stuck review operations, disk, memory and restore proof), tells the
// configured operator workers through the Controller inbox and pushes critical
// issues to a private ntfy topic. The issue table records only that a problem
// is open and who was told; the facts stay in their own stores.
package instancehealth

import (
	"context"

	"github.com/benhook1013/FireController/internal/core"
)

const Domain = "instance_health"

const issuesV1TableSQL = `CREATE TABLE instance_health_issues (id TEXT PRIMARY KEY,kind TEXT NOT NULL CHECK(kind IN ('backup_local','backup_offsite','unclean_restart','stuck_review_operation','disk_low','memory_high','restore_proof')),subject TEXT NOT NULL CHECK(length(CAST(subject AS BLOB))<=160),severity TEXT NOT NULL CHECK(severity IN ('warning','critical')),state TEXT NOT NULL CHECK(state IN ('open','resolved')),first_seen_at TEXT NOT NULL,last_seen_at TEXT NOT NULL,occurrences INTEGER NOT NULL CHECK(occurrences>=1),detail TEXT NOT NULL CHECK(length(CAST(detail AS BLOB))<=400),resolved_at TEXT NOT NULL,resolution_note TEXT NOT NULL CHECK(length(CAST(resolution_note AS BLOB))<=400),notified_at TEXT NOT NULL,reminders INTEGER NOT NULL CHECK(reminders BETWEEN 0 AND 3),last_reminder_at TEXT NOT NULL,last_push_at TEXT NOT NULL,clear_pushed_at TEXT NOT NULL,CHECK((state='open')=(resolved_at='')))`

// issuesV2TableSQL adds the worker-reported wake kinds (version two).
const issuesV2TableSQL = `CREATE TABLE instance_health_issues (id TEXT PRIMARY KEY,kind TEXT NOT NULL CHECK(kind IN ('backup_local','backup_offsite','unclean_restart','stuck_review_operation','disk_low','memory_high','restore_proof','wake_failed','wake_stuck')),subject TEXT NOT NULL CHECK(length(CAST(subject AS BLOB))<=160),severity TEXT NOT NULL CHECK(severity IN ('warning','critical')),state TEXT NOT NULL CHECK(state IN ('open','resolved')),first_seen_at TEXT NOT NULL,last_seen_at TEXT NOT NULL,occurrences INTEGER NOT NULL CHECK(occurrences>=1),detail TEXT NOT NULL CHECK(length(CAST(detail AS BLOB))<=400),resolved_at TEXT NOT NULL,resolution_note TEXT NOT NULL CHECK(length(CAST(resolution_note AS BLOB))<=400),notified_at TEXT NOT NULL,reminders INTEGER NOT NULL CHECK(reminders BETWEEN 0 AND 3),last_reminder_at TEXT NOT NULL,last_push_at TEXT NOT NULL,clear_pushed_at TEXT NOT NULL,CHECK((state='open')=(resolved_at='')))`

// issuesTableSQL adds controller_fault, which any project reports to the
// instance operators (version three).
const issuesTableSQL = `CREATE TABLE instance_health_issues (id TEXT PRIMARY KEY,kind TEXT NOT NULL CHECK(kind IN ('backup_local','backup_offsite','unclean_restart','stuck_review_operation','disk_low','memory_high','restore_proof','wake_failed','wake_stuck','controller_fault')),subject TEXT NOT NULL CHECK(length(CAST(subject AS BLOB))<=160),severity TEXT NOT NULL CHECK(severity IN ('warning','critical')),state TEXT NOT NULL CHECK(state IN ('open','resolved')),first_seen_at TEXT NOT NULL,last_seen_at TEXT NOT NULL,occurrences INTEGER NOT NULL CHECK(occurrences>=1),detail TEXT NOT NULL CHECK(length(CAST(detail AS BLOB))<=400),resolved_at TEXT NOT NULL,resolution_note TEXT NOT NULL CHECK(length(CAST(resolution_note AS BLOB))<=400),notified_at TEXT NOT NULL,reminders INTEGER NOT NULL CHECK(reminders BETWEEN 0 AND 3),last_reminder_at TEXT NOT NULL,last_push_at TEXT NOT NULL,clear_pushed_at TEXT NOT NULL,CHECK((state='open')=(resolved_at='')))`

var issueIndexSQL = []string{
	`CREATE UNIQUE INDEX instance_health_issues_open ON instance_health_issues(kind,subject) WHERE state='open'`,
	`CREATE INDEX instance_health_issues_recent ON instance_health_issues(state,last_seen_at)`,
}

// SchemaSQL is the canonical physical schema for a version, also used by
// backup inspection to validate the layout.
func SchemaSQL(version int) []string {
	table := issuesTableSQL
	switch {
	case version < 2:
		table = issuesV1TableSQL
	case version < 3:
		table = issuesV2TableSQL
	}
	return append(append([]string{table}, issueIndexSQL...),
		`CREATE TABLE instance_health_settings (id INTEGER PRIMARY KEY CHECK(id=1),operations_home_project_id TEXT NOT NULL REFERENCES projects(id),actor_id TEXT NOT NULL,updated_at TEXT NOT NULL)`,
		`CREATE TABLE instance_operators (project_id TEXT NOT NULL,worker_id TEXT NOT NULL,PRIMARY KEY(project_id,worker_id),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`,
		`CREATE TABLE instance_boots (id TEXT PRIMARY KEY,instance_id TEXT NOT NULL,started_at TEXT NOT NULL,clean_shutdown INTEGER NOT NULL CHECK(clean_shutdown IN (0,1)),stopped_at TEXT NOT NULL)`,
		`CREATE INDEX instance_boots_started ON instance_boots(started_at)`,
	)
}

// issuesRebuildSQL copies issues through a scratch table so the rebuilt
// table keeps its canonical definition text.
func issuesRebuildSQL() []string {
	return append([]string{
		`CREATE TEMP TABLE instance_health_issues_previous AS SELECT * FROM instance_health_issues`,
		`DROP TABLE instance_health_issues`,
		issuesTableSQL,
		`INSERT INTO instance_health_issues SELECT * FROM instance_health_issues_previous`,
		`DROP TABLE instance_health_issues_previous`,
	}, issueIndexSQL...)
}

func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, Domain, SchemaSQL(1), issuesRebuildSQL(), issuesRebuildSQL())
}
