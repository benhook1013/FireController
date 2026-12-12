package backup

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	sqlite3 "modernc.org/sqlite/lib"
)

type coordinationReadFailure int

func (e coordinationReadFailure) Error() string { return "synthetic SQLite read failure" }
func (e coordinationReadFailure) Code() int     { return int(e) }

func TestCoordinationImportInventoryErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{fmt.Errorf("while reading: %w", coordinationReadFailure(sqlite3.SQLITE_IOERR_READ)), "backup_unavailable"},
		{coordinationReadFailure(sqlite3.SQLITE_CORRUPT), "backup_invalid"},
		{core.Fail("coordination_import_conflict", "synthetic mapping mismatch", 409), "backup_invalid"},
	} {
		var failure *core.Error
		if err := coordinationImportInventoryError(t.Context(), tc.err); !errors.As(err, &failure) || failure.Code != tc.code {
			t.Fatalf("classification %v: got %v, want %s", tc.err, err, tc.code)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, want := coordinationImportInventoryError(ctx, coordinationReadFailure(sqlite3.SQLITE_IOERR_READ)), checkContext(ctx); !errors.Is(got, want) && got.Error() != want.Error() {
		t.Fatalf("cancellation: got %v, want %v", got, want)
	}
}
