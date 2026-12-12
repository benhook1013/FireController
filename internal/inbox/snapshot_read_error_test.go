package inbox

import (
	"fmt"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	sqlite3 "modernc.org/sqlite/lib"
)

type snapshotSQLiteError int

func (e snapshotSQLiteError) Error() string { return "simulated snapshot read error" }
func (e snapshotSQLiteError) Code() int     { return int(e) }

func TestSnapshotReadUnavailableClassification(t *testing.T) {
	for _, code := range []int{sqlite3.SQLITE_IOERR, sqlite3.SQLITE_BUSY, sqlite3.SQLITE_BUSY_SNAPSHOT,
		sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_INTERRUPT, sqlite3.SQLITE_NOMEM,
		sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_FULL} {
		err := fmt.Errorf("snapshot read: %w", snapshotSQLiteError(code))
		if !IsSnapshotReadUnavailable(err) || !IsSnapshotReadUnavailable(normalizeInboxSchemaReadError(err)) {
			t.Errorf("operational SQLite code %d lost its unavailable classification", code)
		}
	}
	for _, err := range []error{snapshotSQLiteError(sqlite3.SQLITE_CORRUPT),
		snapshotSQLiteError(sqlite3.SQLITE_NOTADB), snapshotSQLiteError(sqlite3.SQLITE_ERROR),
		core.Fail("storage_unavailable", "Stored assignment witness contradicts the event.", 500)} {
		if IsSnapshotReadUnavailable(err) {
			t.Errorf("invalid snapshot evidence mislabeled unavailable: %v", err)
		}
	}
}
