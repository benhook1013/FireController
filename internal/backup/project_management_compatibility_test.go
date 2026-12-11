package backup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectManagementBackupRejectsResealedAuthorityCorruption(t *testing.T) {
	for _, statement := range []string{
		`PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql=sql || replace(hex(zeroblob(8192)),'0',' ') WHERE name='grants'; PRAGMA writable_schema=OFF`,
		`DELETE FROM metadata WHERE key='schema:project_management'`,
		`PRAGMA ignore_check_constraints=ON; UPDATE grants SET can_manage=0.5; PRAGMA ignore_check_constraints=OFF`,
		`PRAGMA foreign_keys=OFF; UPDATE grants SET credential_id='missing'; PRAGMA foreign_keys=ON`,
	} {
		t.Run(statement, func(t *testing.T) {
			f := newRestoreFixture(t)
			bundle := restoreBundle(t, f)
			mutateBundleSQL(t, bundle.Path, statement)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			dest := filepath.Join(t.TempDir(), "must-not-exist")
			_, err = Restore(t.Context(), bundle.Path, dest)
			backupCode(t, err, "backup_invalid")
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatal("target written before validation", err)
			}
		})
	}
}
