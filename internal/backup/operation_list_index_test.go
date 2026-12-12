package backup

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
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
			// Use the released v8 layout, including its attempt and reservation schemas.
			for _, statement := range rewindExecutionInventoryFixture(t, store, 8) {
				if _, err := store.DB().ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.DB().ExecContext(t.Context(), `UPDATE metadata SET value='8' WHERE key='schema:review_execution'`); err != nil {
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
			if _, err := validateSchema(t.Context(), store.DB(), false); err != nil {
				t.Fatal("canonical draft-probe baseline", err)
			}
			indexDDL := func() string {
				t.Helper()
				var ddl string
				if err := store.DB().QueryRow(`SELECT COALESCE((SELECT sql FROM sqlite_schema WHERE type='index' AND name='review_operations_draft_probe'),'')`).Scan(&ddl); err != nil {
					t.Fatal(err)
				}
				return ddl
			}
			canonical := indexDDL()
			if canonical == "" {
				t.Fatal("draft-probe index missing from baseline")
			}
			if _, err := store.DB().Exec(mutation); err != nil {
				t.Fatal(err)
			}
			if changed := indexDDL() != canonical; changed != strings.HasPrefix(mutation, "DROP INDEX") {
				t.Fatal("draft-probe fixture did not apply the intended change")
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
