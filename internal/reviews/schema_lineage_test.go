package reviews

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"modernc.org/sqlite"
)

// Build each real predecessor from its migration sequence, not by merely
// changing a current database's version stamp.
func lineageFixture(t *testing.T, lineage string, configureLegacy ...func(*apiFixture)) *apiFixture {
	t.Helper()
	f, _, _, _ := historyMigrationLegacyFixture(t)
	for _, configure := range configureLegacy {
		configure(f)
	}
	migrations := append(reviewSchemaMigrations(), historyMigrationSQL(), CurrentSummarySchemaSQLV8(), CurrentRunOrderSchemaSQL(), pullMetadataMigrationSQL(), attemptReasonMigrationSQL(), channelRunCountsMigrationSQL())
	switch lineage {
	case "main10":
		migrations = append(migrations, completedChannelRunCountsMigrationSQL())
	case "slice11":
		migrations = append(migrations, completedChannelRunCountsMigrationSQL(), ExternalHostedSchemaSQL())
	case "integrated10":
		migrations = append(migrations, ExternalHostedSchemaSQL())
	case "integrated11":
		migrations = append(migrations, ExternalHostedSchemaSQL(), deliverySelectionMigrationSQL())
	case "integrated12", "integrated13", "integrated14":
		migrations = append(migrations, ExternalHostedSchemaSQL(), deliverySelectionMigrationSQL(), completedChannelRunCountsMigrationSQL())
		if lineage != "integrated12" {
			migrations = append(migrations, operationalProofMigrationSQL())
		}
		if lineage == "integrated14" {
			migrations = append(migrations, findingTextMigrationSQL())
		}
	default:
		t.Fatal("unknown fixture lineage")
	}
	if err := f.store.EnsureSchemaWithBackfill(t.Context(), "reviews", migrations, backfillCurrentReviewIndexes); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestReviewSchemaLineagesConvergeWithoutChangingRetainedData(t *testing.T) {
	for _, lineage := range []string{"main10", "slice11", "integrated10", "integrated11", "integrated12", "integrated13", "integrated14"} {
		t.Run(lineage, func(t *testing.T) {
			f := lineageFixture(t, lineage)
			const selectedQuery = `SELECT json_group_array(json_array(project_id,number,version_revision)) FROM (SELECT project_id,number,version_revision FROM review_pull_versions WHERE delivery_selected=0 ORDER BY project_id,number,version_revision)`
			const frontierQuery = `SELECT json_group_array(json_array(project_id,repository_id,pull_number,cutoff_at,initialized_at)) FROM (SELECT * FROM review_hosted_discovery_state ORDER BY project_id,repository_id,pull_number)`
			wantUnselected, wantFrontiers := "[]", "[]"
			if lineage == "integrated11" || lineage == "integrated12" || lineage == "integrated13" || lineage == "integrated14" {
				if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET delivery_selected=0 WHERE rowid=(SELECT min(rowid) FROM review_pull_versions)`); err != nil {
					t.Fatal(err)
				}
				if err := f.store.DB().QueryRow(selectedQuery).Scan(&wantUnselected); err != nil || wantUnselected == "[]" {
					t.Fatal("Delivery fixture did not retain the unselected identity", err)
				}
			}
			if lineage != "main10" {
				if _, err := f.store.DB().Exec(`INSERT INTO review_hosted_discovery_state VALUES(?,701,7,'2026-01-01T00:00:00Z','2026-01-02T00:00:00Z')`, f.project); err != nil {
					t.Fatal(err)
				}
				if err := f.store.DB().QueryRow(frontierQuery).Scan(&wantFrontiers); err != nil || wantFrontiers == "[]" {
					t.Fatal("Hosted fixture did not retain its frontier", err)
				}
			}
			if lineage == "integrated14" {
				if err := f.store.EnsureSchemaWithCompatibility(t.Context(), ActivityIndexDomain, [][]string{ActivityIndexSchemaSQL()}, checkActivityIndex, backfillActivityIndex); err != nil {
					t.Fatal(err)
				}
				if err := EnsureNotificationSchema(t.Context(), f.store); err != nil {
					t.Fatal(err)
				}
				if err := f.store.EnsureSchema(t.Context(), "review_retention_indexes", SnapshotReferenceIndexSchemaSQL()); err != nil {
					t.Fatal(err)
				}
				if err := f.store.EnsureSchema(t.Context(), "review_hosted_request_times", HostedRequestTimeSchemaSQL()); err != nil {
					t.Fatal(err)
				}
			}
			var metadataBefore string
			const metadataQuery = `SELECT group_concat(hex(metadata_json),'|') FROM (SELECT metadata_json FROM review_pull_versions ORDER BY project_id,number,version_revision)`
			if err := f.store.DB().QueryRow(metadataQuery).Scan(&metadataBefore); err != nil {
				t.Fatal(err)
			}
			currentDigest := historyMigrationDatabaseDigest(t, f)
			before := metadataLegacyRows(t, f)
			if err := EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal(err)
			}
			if lineage == "integrated14" && currentDigest != historyMigrationDatabaseDigest(t, f) {
				t.Fatal("startup after all current migrations was not an exact no-op")
			}
			if after := metadataLegacyRows(t, f); !reflect.DeepEqual(before, after) {
				t.Fatal("retained data changed")
			}
			var metadataAfter string
			if err := f.store.DB().QueryRow(metadataQuery).Scan(&metadataAfter); err != nil || metadataAfter != metadataBefore {
				t.Fatal("retained metadata bodies changed", err)
			}
			var version string
			if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version != "14" {
				t.Fatal(version, err)
			}
			if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_hosted_request_times'`).Scan(&version); err != nil || version != "1" {
				t.Fatal("request-time schema was not installed", version, err)
			}
			var selected, frontiers string
			if err := f.store.DB().QueryRow(selectedQuery).Scan(&selected); err != nil || selected != wantUnselected {
				t.Fatal("Delivery prerequisite missing or existing identity selection changed", selected, wantUnselected, err)
			}
			if err := f.store.DB().QueryRow(frontierQuery).Scan(&frontiers); err != nil || frontiers != wantFrontiers {
				t.Fatal("discovery frontier changed", frontiers, wantFrontiers, err)
			}
			for _, validate := range []func(context.Context, HistoryQuery) error{ValidateHistoryReferences, ValidateCurrentSummaries, ValidateCurrentRunOrder, ValidateExternalHostedFrontiers} {
				if err := validate(t.Context(), f.store.DB()); err != nil {
					t.Fatal(err)
				}
			}
			digest := historyMigrationDatabaseDigest(t, f)
			if err := EnsureSchema(t.Context(), f.store); err != nil || historyMigrationDatabaseDigest(t, f) != digest {
				t.Fatal("repeat startup changed current data", err)
			}
		})
	}
}

var lineageFaultRegister sync.Once
var lineageFaultReached atomic.Bool

func TestReviewSchemaLineageRepairRollsBackWithPendingMigration(t *testing.T) {
	lineageFaultRegister.Do(func() {
		sqlite.MustRegisterScalarFunction("test_lineage_count_fault", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			lineageFaultReached.Store(true)
			return nil, nil
		})
	})
	for _, lineage := range []string{"main10", "slice11"} {
		t.Run(lineage, func(t *testing.T) {
			f := lineageFixture(t, lineage)
			if _, err := f.store.DB().Exec(`CREATE TRIGGER refuse_lineage_count_update BEFORE UPDATE ON review_current_totals BEGIN SELECT test_lineage_count_fault(); SELECT RAISE(ABORT,'fixture count migration failure'); END`); err != nil {
				t.Fatal(err)
			}
			before := historyMigrationDatabaseDigest(t, f)
			lineageFaultReached.Store(false)
			if err := EnsureSchema(t.Context(), f.store); err == nil || !lineageFaultReached.Load() {
				t.Fatal("pending migration did not reach injected failure", err)
			}
			if historyMigrationDatabaseDigest(t, f) != before {
				t.Fatal("compatibility repair or version metadata escaped rollback")
			}
		})
	}
}

