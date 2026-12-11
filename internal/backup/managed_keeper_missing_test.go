package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A protected copy that disappears is set aside and pruning carries on with
// the copies that remain; a fresh backup then takes its place.
func TestMissingKeeperIsSetAsideAndReplaced(t *testing.T) {
	f, m := newManagedFixture(t, 3)
	if reports := runManaged(t, m, 3); len(reports) != 0 {
		t.Fatal(reports)
	}
	bundles := retainedIntegrityBundles(t, m)
	cfg := m.config
	cfg.Keep = 2
	m, err := NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(bundles[1].destination, bundles[1].id), filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	if err := m.maintain(t.Context()); err == nil {
		t.Fatal("dropped keeper raised no alert")
	}
	var reason string
	if err := f.store.DB().QueryRow(`SELECT reason FROM managed_backup_unusable WHERE bundle_id=?`, bundles[1].id).Scan(&reason); err != nil || reason != "missing" {
		t.Fatal("missing keeper not recorded", reason, err)
	}
	if retentionBundleState(t, m, bundles[0]) != "retained" || retentionBundleState(t, m, bundles[2]) != "retained" {
		t.Fatal("remaining copies changed while one keeper was dropped")
	}
	before, err := ReadStatus(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.attempt(t.Context()); err != nil && !errors.Is(err, errManagedRetentionKeeperDropped) {
		t.Fatal(err)
	}
	after, err := ReadStatus(t.Context(), f.dir)
	if err != nil || after.LastSuccess == nil || after.LastSuccess.ID == before.LastSuccess.ID {
		t.Fatal("missing keeper blocked a fresh backup", err)
	}
	if after.Retention == nil || after.Retention.State != "complete" {
		t.Fatal("retention did not recover", after.Retention)
	}
}
