package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInventoryWorkerNamesFollowDestinationCollation(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	// A predecessor's name column may default to NOCASE while its declared
	// uniqueness constraint compares names using the destination's BINARY.
	mutateBundleSQL(t, bundle.Path, `PRAGMA foreign_keys=OFF; PRAGMA legacy_alter_table=ON;
		CREATE TABLE predecessor_workers(project_id TEXT NOT NULL REFERENCES projects(id),id TEXT NOT NULL,name TEXT /* retained worker label */ COLLATE NOCASE NOT NULL,PRIMARY KEY(project_id,id),UNIQUE(project_id,name COLLATE BINARY));
		INSERT INTO predecessor_workers SELECT project_id,id,'Gameplay' FROM workers;
		INSERT INTO predecessor_workers VALUES(?,'worker-case-variant','gameplay');
		DROP TABLE workers; ALTER TABLE predecessor_workers RENAME TO "WORKERS"; DELETE FROM metadata WHERE key='schema:worker_display_order'; PRAGMA user_version=5;`, f.project)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "inactive")
	restored, err := Restore(t.Context(), bundle.Path, dest)
	if err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(t.TempDir(), "activation.token")
	if err := os.WriteFile(token, []byte("synthetic-backup-worker-migration-token-1234567890"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Activate(t.Context(), dest, ActivationRequest{ExpectedInstanceID: restored.InstanceID, FencedPredecessorID: restored.SourceInstanceID, AdminTokenFile: token}); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var original, variant string
	if err := db.QueryRow(`SELECT name FROM workers WHERE project_id=? AND id=?`, f.project, f.worker).Scan(&original); err != nil || original != "Gameplay" {
		t.Fatalf("original name = %q, %v", original, err)
	}
	if err := db.QueryRow(`SELECT name FROM workers WHERE project_id=? AND id='worker-case-variant'`, f.project).Scan(&variant); err != nil || variant != "gameplay" {
		t.Fatalf("case variant = %q, %v", variant, err)
	}
}

func TestInventoryProjectGrantsAllowEquivalentIdentifierCase(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	mutateBundleSQL(t, bundle.Path, `PRAGMA foreign_keys=OFF;
		CREATE TEMP TABLE predecessor_grants AS SELECT credential_id,project_id,can_read,can_write FROM grants;
		DROP TABLE grants;
		CREATE TABLE "GRANTS"(CREDENTIAL_ID TEXT NOT NULL REFERENCES CREDENTIALS(ID),PROJECT_ID TEXT NOT NULL REFERENCES PROJECTS(ID),CAN_READ INTEGER NOT NULL CHECK(CAN_READ IN(0,1)),CAN_WRITE INTEGER NOT NULL CHECK(CAN_WRITE IN(0,1)),PRIMARY KEY(CREDENTIAL_ID,PROJECT_ID));
		INSERT INTO grants SELECT * FROM predecessor_grants;
		DELETE FROM metadata WHERE key='schema:project_management';`)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "inactive")
	restored, err := Restore(t.Context(), bundle.Path, dest)
	if err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(t.TempDir(), "activation.token")
	if err := os.WriteFile(token, []byte("synthetic-backup-worker-migration-token-1234567890"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Activate(t.Context(), dest, ActivationRequest{ExpectedInstanceID: restored.InstanceID, FencedPredecessorID: restored.SourceInstanceID, AdminTokenFile: token}); err != nil {
		t.Fatal(err)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(dest, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var definition string
	if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE name='GRANTS' AND type='table'`).Scan(&definition); err != nil || !strings.HasPrefix(definition, `CREATE TABLE "GRANTS"(`) {
		t.Fatalf("migration did not preserve the supported table spelling: %v", err)
	}
	var grants, management int
	if err := db.QueryRow(`SELECT count(*), coalesce(sum(can_manage),0) FROM grants WHERE project_id=? AND can_read=1 AND can_write=1`, f.project).Scan(&grants, &management); err != nil || grants != 1 || management != 0 {
		t.Fatalf("restored explicit grant count=%d, management=%d, err=%v", grants, management, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := CreateFromDirectory(t.Context(), dest, filepath.Join(t.TempDir(), "migrated"))
	if err != nil {
		t.Fatal("backup refused the migrated uppercase GRANTS layout", err)
	}
	if _, err := Inspect(t.Context(), migrated.Path); err != nil {
		t.Fatal("inspection refused the migrated uppercase GRANTS layout", err)
	}
}
