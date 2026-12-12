package backup

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// The fixture retains an active connector and an already revoked connector.
func connectorBackupFixture(t *testing.T, bindings int) (*restoreFixture, string) {
	t.Helper()
	f := newRestoreFixture(t)
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	active, revoked := core.NewID("credential"), core.NewID("credential")
	for i, id := range []string{active, revoked} {
		if _, err = tx.Exec(`INSERT INTO credentials(id,principal_id,token_sha256,is_admin,revoked) VALUES(?,?,?,0,0)`, id, core.NewID("principal"), strings.Repeat(fmt.Sprint(i+2), 64)); err != nil {
			t.Fatal(err)
		}
	}
	// Leave one valid grant/worker without a binding for a project-limit probe.
	for i := 0; i <= bindings; i++ {
		project, worker := f.project, f.worker
		if i != 0 {
			project, worker = core.NewID("project"), core.NewID("worker")
			if _, err = tx.Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,?,?,?)`, project, fmt.Sprintf("Connector project %d", i), 2000+i, fmt.Sprintf("synthetic/connector-%d", i)); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(`INSERT INTO project_handles(project_id,handle) VALUES(?,?)`, project, fmt.Sprintf("connector-%d", i)); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(`INSERT INTO workers(project_id,id,name) VALUES(?,?,'Connector worker')`, project, worker); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = tx.Exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES(?,?,1,?)`, active, project, i%2); err != nil {
			t.Fatal(err)
		}
		if i < bindings {
			if _, err = tx.Exec(`INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)`, active, project, worker); err != nil {
				t.Fatal(err)
			}
		}
		if i == 0 {
			if _, err = tx.Exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES(?,?,1,0)`, revoked, project); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(`INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)`, revoked, project, worker); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err = tx.Exec(`UPDATE credentials SET revoked=1 WHERE id=?`, revoked); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return f, active
}

func TestConnectorBackupPreservesBindingsAndRevokesInactiveCopy(t *testing.T) {
	bindings := core.MaxConnectorProjects
	f, _ := connectorBackupFixture(t, bindings)
	queries := []string{
		`SELECT credential_id,project_id,worker_id FROM connector_credentials ORDER BY credential_id,project_id`,
		`SELECT * FROM grants ORDER BY credential_id,project_id`,
		`SELECT id,principal_id,token_sha256,is_admin FROM credentials ORDER BY id`,
	}
	before := make([][][]any, len(queries))
	for i, query := range queries {
		before[i] = restoreRows(t, f.store.DB(), query)
	}
	if len(before[0]) != bindings+1 {
		t.Fatal("fixture missing connector history")
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSource(t.Context(), f.dir); err != nil {
		t.Fatal("valid versioned source rejected", err)
	}
	bundle, err := CreateFromDirectory(t.Context(), f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	sourceBefore, bundleBefore := restoreTree(t, f.dir), restoreTree(t, bundle.Path)
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	restored, err := Restore(t.Context(), bundle.Path, destination)
	if err != nil {
		t.Fatal(err)
	}
	if restored.State != "inactive" || restored.InstanceID == f.store.InstanceID() || restored.SourceInstanceID != f.store.InstanceID() {
		t.Fatal("restore did not establish a new inactive identity", restored)
	}
	db, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var copiedVersion, live int
	if err = db.QueryRow(`PRAGMA user_version`).Scan(&copiedVersion); err != nil || copiedVersion != 7 {
		t.Fatal("restore migrated the base schema", copiedVersion, err)
	}
	if err = db.QueryRow(`SELECT count(*) FROM credentials WHERE revoked<>1`).Scan(&live); err != nil || live != 0 {
		t.Fatal("restore revived copied authority", live, err)
	}
	for i, query := range queries {
		if !reflect.DeepEqual(before[i], restoreRows(t, db, query)) {
			t.Fatalf("restore changed retained connector identities or grants: %s", query)
		}
	}
	if !reflect.DeepEqual(sourceBefore, restoreTree(t, f.dir)) || !reflect.DeepEqual(bundleBefore, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection or restore modified its source")
	}
}

func TestConnectorBackupSourceRejectsRetainedAdministratorBinding(t *testing.T) {
	f, credential := connectorBackupFixture(t, 1)
	if _, err := f.store.DB().Exec(`UPDATE credentials SET is_admin=1 WHERE id=?`, credential); err != nil {
		t.Fatal(err)
	}
	backupCode(t, ValidateSource(t.Context(), f.dir), "backup_invalid")
	_, err := Create(t.Context(), f.store, f.dir, filepath.Join(t.TempDir(), "bundles"))
	backupCode(t, err, "backup_invalid")
}
