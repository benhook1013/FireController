package backup

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
)

func TestOperationListIndexBackupRemainsReadOnly(t *testing.T) {
	store, dir := historyInventoryFixture(t)
	if err := reviewexec.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	before := backupRows(t, store.DB())
	bundle, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, backupRows(t, store.DB())) {
		t.Fatal("backup validation changed source")
	}
	var retained string
	if err := store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_execution_indexes'`).Scan(&retained); err != nil || retained != "3" {
		t.Fatal("backup inspection migrated source", retained, err)
	}
}

func TestOperationListIndexBackupRejectsWeakenedSourceRefusalConstraint(t *testing.T) {
	store, dir := historyInventoryFixture(t)
	if err := reviewexec.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=replace(sql,'<=512','<=513') WHERE name='review_execution_transitions'; PRAGMA writable_schema=OFF;`); err != nil {
		t.Fatal(err)
	}
	before := backupRows(t, store.DB())
	_, err := Create(t.Context(), store, dir, filepath.Join(t.TempDir(), "bundles"))
	backupCode(t, err, "backup_invalid")
	if !reflect.DeepEqual(before, backupRows(t, store.DB())) {
		t.Fatal("rejected backup changed source")
	}
}
