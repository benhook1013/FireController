package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestManagedByteBudgetPrunesBelowCountLimitAndPreservesForeignFiles(t *testing.T) {
	f, m := newManagedFixture(t, 24)
	if reports := runManaged(t, m, 3); len(reports) != 0 {
		t.Fatal(reports)
	}
	status, err := ReadStatus(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	size, err := bundleDiskBytes(t.Context(), status.LastSuccess.Path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := m.config
	cfg.MaxBytes = size + size/2
	m, err = NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(cfg.Destination, "unowned.txt")
	if err = os.WriteFile(foreign, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = m.retain(t.Context()); err != nil {
		t.Fatal(err)
	}
	var retained int
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM managed_backup_bundles WHERE state='retained'`).Scan(&retained); err != nil || retained != 1 {
		t.Fatal(retained, err)
	}
	if _, err = Inspect(t.Context(), status.LastSuccess.Path); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(foreign); err != nil || string(body) != "keep me" {
		t.Fatal(err)
	}
}

func TestManagedByteBudgetKeepsLatestWhenOneCopyExceedsBudget(t *testing.T) {
	f, m := newManagedFixture(t, 24)
	if reports := runManaged(t, m, 2); len(reports) != 0 {
		t.Fatal(reports)
	}
	status, err := ReadStatus(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := m.config
	cfg.MaxBytes = 1
	m, err = NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.retain(t.Context()); !errors.Is(err, errManagedRetentionSafetyFloor) {
		t.Fatalf("expected distinct capacity outcome, got %v", err)
	}
	if _, err = Inspect(t.Context(), status.LastSuccess.Path); err != nil {
		t.Fatal("latest usable copy deleted", err)
	}
	var retained int
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM managed_backup_bundles WHERE state='retained'`).Scan(&retained); err != nil || retained != 1 {
		t.Fatal(retained, err)
	}
	// Start with pending scoped maintenance, not just failed status text.
	if err = m.update(t.Context(), func(r *managedRecord, tx *sql.Tx) error {
		r.Status.Retention = &RetentionStatus{AttemptedAt: managedStamp(m.now()), State: "failed", Reason: "backup_retention_failed"}
		return m.storeRetentionScope(t.Context(), tx, true)
	}); err != nil {
		t.Fatal(err)
	}
	create := m.create
	m.create = func(ctx context.Context, store *core.Store, source, dest string) (createdBundle, error) {
		pending, err := m.pendingRetention(ctx, store.DB())
		if err != nil || pending {
			t.Fatalf("creator ran before scoped maintenance settled: pending=%v, err=%v", pending, err)
		}
		return create(ctx, store, source, dest)
	}
	previous := status.LastSuccess.ID
	for range 2 {
		if err := m.attempt(t.Context()); err != nil {
			t.Fatal("size-only safety floor prevented the next backup", err)
		}
		current, err := ReadStatus(t.Context(), f.dir)
		if err != nil || current.LastSuccess == nil || current.LastSuccess.ID == previous ||
			current.Retention == nil || current.Retention.State != "complete" {
			t.Fatalf("next backup or retention did not settle: %+v, %v", current, err)
		}
		if _, err := Inspect(t.Context(), current.LastSuccess.Path); err != nil {
			t.Fatal("latest usable copy not retained", err)
		}
		if err := f.store.DB().QueryRow("SELECT count(*) FROM managed_backup_bundles WHERE state='retained'").Scan(&retained); err != nil || retained != 1 {
			t.Fatal(retained, err)
		}
		previous = current.LastSuccess.ID
	}

}

func TestManagedMissingOlderCopyAllowsRepeatedSnapshotsWithoutPruning(t *testing.T) {
	f, m := newManagedFixture(t, 24)
	if failures := runManaged(t, m, 2); len(failures) != 0 {
		t.Fatal(failures)
	}
	bundles := retainedIntegrityBundles(t, m)
	older := bundles[1]
	if err := os.Rename(filepath.Join(older.destination, older.id), filepath.Join(t.TempDir(), "old-volume-copy")); err != nil {
		t.Fatal(err)
	}
	backupCode(t, m.attempt(t.Context()), "backup_retention_failed")
	if err := m.attempt(t.Context()); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := f.store.DB().QueryRow(`SELECT reason FROM managed_backup_unusable WHERE bundle_id=?`, older.id).Scan(&reason); err != nil || reason != "missing" {
		t.Fatal("missing copy not recorded", reason, err)
	}
	if got := retentionBundleState(t, m, older); got != "retained" {
		t.Fatal(got)
	}
	var count int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM managed_backup_bundles WHERE state='retained'`).Scan(&count); err != nil || count != 4 {
		t.Fatal(count, err)
	}
}

func TestManagedUnavailableDestinationDoesNotRecordMissingCopies(t *testing.T) {
	f, m := newManagedFixture(t, 24)
	if failures := runManaged(t, m, 2); len(failures) != 0 {
		t.Fatal(failures)
	}
	root := m.config.Destination
	saved := root + "-unavailable"
	if err := os.Rename(root, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.retain(t.Context()); err == nil {
		t.Fatal("unavailable destination was treated as a verified inventory")
	}
	// A directory for the newest receipt is not an intact witness when
	// an older retained root is missing.
	newest := retainedIntegrityBundles(t, m)[0]
	empty := filepath.Join(root, newest.id)
	if err := os.Mkdir(empty, 0700); err != nil {
		t.Fatal(err)
	}
	create := m.create
	m.create = func(context.Context, *core.Store, string, string) (createdBundle, error) {
		t.Fatal("unavailable destination admitted backup creation")
		return createdBundle{}, nil
	}
	if err := m.attempt(t.Context()); err == nil {
		t.Fatal("unavailable destination did not fail the attempt")
	}
	var count int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM managed_backup_unusable").Scan(&count); err != nil || count != 0 {
		t.Fatal("unavailable destination changed keeper custody", count, err)
	}
	if err := os.Remove(empty); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, root); err != nil {
		t.Fatal(err)
	}
	m.create = create
	if err := m.attempt(t.Context()); err != nil {
		t.Fatal("restored destination could not take a new backup", err)
	}
}

func TestManagedByteBudgetDoesNotPruneWithDamagedNewestKeeper(t *testing.T) {
	f, m := newManagedFixture(t, 24)
	if reports := runManaged(t, m, 2); len(reports) != 0 {
		t.Fatal(reports)
	}
	older := retainedIntegrityBundles(t, m)[1]
	olderPath := filepath.Join(older.destination, older.id)
	status, err := ReadStatus(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	size, err := bundleDiskBytes(t.Context(), status.LastSuccess.Path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := m.config
	cfg.MaxBytes = size + size/2
	m, err = NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(status.LastSuccess.Path, "manifest.json"), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = m.retain(t.Context()); err == nil {
		t.Fatal("damaged keeper permitted pruning")
	}
	var deleted int
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM managed_backup_bundles WHERE state='deleted'`).Scan(&deleted); err != nil || deleted != 0 {
		t.Fatal(deleted, err)
	}
	if _, err := Inspect(t.Context(), olderPath); err != nil {
		t.Fatal("older bundle is no longer restorable", err)
	}
}

func TestManagedUnresolvedRetentionStopsGrowthOnlyAtBudget(t *testing.T) {
	for _, state := range []string{"deleting", "cleanup_failed"} {
		t.Run(state, func(t *testing.T) {
			f, m := newManagedFixture(t, 24)
			if reports := runManaged(t, m, 3); len(reports) != 0 {
				t.Fatal(reports)
			}
			if _, err := f.store.DB().Exec(`UPDATE managed_backup_bundles SET state=? WHERE sequence=(SELECT min(sequence) FROM managed_backup_bundles)`, state); err != nil {
				t.Fatal(err)
			}
			_, err := m.admitSnapshotGrowth(t.Context(), false)
			backupCode(t, err, "backup_retention_failed")
			before, err := ReadStatus(t.Context(), f.dir)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(m.config.Destination)
			if err != nil {
				t.Fatal(err)
			}
			cfg := m.config
			cfg.MaxBytes = 1
			m, err = NewManager(f.store, f.dir, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.attempt(t.Context()); err == nil {
				t.Fatal("exhausted retention budget admitted new snapshot")
			}
			after, err := ReadStatus(t.Context(), f.dir)
			if err != nil {
				t.Fatal(err)
			}
			if after.LastSuccess.ID != before.LastSuccess.ID || after.LastAttempt.Reason != "backup_retention_failed" {
				t.Fatalf("after success=%+v attempt=%+v before=%+v", after.LastSuccess, after.LastAttempt, before.LastSuccess)
			}
			current, err := os.ReadDir(m.config.Destination)
			if err != nil || len(current) != len(entries) {
				t.Fatal("snapshot files changed", err)
			}
			var held int
			if err := f.store.DB().QueryRow(`SELECT count(*) FROM managed_backup_bundles WHERE state IN ('deleting','cleanup_failed')`).Scan(&held); err != nil || held != 1 {
				t.Fatal("custody changed", held, err)
			}
			if _, err := Inspect(t.Context(), before.LastSuccess.Path); err != nil {
				t.Fatal("latest backup damaged", err)
			}
		})
	}
}

func TestManagedUnsettledDeletionHoldsSnapshotBelowBudget(t *testing.T) {
	for _, state := range []string{"deleting", "cleanup_failed"} {
		t.Run(state, func(t *testing.T) {
			f, m := newManagedFixture(t, 24)
			if reports := runManaged(t, m, 2); len(reports) != 0 {
				t.Fatal(reports)
			}
			before, err := ReadStatus(t.Context(), f.dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.update(t.Context(), func(r *managedRecord, tx *sql.Tx) error {
				r.Status.Retention = &RetentionStatus{AttemptedAt: managedStamp(m.now()), State: "failed", Reason: "backup_retention_failed"}
				_, err := tx.Exec(`UPDATE managed_backup_bundles SET state=? WHERE sequence=(SELECT min(sequence) FROM managed_backup_bundles)`, state)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if reached, err := m.retainedByteBudgetReached(t.Context()); err != nil || reached {
				t.Fatalf("unexpectedly at capacity: reached=%v err=%v", reached, err)
			}
			m.create = func(context.Context, *core.Store, string, string) (createdBundle, error) {
				t.Fatal("snapshot started before deletion custody settled")
				return createdBundle{}, nil
			}
			m.remove = func(context.Context, string, Manifest) error {
				t.Fatal("possibly partial unlink was retried")
				return nil
			}
			backupCode(t, m.attempt(t.Context()), "backup_retention_failed")
			after, err := ReadStatus(t.Context(), f.dir)
			if err != nil || after.LastSuccess == nil || after.LastSuccess.ID != before.LastSuccess.ID || after.Retention == nil || after.Retention.State != "failed" {
				t.Fatalf("held maintenance lost retained status: %+v, %v", after, err)
			}
			var held string
			if err := f.store.DB().QueryRow(`SELECT state FROM managed_backup_bundles ORDER BY sequence LIMIT 1`).Scan(&held); err != nil || held != state {
				t.Fatalf("custody changed: %s, %v", held, err)
			}
		})
	}
}

func TestManagedExactlyFullRetentionKeepsExistingAndRefusesGrowthDuringHold(t *testing.T) {
	f, m := newManagedFixture(t, 24)
	if reports := runManaged(t, m, 2); len(reports) != 0 {
		t.Fatal(reports)
	}
	status, err := ReadStatus(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	size, err := bundleDiskBytes(t.Context(), status.LastSuccess.Path)
	if err != nil || size < 1 {
		t.Fatal(size, err)
	}
	if _, err := f.store.DB().Exec(`UPDATE managed_backup_bundles SET state='deleting' WHERE sequence=(SELECT min(sequence) FROM managed_backup_bundles)`); err != nil {
		t.Fatal(err)
	}
	cfg := m.config
	cfg.MaxBytes = size
	m, err = NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if keep, oversized, err := m.retentionCount(t.Context()); err != nil || keep != 1 || oversized {
		t.Fatalf("exactly fitting keeper rejected: keep=%d oversized=%v err=%v", keep, oversized, err)
	}
	if _, err := m.admitSnapshotGrowth(t.Context(), false); err == nil {
		t.Fatal("exactly exhausted byte budget admitted growth with outstanding custody")
	}
	cfg.MaxBytes++
	m, err = NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.admitSnapshotGrowth(t.Context(), false)
	backupCode(t, err, "backup_retention_failed")
}

func TestManagedHeldGrowthCountsAllRetainedBytesNotKeep(t *testing.T) {
	f, m := newManagedFixture(t, 3)
	if reports := runManaged(t, m, 3); len(reports) != 0 {
		t.Fatal(reports)
	}
	bundles := retainedIntegrityBundles(t, m)
	if len(bundles) != 3 {
		t.Fatalf("fixture retained %d bundles", len(bundles))
	}
	var total int64
	for _, b := range bundles[:2] {
		size, err := bundleDiskBytes(t.Context(), filepath.Join(b.destination, b.id))
		if err != nil || size == 0 {
			t.Fatal(size, err)
		}
		total += size
	}
	if _, err := f.store.DB().Exec(`UPDATE managed_backup_bundles SET state='cleanup_failed' WHERE id=?`, bundles[2].id); err != nil {
		t.Fatal(err)
	}
	cfg := m.config
	cfg.Keep, cfg.MaxBytes = 1, total+1
	m, err := NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if reached, err := m.retainedByteBudgetReached(t.Context()); err != nil || reached {
		t.Fatalf("byte budget above all retained copies: reached=%v err=%v", reached, err)
	}
	cfg.MaxBytes = total
	m, err = NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if reached, err := m.retainedByteBudgetReached(t.Context()); err != nil || !reached {
		t.Fatalf("exact byte budget across all retained copies: reached=%v err=%v", reached, err)
	}
	_, err = m.admitSnapshotGrowth(t.Context(), false)
	backupCode(t, err, "backup_retention_failed")
}

func TestManagedBundleCapacityCountsAcrossDirectoryBatches(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	const files = 140
	var want int64
	for i := range files {
		path := dir
		if i >= 132 {
			path = nested
		}
		body := make([]byte, i+1)
		if err := os.WriteFile(filepath.Join(path, fmt.Sprintf("%d.bin", i)), body, 0600); err != nil {
			t.Fatal(err)
		}
		want += int64(len(body))
	}
	if size, err := boundedBundleDiskBytes(t.Context(), dir, files+2); err != nil || size != want {
		t.Fatalf("at limit: size=%d want=%d error=%v", size, want, err)
	}
	if _, err := boundedBundleDiskBytes(t.Context(), dir, files+1); err == nil {
		t.Fatal("accepted directory entries beyond the aggregate bound")
	}
}

func TestManagedMissingSoleCopyHoldsUntilDestinationCanBeVerified(t *testing.T) {
	f, m := newManagedFixture(t, 1)
	if err := m.attempt(t.Context()); err != nil {
		t.Fatal(err)
	}
	prior, err := ReadStatus(t.Context(), f.dir)
	if err != nil || prior.LastSuccess == nil {
		t.Fatal(prior, err)
	}
	saved := filepath.Join(t.TempDir(), "unavailable-volume-copy")
	if err := os.Rename(prior.LastSuccess.Path, saved); err != nil {
		t.Fatal(err)
	}
	// The only retained root is missing. Without an intact sibling we
	// cannot distinguish a deleted copy from an unavailable destination.
	if err := m.attempt(t.Context()); err == nil {
		t.Fatal("unverified destination admitted a snapshot")
	}
	current, err := ReadStatus(t.Context(), f.dir)
	if err != nil || current.LastSuccess == nil || current.LastSuccess.ID != prior.LastSuccess.ID {
		t.Fatal("unverified destination replaced the last known backup", current, err)
	}
	var oldState string
	var exclusions int
	if err := f.store.DB().QueryRow(`SELECT state FROM managed_backup_bundles WHERE id=?`, prior.LastSuccess.ID).Scan(&oldState); err != nil || oldState != "retained" {
		t.Fatal("unverified destination changed custody", oldState, err)
	}
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM managed_backup_unusable`).Scan(&exclusions); err != nil || exclusions != 0 {
		t.Fatal("unverified destination excluded a keeper", exclusions, err)
	}
	if err := os.Rename(saved, prior.LastSuccess.Path); err != nil {
		t.Fatal(err)
	}
	if err := m.attempt(t.Context()); err != nil {
		t.Fatal("verified destination could not take a new backup", err)
	}
	current, err = ReadStatus(t.Context(), f.dir)
	if err != nil || current.LastSuccess == nil || current.LastSuccess.ID == prior.LastSuccess.ID {
		t.Fatal("restored destination did not publish a fresh backup", current, err)
	}
	if _, err := Inspect(t.Context(), current.LastSuccess.Path); err != nil {
		t.Fatal(err)
	}
}

func TestManagedOlderStraySymlinkDoesNotStopGrowthBelowBothLimits(t *testing.T) {
	f, m := newManagedFixture(t, 24)
	if reports := runManaged(t, m, 2); len(reports) != 0 {
		t.Fatal(reports)
	}
	bundles := retainedIntegrityBundles(t, m)
	old := filepath.Join(bundles[1].destination, bundles[1].id)
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, []byte("leave this outside file intact"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(old, "stray")); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	if reports := runManaged(t, m, 1); len(reports) != 0 {
		t.Fatal("under-budget schedule stopped", reports)
	}
	if got := len(retainedIntegrityBundles(t, m)); got != 3 {
		t.Fatal("verified next snapshot not registered", got)
	}
	cfg := m.config
	cfg.Keep = 2
	m, err := NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.retain(t.Context()); err == nil {
		t.Fatal("size accounting authorized deleting a changed bundle")
	}
	if _, err := os.Lstat(filepath.Join(old, "stray")); err != nil {
		t.Fatal("unsafe old bundle contents changed", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "leave this outside file intact" {
		t.Fatal("capacity or verification followed the link", err)
	}
}
