package reviews

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

// EnsureSchema creates the fixed reviews read-model schema during startup.
// Request handlers never perform DDL or compatibility migrations.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	migrations := append(reviewMigrationsThroughV15(), ReviewSizeCompletionSchemaSQL(), ReviewTopologySchemaSQL())
	var priorVersion int
	if err := store.EnsureSchemaWithCompatibility(ctx, "reviews", migrations, func(ctx context.Context, conn *sql.Conn, version int) error {
		priorVersion = version
		if err := reconcileReviewSchemaLineage(ctx, conn, version); err != nil {
			return err
		}
		if version == ReviewTopologySchemaVersion {
			// The stamp proves the objects exist, not that their retained
			// claims agree with the current journal or its readable history.
			return ValidateReviewTopologyHistory(ctx, conn)
		}
		if version == ReviewSizeCompletionSchemaVersion {
			// This predecessor already owns its retained witness. Prove it from
			// canonical history before the topology migration changes the stamp;
			// rebuilding malformed data here would conceal a damaged predecessor.
			if err := ValidateHistoryReferences(ctx, conn); err != nil {
				return err
			}
			return ValidateReviewSizeCompletion(ctx, conn)
		}
		return nil
	}, func(ctx context.Context, conn *sql.Conn) error {
		if err := ensureCurrentReviewIndexes(ctx, conn); err != nil {
			return err
		}
		if priorVersion < ReviewSizeCompletionSchemaVersion {
			if err := backfillReviewSizeCompletion(ctx, conn); err != nil {
				return err
			}
		}
		return backfillReviewTopology(ctx, conn)
	}); err != nil {
		return err
	}
	if err := store.EnsureSchemaWithCompatibility(ctx, ActivityIndexDomain, [][]string{ActivityIndexSchemaSQL()}, checkActivityIndex, backfillActivityIndex); err != nil {
		return err
	}
	if err := store.EnsureSchemaWithCompatibility(ctx, RunOrderBasisDomain, [][]string{RunOrderBasisSchemaSQL()},
		func(ctx context.Context, conn *sql.Conn, version int) error {
			if version > 0 {
				return ValidateRunOrderBasis(ctx, conn)
			}
			return nil
		},
		func(ctx context.Context, conn *sql.Conn) error { return backfillRunOrderBasis(ctx, conn) }); err != nil {
		return err
	}
	if err := store.EnsureSchemaWithCompatibility(ctx, CurrentNonworkerFrontDomain, [][]string{CurrentNonworkerFrontSchemaSQL()},
		checkCurrentNonworkerFront, nil); err != nil {
		return err
	}
	if err := store.EnsureSchema(ctx, "review_retention_indexes", SnapshotReferenceIndexSchemaSQL()); err != nil {
		return err
	}
	if err := store.EnsureSchema(ctx, "review_hosted_request_times", HostedRequestTimeSchemaSQL()); err != nil {
		return err
	}
	if err := ensureQueueWindowCacheSchema(ctx, store); err != nil {
		return err
	}
	if err := ensureExternalHostedIdentitySchema(ctx, store); err != nil {
		return err
	}
	return EnsureNotificationSchema(ctx, store)
}

