package reviews

import (
	"context"
	"database/sql"
	"errors"

	"github.com/benhook1013/FireController/internal/core"
)

// EnsureSchema creates the fixed reviews read-model schema during startup.
// Request handlers never perform DDL or compatibility migrations.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	migrations := append(reviewSchemaMigrations(), historyMigrationSQL(), CurrentSummarySchemaSQLV8(), CurrentRunOrderSchemaSQL(), pullMetadataMigrationSQL(), attemptReasonMigrationSQL(), channelRunCountsMigrationSQL(), ExternalHostedSchemaSQL(), deliverySelectionMigrationSQL(), completedChannelRunCountsMigrationSQL(), operationalProofMigrationSQL(), findingTextMigrationSQL(), widenPullMetadataMigrationSQL())
	if err := store.EnsureSchemaWithCompatibility(ctx, "reviews", migrations, reconcileReviewSchemaLineage, ensureCurrentReviewIndexes); err != nil {
		return err
	}
	if err := store.EnsureSchemaWithCompatibility(ctx, ActivityIndexDomain, [][]string{ActivityIndexSchemaSQL()}, checkActivityIndex, backfillActivityIndex); err != nil {
		return err
	}
	if err := store.EnsureSchema(ctx, "review_retention_indexes", SnapshotReferenceIndexSchemaSQL()); err != nil {
		return err
	}
	if err := store.EnsureSchema(ctx, "review_hosted_request_times", HostedRequestTimeSchemaSQL()); err != nil {
		return err
	}
	return EnsureNotificationSchema(ctx, store)
}

// ensureCurrentReviewIndexes runs after pending DDL, in the same exclusive
// transaction. A schema-only upgrade need not rewrite already-correct caches,
// but the version stamp alone proves neither their integrity nor authority.
func ensureCurrentReviewIndexes(ctx context.Context, conn *sql.Conn) error {
	if err := ValidateHistoryReferences(ctx, conn); err != nil {
		return err
	}
	// Validators compare all current values with retained authority. Check
	// orphan rows and SQLite storage classes first: an orphan can be invisible
	// to those joins, and a malformed cache value must be rebuilt, not mistaken
	// for a failed SQL read. No retained body or current reference is repaired.
	for _, query := range []string{
		`SELECT EXISTS(SELECT 1 FROM review_current_totals t LEFT JOIN review_current_pulls p ON p.project_id=t.project_id AND p.number=t.pull_number
 WHERE p.project_id IS NULL OR typeof(t.project_id)!='text' OR typeof(t.pull_number)!='integer'
 OR typeof(t.run_count)!='integer' OR typeof(t.attempt_count)!='integer' OR typeof(t.incomplete_run_count)!='integer'
 OR typeof(t.hosted_run_count)!='integer' OR typeof(t.cli_run_count)!='integer' OR typeof(t.subagent_run_count)!='integer' OR typeof(t.manual_run_count)!='integer')`,
		`SELECT EXISTS(SELECT 1 FROM review_current_attempt_order o LEFT JOIN review_current_attempts c ON c.project_id=o.project_id AND c.source=o.source AND c.source_attempt_id=o.source_attempt_id
 WHERE c.project_id IS NULL OR typeof(o.project_id)!='text' OR typeof(o.source)!='text' OR typeof(o.source_attempt_id)!='text'
 OR typeof(o.pull_number)!='integer' OR typeof(o.channel)!='text' OR typeof(o.sort_key)!='text' OR typeof(o.position)!='integer')`,
		`SELECT EXISTS(SELECT 1 FROM review_current_run_order o LEFT JOIN review_current_runs c ON c.project_id=o.project_id AND c.id=o.id
 WHERE c.project_id IS NULL OR typeof(o.project_id)!='text' OR typeof(o.id)!='text' OR typeof(o.pull_number)!='integer'
 OR typeof(o.channel)!='text' OR typeof(o.outcome)!='text' OR typeof(o.finalized)!='integer' OR typeof(o.run_order)!='integer')`,
	} {
		var damaged bool
		if err := conn.QueryRowContext(ctx, query).Scan(&damaged); err != nil {
			return err
		}
		if damaged {
			return backfillCurrentReviewIndexes(ctx, conn)
		}
	}
	for _, validate := range []func(context.Context, HistoryQuery) error{ValidateCurrentSummaries, ValidateCurrentRunOrder} {
		if err := validate(ctx, conn); err != nil {
			var inconsistent *core.Error
			if !errors.As(err, &inconsistent) || inconsistent.Code != "storage_unavailable" {
				return err
			}
			// Only an integrity refusal can request repair. SQL failures and
			// context cancellation do not become a successful cache rebuild.
			return backfillCurrentReviewIndexes(ctx, conn)
		}
	}
	return nil
}

