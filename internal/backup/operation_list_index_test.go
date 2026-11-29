package backup

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/reviewexec"
)

func TestOperationListIndexBackupVersionsRemainReadOnly(t *testing.T) {
	for _, version := range []string{"1", "2", "3", "4"} {
		t.Run(version, func(t *testing.T) {
			store, dir := historyInventoryFixture(t)
			if err := reviewexec.EnsureSchema(t.Context(), store); err != nil {
				t.Fatal(err)
			}
			if version != "4" {
				if _, err := store.DB().Exec(`DROP INDEX review_operations_draft_probe; UPDATE metadata SET value=? WHERE key='schema:review_execution_indexes'`, version); err != nil {
					t.Fatal(err)
				}
			}
			if version == "1" || version == "2" {
				for _, index := range []string{"review_waits_live_retry", "review_transitions_exhaustion_time", "review_transitions_exhaustion_attempt"} {
					if _, err := store.DB().Exec("DROP INDEX " + index); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := store.DB().Exec(`UPDATE metadata SET value=? WHERE key='schema:review_execution_indexes'`, version); err != nil {
					t.Fatal(err)
				}
			}
			if version == "1" {
				if err := store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `DROP INDEX review_operations_listing`); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `UPDATE metadata SET value='1' WHERE key='schema:review_execution_indexes'`)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			before := backupRows(t, store.DB())
			bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, backupRows(t, store.DB())) {
				t.Fatal("backup validation changed source")
			}
			var retained string
			if err := store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_execution_indexes'`).Scan(&retained); err != nil || retained != version {
				t.Fatal("backup inspection migrated source", retained, err)
			}
		})
	}
}

func TestExecutionIndexVersionsRequireWaitSchemaClassification(t *testing.T) {
	for _, version := range []string{"3", "4"} {
		t.Run(version, func(t *testing.T) {
			store, _ := historyInventoryFixture(t)
			if err := reviewexec.EnsureSchema(t.Context(), store); err != nil {
				t.Fatal(err)
			}
			// Remove the v9-only wait table rather than merely rewinding its marker.
			if _, err := store.DB().Exec(`DROP TABLE review_operation_waits; DROP INDEX review_operations_draft_probe; UPDATE metadata SET value='8' WHERE key='schema:review_execution'; UPDATE metadata SET value='2' WHERE key='schema:review_execution_indexes'`); err != nil {
				t.Fatal(err)
			}
			if _, err := validateSchema(t.Context(), store.DB(), false); err != nil {
				t.Fatal("v8 baseline", err)
			}
			if _, err := store.DB().Exec(`UPDATE metadata SET value=? WHERE key='schema:review_execution_indexes'`, version); err != nil {
				t.Fatal(err)
			}
			if version == "4" {
				if _, err := store.DB().Exec(`CREATE INDEX review_operations_draft_probe ON review_operations(id) WHERE state='queued' AND channel='cli' AND reason='cli_draft_wait'`); err != nil {
					t.Fatal(err)
				}
			}
			_, err := validateSchema(t.Context(), store.DB(), false)
			backupCode(t, err, "backup_invalid")
		})
	}
}

func TestDraftProbeIndexBackupRejectsMissingOrChangedSchema(t *testing.T) {
	for _, mutation := range []string{
		`DROP INDEX review_operations_draft_probe`,
		`DROP INDEX review_operations_draft_probe; CREATE INDEX review_operations_draft_probe ON review_operations(id) WHERE state='queued' AND channel='hosted' AND reason='cli_draft_wait'`,
		`UPDATE metadata SET value='5' WHERE key='schema:review_execution_indexes'`,
		`UPDATE metadata SET value='1' WHERE key='schema:review_execution_indexes'`,
		`UPDATE metadata SET value='2' WHERE key='schema:review_execution_indexes'`,
		`UPDATE metadata SET value='3' WHERE key='schema:review_execution_indexes'`,
	} {
		t.Run(mutation, func(t *testing.T) {
			store, _ := historyInventoryFixture(t)
			if err := reviewexec.EnsureSchema(t.Context(), store); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB().Exec(mutation); err != nil {
				t.Fatal(err)
			}
			before := backupRows(t, store.DB())
			_, err := validateSchema(t.Context(), store.DB(), false)
			backupCode(t, err, "backup_invalid")
			if !reflect.DeepEqual(before, backupRows(t, store.DB())) {
				t.Fatal("backup validation changed source")
			}
		})
	}
}

func TestReviewEventResourceIndexMigrationPreservesOrdinaryJournal(t *testing.T) {
	ctx := t.Context()
	f := newRestoreFixture(t)
	if _, err := f.store.DB().Exec(`DROP INDEX review_event_resource;
	  DELETE FROM metadata WHERE key='schema:review_event_indexes'`); err != nil {
		t.Fatal(err)
	}
	const journal = `SELECT * FROM events ORDER BY sequence`
	before := restoreRows(t, f.store.DB(), journal)
	if len(before) == 0 {
		t.Fatal("ordinary predecessor retained no journal")
	}
	old := restoreBundle(t, f)
	if _, err := Inspect(ctx, old.Path); err != nil {
		t.Fatal("valid predecessor no longer inspectable", err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-predecessor")
	if _, err := Restore(ctx, old.Path, destination); err != nil {
		t.Fatal("valid predecessor no longer restorable", err)
	}
	db, err := openSnapshot(ctx, filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := validateReviewEventResourceIndex(ctx, db, 0); err != nil ||
		!reflect.DeepEqual(before, restoreRows(t, db, journal)) {
		t.Fatal("inactive restore migrated or changed predecessor journal", err)
	}
	for range 2 {
		if err := reviewexec.EnsureSchema(ctx, f.store); err != nil {
			t.Fatal("production migration failed", err)
		}
	}
	var version string
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_event_indexes'`).Scan(&version); err != nil || version != "1" {
		t.Fatal("production event lookup migration version", version, err)
	}
	if err := validateReviewEventResourceIndex(ctx, f.store.DB(), 1); err != nil {
		t.Fatal("production resource index differs from backup contract", err)
	}
	if !reflect.DeepEqual(before, restoreRows(t, f.store.DB(), journal)) {
		t.Fatal("index migration rewrote ordinary journal")
	}
	newBundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, newBundle.Path); err != nil {
		t.Fatal("migrated journal no longer inspectable", err)
	}
}
