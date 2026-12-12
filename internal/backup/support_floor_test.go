package backup

import (
	"testing"
)

func backupFloorSourceTree(t *testing.T, source string) map[string]string {
	t.Helper()
	files := restoreTree(t, source)
	// An SQLite WAL reader can materialize the shared-memory index and an
	// empty WAL at open. Keep the main database and any WAL data in the check.
	delete(files, "firecontroller.sqlite-shm")
	if files["firecontroller.sqlite-wal"] == "" {
		delete(files, "firecontroller.sqlite-wal")
	}
	return files
}
