package backup

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
)

func TestCumulativeRoundInventoryPreservesHistoryAndCompletions(t *testing.T) {
	f := roundInventoryFixture(t, false)
	e, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}, {ID: "bundle-cli", Provider: "coderabbit", Account: "cli-account", Channels: []string{"cli"}}}, reviewexec.WithNativeProjection())
	if err != nil {
		t.Fatal(err)
	}
	minimum, maximum := int64(0), int64(1000)
	if _, err := e.ConfigureRoundControl(t.Context(), routePolicyInventoryScope(t, f), "cumulative-extra-thousand", 4, "cli", reviewexec.RoundControlRequest{ExpectedRevision: currentControlRevision(t, e, routePolicyInventoryScope(t, f), 4, "cli"), Action: "grant", Minimum: &minimum, Maximum: &maximum}); err != nil {
		t.Fatal(err)
	}
	control, err := e.ReadRoundControl(t.Context(), routePolicyInventoryScope(t, f), 4, "cli")
	if err != nil || control.Epoch != 1 || control.Used != 2 || control.Dry != 2 || control.Maximum != 1002 {
		t.Fatal("fixture lost cumulative thresholds or completion credit", control, err)
	}
	if err := reviewexec.ValidateRoundSnapshot(t.Context(), f.store.DB()); err != nil {
		t.Fatal("source round snapshot invalid", err)
	}
	before := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	immutable := restoreTree(t, bundle.Path)
	if checked, err := Inspect(t.Context(), bundle.Path); err != nil || checked.State != "verified" {
		t.Fatal("supported round version refused by inspect", checked, err)
	}
	destination := filepath.Join(t.TempDir(), "inactive-rounds")
	if restored, err := Restore(t.Context(), bundle.Path, destination); err != nil || restored.State != "inactive" {
		t.Fatal("supported round version refused by restore", restored, err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := reviewexec.ValidateRoundSnapshot(t.Context(), db); err != nil {
		t.Fatal("restored round history/completions invalid", err)
	}
	var restoredVersion, completions int
	if err := db.QueryRow(`SELECT value FROM metadata WHERE key='schema:review_rounds'`).Scan(&restoredVersion); err != nil || restoredVersion != 6 {
		t.Fatal("inactive restore changed round schema version", restoredVersion, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM review_round_completions`).Scan(&completions); err != nil || completions != 2 {
		t.Fatal("native completion missing after recovery", completions, err)
	}
	after := backupRows(t, db)
	for table, rows := range before {
		if table != "metadata" && table != "credentials" && after[table] != rows {
			t.Fatal("restore changed retained table", table)
		}
	}
	if !reflect.DeepEqual(before, backupRows(t, f.store.DB())) || !reflect.DeepEqual(immutable, restoreTree(t, bundle.Path)) {
		t.Fatal("inspect/restore modified source or immutable bundle")
	}
}
