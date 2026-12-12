package backup

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func retainedIntegrityBundles(t *testing.T, m *Manager) []ownedBundle {
	t.Helper()
	rows, err := m.store.DB().Query(`SELECT id,destination,source_instance_id,manifest_sha256,state FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' ORDER BY sequence DESC`, m.config.Destination, m.store.InstanceID())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var bundles []ownedBundle
	for rows.Next() {
		var b ownedBundle
		if err := rows.Scan(&b.id, &b.destination, &b.instance, &b.hash, &b.state); err != nil {
			t.Fatal(err)
		}
		bundles = append(bundles, b)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return bundles
}

// Model an unchanged registered bundle from before retention report semantics
// were validated, rather than a replaced bundle: bytes match the ledger, but
// current restore validation refuses it.
func registerLegacySemanticKeeper(t *testing.T, m *Manager, b ownedBundle) string {
	t.Helper()
	path := filepath.Join(b.destination, b.id)
	mutateBundleSQL(t, path, `INSERT INTO metadata(key,value) VALUES('retention:last_pass','not a retained report')`)
	manifest, err := inspectBundleIntegrity(t.Context(), path)
	if err != nil {
		t.Fatal("legacy keeper fixture must have valid physical integrity", err)
	}
	hash, err := manifestHash(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.DB().Exec(`UPDATE managed_backup_bundles SET manifest_sha256=? WHERE id=?`, hash, b.id); err != nil {
		t.Fatal(err)
	}
	_, err = Inspect(t.Context(), path)
	backupCode(t, err, "backup_invalid")
	return path
}

// Only the newest keeper repeats current restore validation. Older keepers are
// not rechecked, so many large keepers cannot exhaust the phase budget forever.
func TestManagedRetentionValidatesOnlyNewestKeeperSemantics(t *testing.T) {
	_, m := newManagedFixture(t, 3)
	if reports := runManaged(t, m, 3); len(reports) != 0 {
		t.Fatal(reports)
	}
	bundles := retainedIntegrityBundles(t, m)
	registerLegacySemanticKeeper(t, m, bundles[1])
	m.config.Keep = 2
	if err := m.retain(t.Context()); err != nil {
		t.Fatal("older keeper semantics blocked pruning", err)
	}
	if retentionBundleState(t, m, bundles[2]) != "deleted" || retentionBundleState(t, m, bundles[1]) != "retained" {
		t.Fatal("pruning did not remove only the candidate")
	}
}

func TestManagedRetentionRequiresKeeperCurrentRestoreValidation(t *testing.T) {
	_, m := newManagedFixture(t, 2)
	if reports := runManaged(t, m, 2); len(reports) != 0 {
		t.Fatal(reports)
	}
	bundles := retainedIntegrityBundles(t, m)
	candidate := filepath.Join(bundles[1].destination, bundles[1].id)
	registerLegacySemanticKeeper(t, m, bundles[0])
	before := restoreTree(t, m.config.Destination)
	m.config.Keep = 1
	// The invalid newest keeper is set aside, never deleted, and the older
	// valid copy becomes the protected keeper instead of a deletion candidate.
	if err := m.retain(t.Context()); !errors.Is(err, errManagedRetentionKeeperDropped) {
		t.Fatal("invalid keeper not set aside", err)
	}
	var reason string
	if err := m.store.DB().QueryRow(`SELECT reason FROM managed_backup_unusable WHERE bundle_id=?`, bundles[0].id).Scan(&reason); err != nil || reason != "corrupt" {
		t.Fatal("invalid keeper not recorded", reason, err)
	}
	if !reflect.DeepEqual(before, restoreTree(t, m.config.Destination)) ||
		retentionBundleState(t, m, bundles[1]) != "retained" || retentionBundleState(t, m, bundles[0]) != "retained" {
		t.Fatal("invalid keeper changed managed history or the fallback copy")
	}
	if _, err := Restore(t.Context(), candidate, filepath.Join(t.TempDir(), "fallback")); err != nil {
		t.Fatal("older fallback was not restorable", err)
	}
}

// Place a private case copy at the absolute path used for registration. Move
// it back under the subtest's temp directory after the store has closed.
func copyManagedIntegrityFixtureAt(t *testing.T, pristine, destination string) {
	t.Helper()
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatal("managed fixture path is already in use", err)
	}
	casePath := copyFixtureTree(t, pristine)
	if err := os.Rename(casePath, destination); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Rename(destination, casePath); err != nil {
			t.Error(err)
		}
	})
}

