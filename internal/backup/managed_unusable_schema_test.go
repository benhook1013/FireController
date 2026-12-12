package backup

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManagedUnusableInventoryAcceptsPredecessorAndBoundLedger(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	old, err := Create(ctx, f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(ctx, old.Path); err != nil {
		t.Fatal(err)
	}

	if err := EnsureManagedSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	id, destination, digest := "backup_"+strings.Repeat("9", 32), t.TempDir(), strings.Repeat("a", 64)
	source := f.store.InstanceID()
	stamp := managedStamp(time.Now())
	if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO managed_backup_bundles
 (id,destination,source_instance_id,manifest_sha256,created_at,state) VALUES(?,?,?,?,?,'retained')`, id, destination, source, digest, stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO managed_backup_unusable
 (bundle_id,destination,source_instance_id,manifest_sha256,reason,recorded_at) VALUES(?,?,?,?,'missing',?)`, id, destination, source, digest, stamp); err != nil {
		t.Fatal(err)
	}
	current, err := Create(ctx, f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(ctx, current.Path); err != nil {
		t.Fatal(err)
	}
}
