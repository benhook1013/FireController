package backup

import (
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestChannelRunCountsCanonicalSchema(t *testing.T) {
	store, _ := historyInventoryFixture(t)
	var actual string
	if err := store.DB().QueryRow(`SELECT sql FROM sqlite_schema WHERE name='review_current_totals'`).Scan(&actual); err != nil {
		t.Fatal(err)
	}
	for _, s := range reviews.CurrentSummarySchemaSQL() {
		if strings.HasPrefix(s, "CREATE TABLE review_current_totals ") && historyDefinitionSQL(s) != historyDefinitionSQL(actual) {
			t.Fatalf("totals DDL mismatch\nactual %s\nexpected %s", actual, s)
		}
	}
	var version int
	if err := store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version < 13 {
		t.Fatal("current reviews schema", version, err)
	}
	if err := validateHistoryPhysicalSchema(t.Context(), store.DB(), version, true, true, false); err != nil {
		t.Fatal("physical", err)
	}
	if err := validateHistoryViews(t.Context(), store.DB(), version, false); err != nil {
		t.Fatal("views", err)
	}
	if _, err := validateSchema(t.Context(), store.DB(), false); err != nil {
		t.Fatal("inventory", err)
	}
}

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
