package backup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestManagedDisabledStillRequiresInstallationGuards(t *testing.T) {
	for _, scenario := range []string{"incomplete", "inactive", "different_store"} {
		t.Run(scenario, func(t *testing.T) {
			f := newRestoreFixture(t)
			store := f.store
			code := "restore_inactive"
			switch scenario {
			case "incomplete":
				if err := os.WriteFile(filepath.Join(f.dir, restoreMarker), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "inactive":
				if _, err := f.store.DB().Exec(`INSERT INTO metadata(key,value) VALUES('restore:state','inactive')`); err != nil {
					t.Fatal(err)
				}
			case "different_store":
				store, code = newRestoreFixture(t).store, "backup_invalid"
			}
			_, err := NewManager(store, f.dir, ScheduleConfig{})
			backupCode(t, err, code)
		})
	}
}
