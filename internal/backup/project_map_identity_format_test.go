package backup

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestProjectMapBackupKeepsEquivalentIdentityDDL(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	if err := projectmap.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	ddl := projectmap.ImportIdentitySchemaSQL()
	formatted := strings.Replace(ddl, "project_id TEXT", "project_id   TEXT", 1)
	if ddl == formatted {
		t.Fatal("no identity DDL formatting changed")
	}
	tx, err := f.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DROP TABLE project_map_import_identities"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, formatted); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal("equivalent identity table should inspect", err)
	}
	if _, err := Restore(ctx, bundle.Path, filepath.Join(t.TempDir(), "restored")); err != nil {
		t.Fatal("equivalent identity table should restore", err)
	}
}
