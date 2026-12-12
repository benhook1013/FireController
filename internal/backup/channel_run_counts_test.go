package backup

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestChannelRunCountsCanonicalBackupRestoreAndResealedCorruption(t *testing.T) {
	f := currentSummaryInventoryFixture(t)
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	immutable := restoreTree(t, bundle.Path)
	destination := filepath.Join(t.TempDir(), "inactive-counts")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil {
		t.Fatal(err)
	}
	if restored.State != "inactive" {
		t.Fatal(restored)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	after := backupRows(t, db)
	for table, rows := range before {
		if table != "metadata" && table != "credentials" && after[table] != rows {
			t.Fatal("restore changed retained rows", table)
		}
	}
	var cli, hosted int
	if err = db.QueryRow(`SELECT cli_run_count,hosted_run_count FROM review_current_totals WHERE pull_number=7`).Scan(&cli, &hosted); err != nil || cli != 1 || hosted != 0 {
		t.Fatal("exact restored counts", cli, hosted, err)
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("inactive restore rewrote source bundle")
	}
	// Same aggregate and valid FKs/DDL; only authoritative per-channel validation
	// can reject this canonically rehashed redistribution.
	mutateBundleSQL(t, bundle.Path, `UPDATE review_current_totals SET cli_run_count=0,hosted_run_count=1 WHERE pull_number=7`)
	assertCurrentSummaryInventoryRefused(t, bundle, true)
}
