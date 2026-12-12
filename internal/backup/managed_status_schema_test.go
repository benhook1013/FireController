package backup

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestManagedStatusPreservesRecoveryAndPathRefusals(t *testing.T) {
	f, m := newManagedFixture(t, 1)
	if reports := runManaged(t, m, 1); len(reports) != 0 {
		t.Fatal(reports)
	}
	prior, err := ReadStatus(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "inactive")
	if _, err = Restore(t.Context(), prior.LastSuccess.Path, destination); err != nil {
		t.Fatal(err)
	}
	// A fully valid inactive copy remains refused; reporting cannot activate it.
	before := restoreTree(t, destination)
	_, err = ReadStatus(t.Context(), destination)
	backupCode(t, err, "restore_inactive")
	var inactive *core.Error
	if !errors.As(err, &inactive) || inactive.Status != http.StatusConflict || !strings.Contains(inactive.Message, "restore-activate") {
		t.Fatal("inactive status lacks activation guidance and conflict status", err)
	}
	if !reflect.DeepEqual(before, restoreTree(t, destination)) {
		t.Fatal("status changed inactive restore")
	}
	wrong := filepath.Join(t.TempDir(), "absent")
	_, err = ReadStatus(t.Context(), wrong)
	backupCode(t, err, "backup_invalid")
	if _, err = os.Lstat(wrong); !os.IsNotExist(err) {
		t.Fatal("status initialized wrong path")
	}
	for _, key := range []string{"instance_id", "signing_key"} {
		var original string
		if err = f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key=?`, key).Scan(&original); err != nil {
			t.Fatal(err)
		}
		if _, err = f.store.DB().Exec(`UPDATE metadata SET value='malformed' WHERE key=?`, key); err != nil {
			t.Fatal(err)
		}
		rows := backupRows(t, f.store.DB())
		_, err = ReadStatus(t.Context(), f.dir)
		backupCode(t, err, "backup_invalid")
		if !reflect.DeepEqual(rows, backupRows(t, f.store.DB())) {
			t.Fatal("status repaired invalid installation identity")
		}
		if _, err = f.store.DB().Exec(`UPDATE metadata SET value=? WHERE key=?`, original, key); err != nil {
			t.Fatal(err)
		}
	}
}
