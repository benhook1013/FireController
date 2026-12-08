package backup

import (
	"path/filepath"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestWorkerDisplayOrderBackupPreservesInstalledIndexAndRefusesMissingStampedIndex(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "inactive")
	if _, err := Restore(t.Context(), bundle.Path, dest); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ddl string
	if err := db.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_schema WHERE name='workers_project_display_name'`).Scan(&ddl); err != nil || ddl != core.PresentationWorkerDisplayNameIndexSQL {
		t.Fatalf("restored worker ordering index changed: %q (%v)", ddl, err)
	}
	for _, tc := range []struct{ name, sql string }{
		{"stamped missing", "DROP INDEX workers_project_display_name"},
		{"unstamped wrong owner", `DROP INDEX workers_project_display_name;
			DELETE FROM metadata WHERE key='schema:worker_display_order';
			CREATE INDEX workers_project_display_name ON projects(name)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := restoreBundle(t, f)
			mutateBundleSQL(t, candidate.Path, tc.sql)
			_, err := Inspect(t.Context(), candidate.Path)
			backupCode(t, err, "backup_invalid")
			_, err = Restore(t.Context(), candidate.Path, filepath.Join(t.TempDir(), "must-not-exist"))
			backupCode(t, err, "backup_invalid")
		})
	}
}
