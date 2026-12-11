package backup

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
)

func TestJobsInventoryOperationalReadFailureIsUnavailable(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	tx, err := f.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// A completed transaction can no longer perform a read even while the
	// caller's context is healthy. This is not evidence of invalid data.
	if err := validateJobSummaryRows(ctx, tx); !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("summary read lost operational error: %v", err)
	}
	requireCode := func(err error, want string) {
		t.Helper()
		var typed *core.Error
		if !errors.As(err, &typed) || typed.Code != want {
			t.Fatalf("error %v want %s", err, want)
		}
	}
	requireCode(validateJobsOwnedRows(ctx, tx, map[string]int{"jobs": 7}), "backup_unavailable")
	requireCode(validateJobsOwnedSchema(ctx, tx, map[string]int{"jobs": 7}), "backup_unavailable")
	requireCode(validateDomainPhysicalSchemaMode(ctx, tx, true, jobs.BackupOwnedMigrationSQL(9), false, jobsInventoryReadError, "job_blockers"), "backup_unavailable")
	requireCode(validateUnifiedJobProgressPhysicalSchema(ctx, tx, true), "backup_unavailable")
	requireCode(validateJobsWorkerStatusIndex(ctx, tx, 10), "backup_unavailable")
	requireCode(jobsInventoryReadError(ctx, invalid()), "backup_invalid")
	requireCode(jobsInventoryReadError(ctx, core.Fail("storage_unavailable", "invalid retained job", 500)), "backup_invalid")
}