func reviewMigrationsThroughV15() [][]string {
	return append(reviewSchemaMigrations(), historyMigrationSQL(), CurrentSummarySchemaSQLV8(), CurrentRunOrderSchemaSQL(), pullMetadataMigrationSQL(), attemptReasonMigrationSQL(), channelRunCountsMigrationSQL(), ExternalHostedSchemaSQL(), deliverySelectionMigrationSQL(), completedChannelRunCountsMigrationSQL(), operationalProofMigrationSQL(), findingTextMigrationSQL(), widenPullMetadataMigrationSQL())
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

func reviewSchemaDefinition(body string) string {
	return strings.TrimSuffix(strings.TrimSpace(body), ";")
}

// Versions 10 and 11 were assigned independently by the released main/review
// slices and the integrated development lineage. Recognize their exact physical
// prerequisites before interpreting pending version numbers. Never rewind the
// stamp or rewrite retained review bodies; ordinary migrations converge at 13 and continue from there.
func reconcileReviewSchemaLineage(ctx context.Context, conn *sql.Conn, version int) error {
	if err := ReviewSizeCompletionLayout(ctx, conn, version >= ReviewSizeCompletionSchemaVersion); err != nil {
		return err
	}
	if err := ReviewTopologyLayout(ctx, conn, version >= ReviewTopologySchemaVersion); err != nil {
		return err
	}
	if version < 10 {
		return nil
	}
	incompatible := func() error {
		return core.Fail("schema_incompatible", "The retained reviews schema does not match a supported migration lineage; no migration was applied.", 500)
	}
	definition := func(name, kind string) (string, error) {
		var actualKind, body string
		err := conn.QueryRowContext(ctx, `SELECT type,sql FROM sqlite_schema WHERE name=?`, name).Scan(&actualKind, &body)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if actualKind != kind {
			return "", incompatible()
		}
		return reviewSchemaDefinition(body), nil
	}
	pull, err := definition("review_pull_versions", "table")
	if err != nil {
		return err
	}
	view, err := definition("review_pulls", "view")
	if err != nil {
		return err
	}
	oldPull := pull == reviewSchemaDefinition(HistorySchemaSQLV10()[0]) && view == reviewSchemaDefinition(HistoryReadViewSQLV10()["review_pulls"])
	selectedView := view == reviewSchemaDefinition(HistoryReadViewSQL()["review_pulls"])
	selectedPull := pull == reviewSchemaDefinition(HistorySchemaSQLV14()[0]) && selectedView
	widenedPull := pull == reviewSchemaDefinition(HistorySchemaSQL()[0]) && selectedView
	if !oldPull && !selectedPull && !widenedPull {
		return incompatible()
	}
	table, err := definition("review_hosted_discovery_state", "table")
	if err != nil {
		return err
	}
	index, err := definition("review_run_versions_external_source", "index")
	if err != nil {
		return err
	}
	frontier := table == reviewSchemaDefinition(ExternalHostedSchemaSQL()[0]) && index == reviewSchemaDefinition(ExternalHostedSchemaSQL()[1])
	absentFrontier := table == "" && index == ""
	if !frontier && !absentFrontier {
		return incompatible()
	}
	var repair []string
	switch version {
	case 10:
		if !oldPull {
			return incompatible()
		}
		if absentFrontier {
			repair = ExternalHostedSchemaSQL()
		} // main v10: completed counters, no discovery.
	case 11:
		if !frontier || widenedPull {
			return incompatible()
		}
		if oldPull {
			repair = deliverySelectionMigrationSQL()
		} // review slice v11: discovery, no Delivery.
	case 12, 13, 14, 15, ReviewSizeCompletionSchemaVersion, ReviewTopologySchemaVersion:
		if !frontier || (version >= 15 && !widenedPull) || (version < 15 && !selectedPull) {
			return incompatible()
		}
		type schemaObject struct{ name, kind, expected string }
		var required []schemaObject
		switch version {
		case 12, 13:
			// The next migration reads or replaces the installed finding objects.
			// Classify the exact predecessor before changing its table or view.
			findingTables := HistorySchemaSQLV12()
			findingView := HistoryReadViewSQLV12()["review_findings"]
			if version == 13 {
				findingTables = HistorySchemaSQLV13()
				findingView = HistoryReadViewSQLV13()["review_findings"]
			}
			for _, table := range findingTables {
				if strings.HasPrefix(table, "CREATE TABLE review_finding_versions ") {
					required = append(required, schemaObject{"review_finding_versions", "table", table})
					break
				}
			}
			required = append(required, schemaObject{"review_findings", "view", findingView})
		case 14, 15, ReviewSizeCompletionSchemaVersion, ReviewTopologySchemaVersion:
			required = append(required,
				schemaObject{"review_finding_texts", "table", findingTextTableSQL},
				schemaObject{"review_finding_versions", "table", findingVersionTableSQL},
				schemaObject{"review_findings", "view", HistoryReadViewSQL()["review_findings"]},
			)
		}
		if version >= 13 {
			required = append(required, schemaObject{"review_runs", "view", HistoryReadViewSQL()["review_runs"]})
		}
		for _, object := range required {
			actual, err := definition(object.name, object.kind)
			if err != nil {
				return err
			}
			if actual != reviewSchemaDefinition(object.expected) {
				return incompatible()
			}
		}
	default:
		return incompatible()
	}
	for _, statement := range repair {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// Review identity/history is independent of deliberate Delivery enrollment.
// Existing catalog entries remain selected; first-use worker reports create an
// unselected identity. Selection travels with immutable PR versions.
func deliverySelectionMigrationSQL() []string {
	return []string{
		`ALTER TABLE review_pull_versions ADD COLUMN delivery_selected INTEGER NOT NULL DEFAULT 1 CHECK (delivery_selected IN (0,1))`,
		`DROP VIEW review_pulls`, HistoryReadViewSQL()["review_pulls"],
	}
}

// SnapshotReferenceIndexSchemaSQL returns the canonical retention index DDL
// for startup and backup validation. Both key columns let retention and
// SQLite check a snapshot reference without scanning project history.
// The workspace has at most one row per project and already uses its primary key.
func SnapshotReferenceIndexSchemaSQL() []string {
	return []string{
		`CREATE INDEX review_pull_versions_snapshot ON review_pull_versions(project_id,version_revision)`,
		`CREATE INDEX review_run_versions_snapshot ON review_run_versions(project_id,version_revision)`,
		`CREATE INDEX review_attempt_versions_snapshot ON review_attempt_versions(project_id,version_revision)`,
		`CREATE INDEX review_retired_versions_snapshot ON review_retired_versions(project_id,version_revision)`,
		`CREATE INDEX review_pull_memberships_snapshot_start ON review_pull_memberships(project_id,start_revision)`,
		`CREATE INDEX review_run_memberships_snapshot_start ON review_run_memberships(project_id,start_revision)`,
		`CREATE INDEX review_attempt_memberships_snapshot_start ON review_attempt_memberships(project_id,start_revision)`,
		`CREATE INDEX review_retired_memberships_snapshot_start ON review_retired_memberships(project_id,start_revision)`,
		`CREATE INDEX review_pull_memberships_snapshot_end ON review_pull_memberships(project_id,end_revision)`,
		`CREATE INDEX review_run_memberships_snapshot_end ON review_run_memberships(project_id,end_revision)`,
		`CREATE INDEX review_attempt_memberships_snapshot_end ON review_attempt_memberships(project_id,end_revision)`,
		`CREATE INDEX review_retired_memberships_snapshot_end ON review_retired_memberships(project_id,end_revision)`,
	}
}

// Collect compact authority edges in bounded keyset pages. The temporary
// grouping lives in SQLite, not an archive-sized Go map; a huge single pull
// still never widens an input page or a batch of count publications.
const reviewSizeBackfillPage = 128

func backfillReviewSizeCompletion(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE fcd_review_size_edges (
 project_id TEXT NOT NULL,pull INTEGER NOT NULL,revision INTEGER NOT NULL,owners INTEGER NOT NULL,runs INTEGER NOT NULL,
 PRIMARY KEY(project_id,pull,revision)
) WITHOUT ROWID`); err != nil {
		return err
	}
	for _, runs := range []bool{false, true} {
		if err := stageReviewSizeBackfillEdges(ctx, conn, runs); err != nil {
			return err
		}
	}
	if err := consumeReviewSizeBackfillEdges(ctx, conn); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `DROP TABLE temp.fcd_review_size_edges`)
	return err
}

func stageReviewSizeBackfillEdges(ctx context.Context, conn *sql.Conn, runs bool) error {
	table, id, pull, join, eligible := "review_pull_memberships", "number", "m.number", "", "1"
	if runs {
		table, id, pull = "review_run_memberships", "id", "m.pull_number"
		join = " LEFT JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision,v.pull_number)=(m.project_id,m.id,m.version_revision,m.pull_number)"
		eligible = "v.outcome='completed' AND v.complete=1 AND v.attributable=1"
	}
	order := "project_id," + id + ",start_revision"
	query := `SELECT m.project_id,m.` + id + "," + pull + `,m.start_revision,m.end_revision,
 COALESCE((SELECT CAST(value AS INTEGER) FROM metadata WHERE key='` + core.ReviewHistoryFloorPrefix + `'||m.project_id),1),` + eligible +
		" FROM (SELECT * FROM " + table + " %s ORDER BY " + order + " LIMIT ?) m" + join +
		" ORDER BY m.project_id,m." + id + ",m.start_revision"
	type member struct {
		project            string
		key                any
		pull, start, floor int64
		end                sql.NullInt64
		eligible           sql.NullBool
	}
	var tail member
	advance := `INSERT INTO temp.fcd_review_size_edges VALUES(?,?,?,?,?)
 ON CONFLICT(project_id,pull,revision) DO UPDATE SET owners=owners+excluded.owners,runs=runs+excluded.runs`
	for {
		where := ""
		args := []any{reviewSizeBackfillPage}
		if tail.key != nil {
			where = "WHERE (" + order + ")>(?,?,?)"
			args = []any{tail.project, tail.key, tail.start, reviewSizeBackfillPage}
		}
		rows, err := conn.QueryContext(ctx, strings.Replace(query, "%s", where, 1), args...)
		if err != nil {
			return err
		}
		page := make([]member, 0, reviewSizeBackfillPage)
		for rows.Next() {
			var m member
			if err := rows.Scan(&m.project, &m.key, &m.pull, &m.start, &m.end, &m.floor, &m.eligible); err != nil {
				rows.Close()
				return err
			}
			page = append(page, m)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, m := range page {
			tail = m
			if !m.eligible.Valid {
				return historyInconsistent()
			}
			if !m.eligible.Bool || m.end.Valid && m.end.Int64 <= m.floor {
				continue
			}
			var ownerDelta, runDelta int64
			if runs {
				runDelta = 1
			} else {
				ownerDelta = 1
			}
			if _, err := conn.ExecContext(ctx, advance, m.project, m.pull, max(m.start, m.floor), ownerDelta, runDelta); err != nil {
				return err
			}
			if m.end.Valid {
				if _, err := conn.ExecContext(ctx, advance, m.project, m.pull, m.end.Int64, -ownerDelta, -runDelta); err != nil {
					return err
				}
			}
		}
		if len(page) < reviewSizeBackfillPage {
			return nil
		}
	}
}

func consumeReviewSizeBackfillEdges(ctx context.Context, conn *sql.Conn) error {
	type boundary struct {
		project                      string
		pull, revision, owners, runs int64
	}
	var tail, state boundary
	var start int64
	emit := func(end any) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO review_size_completions VALUES(?,?,?,?,?)`, state.project, state.pull, start, end, state.runs)
		return err
	}
	for {
		rows, err := conn.QueryContext(ctx, `SELECT project_id,pull,revision,owners,runs FROM temp.fcd_review_size_edges
 WHERE (project_id,pull,revision)>(?,?,?) ORDER BY project_id,pull,revision LIMIT ?`,
			tail.project, tail.pull, tail.revision, reviewSizeBackfillPage)
		if err != nil {
			return err
		}
		page := make([]boundary, 0, reviewSizeBackfillPage)
		for rows.Next() {
			var b boundary
			if err := rows.Scan(&b.project, &b.pull, &b.revision, &b.owners, &b.runs); err != nil {
				rows.Close()
				return err
			}
			page = append(page, b)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, b := range page {
			tail = b
			if state.project != b.project || state.pull != b.pull {
				if state.owners == 1 {
					if err := emit(nil); err != nil {
						return err
					}
				}
				state, start = boundary{project: b.project, pull: b.pull}, 0
			}
			owners, runs := state.owners+b.owners, state.runs+b.runs
			if owners < 0 || owners > 1 || runs < 0 || owners == 0 && runs != 0 {
				return historyInconsistent()
			}
			if b.owners == 0 && b.runs == 0 {
				continue // A body/version change without a count or visibility change.
			}
			if state.owners == 1 {
				if err := emit(b.revision); err != nil {
					return err
				}
			}
			state.owners, state.runs, start = owners, runs, b.revision
		}
		if len(page) < reviewSizeBackfillPage {
			break
		}
	}
	if state.owners == 1 {
		return emit(nil)
	}
	return nil
}
