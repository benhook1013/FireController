package backup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestProjectMapBackupReservesPredecessorEditorialIndexName(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	// Frozen Project Map v1 writer DDL, before the v3 section table rebuild
	// and the editorial index. A bare stamp change would not produce v1.
	if err := f.store.EnsureSchema(ctx, "project_map", []string{projectMapV1CompactListFixture}); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("canonical v1 with free index name should inspect", err)
	}
	if _, err := Restore(ctx, bundle.Path, filepath.Join(t.TempDir(), "valid")); err != nil {
		t.Fatal("canonical v1 with free index name should restore", err)
	}
	mutateBundleSQL(t, bundle.Path, `CREATE INDEX Project_Map_Entries_Editorial_Order ON metadata(key)`)
	_, err := Inspect(ctx, bundle.Path)
	backupCode(t, err, "backup_invalid")
	dest := filepath.Join(t.TempDir(), "invalid")
	_, err = Restore(ctx, bundle.Path, dest)
	backupCode(t, err, "backup_invalid")
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("invalid restore created its destination: %v", err)
	}
}

func TestProjectMapBackupRejectsExtraImportItemUniqueness(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		invalid    bool
	}{
		{"nonunique lookup", "INDEX", false},
		{"cross-project uniqueness", "UNIQUE INDEX", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestoreFixture(t)
			ctx := t.Context()
			if err := projectmap.EnsureSchema(ctx, f.store); err != nil {
				t.Fatal(err)
			}
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, "CREATE "+tc.kind+" extra_item_constraint ON project_map_import_items(source_key,item_key)")
			dest := filepath.Join(t.TempDir(), "restored")
			_, inspectErr := Inspect(ctx, bundle.Path)
			_, restoreErr := Restore(ctx, bundle.Path, dest)
			if tc.invalid {
				backupCode(t, inspectErr, "backup_invalid")
				backupCode(t, restoreErr, "backup_invalid")
				if _, err := os.Stat(dest); !os.IsNotExist(err) {
					t.Fatalf("invalid restore created its destination: %v", err)
				}
			} else if inspectErr != nil || restoreErr != nil {
				t.Fatalf("compatible extra lookup refused: inspect=%v restore=%v", inspectErr, restoreErr)
			}
		})
	}
}