func reviewSchemaMigrations() [][]string {
	return [][]string{{
		`CREATE TABLE IF NOT EXISTS review_snapshots (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 snapshot_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 repository_id INTEGER NOT NULL CHECK (repository_id > 0),
 source TEXT NOT NULL,
 observed_at TEXT NOT NULL,
 recorded_at TEXT NOT NULL,
 payload_sha256 TEXT NOT NULL,
 PRIMARY KEY (project_id, snapshot_id),
 UNIQUE (project_id, revision)
);`,
		`CREATE TABLE IF NOT EXISTS review_workspace (
 project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 snapshot_id TEXT NOT NULL,
 FOREIGN KEY (project_id, snapshot_id) REFERENCES review_snapshots(project_id, snapshot_id)
);`,
		`CREATE TABLE IF NOT EXISTS review_pulls (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 position INTEGER NOT NULL CHECK (position >= 0),
 number INTEGER NOT NULL CHECK (number > 0 AND number <= 2147483647),
 title TEXT NOT NULL,
 state TEXT NOT NULL,
 head_sha TEXT NOT NULL,
 base_ref TEXT NOT NULL,
 base_sha TEXT NOT NULL,
 ci_state TEXT NOT NULL,
 mergeability TEXT NOT NULL,
 complete INTEGER NOT NULL CHECK (complete IN (0,1)),
 run_count INTEGER NOT NULL CHECK (run_count >= 0),
 attempt_count INTEGER NOT NULL CHECK (attempt_count >= 0),
 recent_runs_json TEXT NOT NULL,
 latest_attempts_json TEXT NOT NULL,
 PRIMARY KEY (project_id, snapshot_id, number),
 UNIQUE (project_id, snapshot_id, position),
 FOREIGN KEY (project_id, snapshot_id) REFERENCES review_snapshots(project_id, snapshot_id) ON DELETE CASCADE
);`,
		`CREATE INDEX IF NOT EXISTS review_pulls_snapshot_position
 ON review_pulls(project_id, snapshot_id, position);`,
		`CREATE TABLE IF NOT EXISTS review_runs (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL,
 run_order INTEGER NOT NULL CHECK (run_order >= 0),
 id TEXT NOT NULL,
 source TEXT NOT NULL,
 source_run_id TEXT NOT NULL,
 channel TEXT NOT NULL,
 head_sha TEXT NOT NULL,
 reviewer TEXT NOT NULL,
 scope TEXT NOT NULL,
 outcome TEXT NOT NULL,
 attributable INTEGER NOT NULL CHECK (attributable IN (0,1)),
 complete INTEGER NOT NULL CHECK (complete IN (0,1)),
 started_at TEXT NOT NULL,
 finished_at TEXT NOT NULL,
 found INTEGER NOT NULL CHECK (found >= 0),
 accepted INTEGER NOT NULL CHECK (accepted >= 0),
 routed INTEGER NOT NULL CHECK (routed >= 0),
 finalized INTEGER NOT NULL CHECK (finalized IN (0,1)),
 fixed INTEGER NOT NULL CHECK (fixed >= 0),
	coverage_limits_json TEXT NOT NULL,
 PRIMARY KEY (project_id, snapshot_id, pull_number, id),
 UNIQUE (project_id, snapshot_id, pull_number, run_order),
 UNIQUE (project_id, snapshot_id, source, source_run_id),
 FOREIGN KEY (project_id, snapshot_id, pull_number)
  REFERENCES review_pulls(project_id, snapshot_id, number) ON DELETE CASCADE
);`,
		`CREATE INDEX IF NOT EXISTS review_runs_project_source_id
 ON review_runs(project_id, source, source_run_id, finalized);`,
		`CREATE INDEX IF NOT EXISTS review_runs_snapshot_pull_order
 ON review_runs(project_id, snapshot_id, pull_number, run_order DESC);`,
		`CREATE TABLE IF NOT EXISTS review_findings (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL,
 run_id TEXT NOT NULL,
 position INTEGER NOT NULL CHECK (position >= 0),
 source_finding_id TEXT NOT NULL,
 title TEXT NOT NULL,
 detail TEXT NOT NULL,
 severity TEXT NOT NULL,
 disposition TEXT NOT NULL,
 decision_reason TEXT NOT NULL,
 actor TEXT NOT NULL,
 decided_at TEXT NOT NULL,
 fix_sha TEXT NOT NULL,
 proof_note TEXT NOT NULL,
 resolved_at TEXT NOT NULL,
 PRIMARY KEY (project_id, snapshot_id, pull_number, run_id, source_finding_id),
 UNIQUE (project_id, snapshot_id, pull_number, run_id, position),
 FOREIGN KEY (project_id, snapshot_id, pull_number, run_id)
  REFERENCES review_runs(project_id, snapshot_id, pull_number, id) ON DELETE CASCADE
);`,
		`CREATE INDEX IF NOT EXISTS review_findings_run_position
 ON review_findings(project_id, snapshot_id, pull_number, run_id, position);`,
		`CREATE TABLE IF NOT EXISTS review_attempts (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL,
 position INTEGER NOT NULL CHECK (position >= 0),
 source TEXT NOT NULL,
 source_attempt_id TEXT NOT NULL,
 channel TEXT NOT NULL,
 head_sha TEXT NOT NULL,
 state TEXT NOT NULL,
 started_at TEXT NOT NULL,
 finished_at TEXT NOT NULL,
 duration_seconds INTEGER CHECK (duration_seconds IS NULL OR duration_seconds >= 0),
 source_run_id TEXT NOT NULL,
 trigger_id TEXT NOT NULL,
 provider_review_id TEXT NOT NULL,
 PRIMARY KEY (project_id, snapshot_id, source, source_attempt_id),
 UNIQUE (project_id, snapshot_id, pull_number, position),
 FOREIGN KEY (project_id, snapshot_id, pull_number)
  REFERENCES review_pulls(project_id, snapshot_id, number) ON DELETE CASCADE
);`,
		`CREATE INDEX IF NOT EXISTS review_attempts_snapshot_pull_position
 ON review_attempts(project_id, snapshot_id, pull_number, position);`,
		`CREATE TABLE IF NOT EXISTS review_retired_pulls (
 project_id TEXT NOT NULL,
 snapshot_id TEXT NOT NULL,
 position INTEGER NOT NULL CHECK (position >= 0),
 number INTEGER NOT NULL CHECK (number > 0 AND number <= 2147483647),
 reason TEXT NOT NULL CHECK (reason IN ('superseded','defunct')),
 PRIMARY KEY (project_id, snapshot_id, number),
 UNIQUE (project_id, snapshot_id, position),
 FOREIGN KEY (project_id, snapshot_id) REFERENCES review_snapshots(project_id, snapshot_id) ON DELETE CASCADE
);`,
	}, {
		`ALTER TABLE review_runs ADD COLUMN snapshot_revision INTEGER NOT NULL DEFAULT 0`,
		`UPDATE review_runs SET snapshot_revision=(SELECT revision FROM review_snapshots s WHERE s.project_id=review_runs.project_id AND s.snapshot_id=review_runs.snapshot_id)`,
		`DROP INDEX review_runs_project_source_id`,
		`CREATE INDEX review_runs_project_source_id ON review_runs(project_id,source,source_run_id,finalized,snapshot_revision DESC)`,
		`CREATE TRIGGER review_runs_snapshot_revision_insert BEFORE INSERT ON review_runs WHEN NEW.snapshot_revision IS NOT (SELECT revision FROM review_snapshots WHERE project_id=NEW.project_id AND snapshot_id=NEW.snapshot_id) BEGIN SELECT RAISE(ABORT,'invalid review snapshot revision'); END`,
		`CREATE TRIGGER review_runs_snapshot_revision_update BEFORE UPDATE OF project_id,snapshot_id,snapshot_revision ON review_runs WHEN NEW.snapshot_revision IS NOT (SELECT revision FROM review_snapshots WHERE project_id=NEW.project_id AND snapshot_id=NEW.snapshot_id) BEGIN SELECT RAISE(ABORT,'invalid review snapshot revision'); END`,
	}, {
		`ALTER TABLE review_findings ADD COLUMN route_json TEXT NOT NULL DEFAULT 'null'`,
	}}
}

func deliverySelectionMigrationSQL() []string {
	return []string{
		`ALTER TABLE review_pull_versions ADD COLUMN delivery_selected INTEGER NOT NULL DEFAULT 1 CHECK (delivery_selected IN (0,1))`,
		`DROP VIEW review_pulls`, HistoryReadViewSQL()["review_pulls"],
	}
}