func TestReviewSchemaLineageUnknownShapesRefuseWithoutWrites(t *testing.T) {
	cases := []struct{ name, lineage, sql string }{
		{"partial-discovery", "integrated10", `DROP INDEX review_run_versions_external_source`},
		{"missing-discovery", "slice11", `DROP INDEX review_run_versions_external_source; DROP TABLE review_hosted_discovery_state`},
		{"changed-discovery", "integrated11", `DROP INDEX review_run_versions_external_source; CREATE INDEX review_run_versions_external_source ON review_run_versions(project_id,head_sha)`},
		{"changed-view", "main10", `DROP VIEW review_pulls; CREATE VIEW review_pulls AS SELECT 1 AS invalid`},
		{"current-missing-discovery", "integrated12", `DROP INDEX review_run_versions_external_source`},
		{"current-stamp-without-finding-text-split", "integrated13", `UPDATE metadata SET value='14' WHERE key='schema:reviews'`},
		{"current-missing-run-view", "integrated14", `DROP VIEW review_runs`},
		{"current-run-view-drift", "integrated14", `DROP VIEW review_runs; CREATE VIEW review_runs AS SELECT 1 AS invalid`},
		{"v13-stamp-without-operational-proof", "integrated12", `UPDATE metadata SET value='13' WHERE key='schema:reviews'`},
		{"v13-noncanonical-finding-view", "integrated13", `DROP VIEW review_findings; CREATE VIEW review_findings AS SELECT 1 AS invalid`},
		{"current-finding-view-drift", "integrated14", `DROP VIEW review_findings; CREATE VIEW review_findings AS SELECT 1 AS invalid`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := lineageFixture(t, tc.lineage)
			if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error { _, err := tx.ExecContext(ctx, tc.sql); return err }); err != nil {
				t.Fatal(err)
			}
			before := historyMigrationDatabaseDigest(t, f)
			err := EnsureSchema(t.Context(), f.store)
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "schema_incompatible" {
				t.Fatal("unknown lineage accepted or misclassified", err)
			}
			if historyMigrationDatabaseDigest(t, f) != before {
				t.Fatal("refusal changed database")
			}
		})
	}
	t.Run("current-missing-Delivery", func(t *testing.T) {
		f := lineageFixture(t, "integrated12")
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			for _, q := range []string{`DROP VIEW review_pulls`, `ALTER TABLE review_pull_versions DROP COLUMN delivery_selected`, HistoryReadViewSQLV10()["review_pulls"]} {
				if _, err := tx.ExecContext(ctx, q); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		before := historyMigrationDatabaseDigest(t, f)
		if err := EnsureSchema(t.Context(), f.store); err == nil || historyMigrationDatabaseDigest(t, f) != before {
			t.Fatal("current schema guessed/repaired as an old lineage", err)
		}
	})
}