func TestManagedRetentionChangedBytesCannotReplaceRegisteredBundle(t *testing.T) {
	f, initial := newManagedFixture(t, 3)
	if reports := runManaged(t, initial, 3); len(reports) != 0 {
		t.Fatal(reports)
	}
	bundles := retainedIntegrityBundles(t, initial)
	if len(bundles) != 3 {
		t.Fatalf("want three registered bundles, got %d", len(bundles))
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	source := f.dir
	cfg := initial.config
	pristineSource, pristineDestination := source+".pristine", cfg.Destination+".pristine"
	if err := os.Rename(source, pristineSource); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cfg.Destination, pristineDestination); err != nil {
		t.Fatal(err)
	}
	cfg.Keep = 2

	for _, damage := range []string{"resealed semantic", "database bytes", "artifact bytes", "unexpected file"} {
		for _, position := range []string{"protected keeper", "deletion candidate"} {
			t.Run(damage+"/"+position, func(t *testing.T) {
				// Serial cases reuse the registered paths with fresh stores and archives.
				copyManagedIntegrityFixtureAt(t, pristineSource, source)
				copyManagedIntegrityFixtureAt(t, pristineDestination, cfg.Destination)
				store := activationOpen(t, source)
				selected := bundles[0] // the newest keeper, the safety floor
				if position == "deletion candidate" {
					selected = bundles[2]
				}
				path := filepath.Join(selected.destination, selected.id)
				manifest, err := inspectBundleIntegrity(t.Context(), path)
				if err != nil || len(manifest.Artifacts) == 0 {
					t.Fatal("valid source fixture unavailable", err)
				}
				switch damage {
				case "resealed semantic":
					mutateBundleSQL(t, path, `UPDATE metadata SET value=? WHERE key='instance_id'`, core.NewID("instance"))
				case "database bytes", "artifact bytes":
					file := filepath.Join(path, "firecontroller.sqlite")
					if damage == "artifact bytes" {
						file = filepath.Join(path, filepath.FromSlash(manifest.Artifacts[0].Path))
					}
					f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
					if err != nil {
						t.Fatal(err)
					}
					_, writeErr := f.Write([]byte(" "))
					closeErr := f.Close()
					if writeErr != nil || closeErr != nil {
						t.Fatal(writeErr, closeErr)
					}
				case "unexpected file":
					if err := os.WriteFile(filepath.Join(path, "operator-note"), []byte("preserve"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				manifest, err = inspectBundleIntegrity(t.Context(), path)
				if damage == "resealed semantic" {
					if err != nil {
						t.Fatal("resealed fixture must have valid physical bytes", err)
					}
					hash, err := manifestHash(manifest)
					if err != nil || hash == selected.hash {
						t.Fatal("resealing did not change the registered manifest", err)
					}
				} else if err == nil {
					t.Fatal("byte or layout damage passed physical verification")
				}
				_, err = Inspect(t.Context(), path)
				backupCode(t, err, "backup_invalid")
				destination := filepath.Join(t.TempDir(), "must-not-restore")
				_, err = Restore(t.Context(), path, destination)
				backupCode(t, err, "backup_invalid")
				if _, err := os.Lstat(destination); !os.IsNotExist(err) {
					t.Fatal("invalid source created a restore destination", err)
				}
				before := restoreTree(t, cfg.Destination)
				m, err := NewManager(store, source, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(retainedIntegrityBundles(t, m), bundles) {
					t.Fatal("case fixture lost its original registered custody")
				}
				if err := m.retain(t.Context()); err == nil {
					t.Fatal("changed bytes gained managed ownership")
				}
				if !reflect.DeepEqual(before, restoreTree(t, m.config.Destination)) {
					t.Fatal("refused fixture was changed")
				}
				var deleted int
				if err := m.store.DB().QueryRow(`SELECT count(*) FROM managed_backup_bundles WHERE state='deleted'`).Scan(&deleted); err != nil || deleted != 0 {
					t.Fatal("damaged keeper or candidate permitted pruning", deleted, err)
				}
				wantState := "retained"
				if position == "deletion candidate" {
					wantState = "cleanup_failed"
				}
				if state := retentionBundleState(t, m, selected); state != wantState {
					t.Fatalf("damaged bundle state is %q, want %q", state, wantState)
				}
				if _, err := Inspect(t.Context(), filepath.Join(bundles[0].destination, bundles[0].id)); position == "deletion candidate" && err != nil {
					t.Fatal("newest verified backup was lost", err)
				}
			})
		}
	}
}

func TestManagedRetentionIntegrityBoundedWorkload(t *testing.T) {
	const keep, excess = 8, 2
	_, m := newManagedFixture(t, keep+excess)
	if reports := runManaged(t, m, keep+excess); len(reports) != 0 {
		t.Fatal(reports)
	}
	bundles := retainedIntegrityBundles(t, m)
	var totalBytes int64
	var artifacts int
	fullStarted := time.Now()
	for _, b := range bundles[:keep] {
		manifest, err := inspectManifest(t.Context(), filepath.Join(b.destination, b.id))
		if err != nil {
			t.Fatal(err)
		}
		totalBytes += manifest.Database.Bytes
		artifacts += len(manifest.Artifacts)
		for _, a := range manifest.Artifacts {
			totalBytes += a.Bytes
		}
	}
	fullElapsed := time.Since(fullStarted)
	cfg := m.config
	cfg.Keep = keep
	var err error
	m, err = NewManager(m.store, m.dataDir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := m.retain(t.Context()); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	if got := len(retainedIntegrityBundles(t, m)); got != keep {
		t.Fatal("bounded workload did not converge", got)
	}
	for _, b := range bundles[keep:] {
		if _, err := os.Lstat(filepath.Join(b.destination, b.id)); !os.IsNotExist(err) {
			t.Fatal("excess bundle remains", err)
		}
	}
	t.Logf("synthetic keep=%d excess=%d keeper_payload_bytes=%d keeper_artifacts=%d full_keeper_inspection=%s integrity_pruning=%s", keep, excess, totalBytes, artifacts, fullElapsed, elapsed)
}