func TestReviewSchemaLineageUpgradesOriginalCompletedOnlyCounters(t *testing.T) {
	for _, lineage := range []string{"main10", "slice11"} {
		t.Run(lineage, func(t *testing.T) {
			f := lineageFixture(t, lineage, func(f *apiFixture) {
				// One legitimate failed run in the current snapshot, retained
				// alongside a completed run on the other pull.
				if _, err := f.store.DB().Exec(`UPDATE review_runs SET outcome='failed',complete=0 WHERE project_id=? AND snapshot_id='legacy-nine' AND pull_number=8`, f.project); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.DB().Exec(`UPDATE review_pulls SET recent_runs_json=json_set(recent_runs_json,'$[0].outcome','failed','$[0].complete',json('false')) WHERE project_id=? AND snapshot_id='legacy-nine' AND number=8`, f.project); err != nil {
					t.Fatal(err)
				}
			})
			pullCounts := func() (runs, completed int64) {
				t.Helper()
				if err := f.store.DB().QueryRow(`SELECT run_count,cli_run_count FROM review_current_totals WHERE project_id=? AND pull_number=8`, f.project).Scan(&runs, &completed); err != nil {
					t.Fatal(err)
				}
				return
			}
			if runs, completed := pullCounts(); runs != 1 || completed != 0 {
				t.Fatal("legacy migration did not produce original completed-only counters", runs, completed)
			}
			digest := historyMigrationDatabaseDigest(t, f)
			if err := ValidateCurrentSummaries(t.Context(), f.store.DB()); err != nil || historyMigrationDatabaseDigest(t, f) != digest {
				t.Fatal("read-only validation rejected or changed original completed-only lineage", err)
			}
			before := metadataLegacyRows(t, f)
			if err := EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("startup rejected original completed-only lineage", err)
			}
			if err := ValidateCurrentSummaries(t.Context(), f.store.DB()); err != nil {
				t.Fatal(err)
			}
			if runs, completed := pullCounts(); runs != 1 || completed != 0 || !reflect.DeepEqual(before, metadataLegacyRows(t, f)) {
				t.Fatal("completed-only upgrade changed original history or counters", runs, completed)
			}
		})
	}
}

func TestLegacyVisiblePullsAcceptOrderOnlyEditAfterUpgrade(t *testing.T) {
	f := lineageFixture(t, "main10")
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	current := func() []int64 {
		t.Helper()
		rows, err := f.store.DB().Query(`SELECT p.number FROM review_pulls p
JOIN review_workspace w USING (project_id,snapshot_id)
WHERE p.project_id=? AND p.delivery_selected=1 ORDER BY p.position`, f.project)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := []int64{}
		for rows.Next() {
			var n int64
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	original := current()
	if len(original) != 2 {
		t.Fatal("wrong predecessor fixture", original)
	}
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT revision FROM review_workspace WHERE project_id=?`, f.project).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	wanted := []int64{original[1], original[0]}
	edit := queueEditRequest(revision, nil, nil)
	edit.Order = wanted
	if w := queueEditHTTP(f, edit, "legacy-order-without-reenrollment"); w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	if got := current(); !reflect.DeepEqual(got, wanted) {
		t.Fatal(got, wanted)
	}
}
