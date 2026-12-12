package backup

import (
	"context"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/retention"
)

func TestRetentionMetadataDistinguishesCancellationFromCorruption(t *testing.T) {
	f := newRestoreFixture(t)
	if _, err := f.store.DB().Exec(`INSERT INTO metadata(key,value) VALUES('retention:last_pass','invalid')`); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	backupCode(t, validateRetentionMetadata(cancelled, f.store.DB()), "backup_unavailable")
	backupCode(t, validateRetentionMetadata(t.Context(), f.store.DB()), "backup_invalid")
}

// A live retention pass that pruned superseded Hosted captures reports them;
// that report must not make the source invalid for startup or backup.
func TestRetentionReportAcceptsHostedCapturePrune(t *testing.T) {
	report := `{"started_at":"2026-12-04T10:38:31.823613242Z","finished_at":"2026-12-04T10:38:36.097079283Z","dry_run":false,"deleted":{"events":9,"hosted_capture_files":5861},"error":""}`
	if !validRetentionReport(report) {
		t.Fatal("hosted capture prune report refused")
	}
}

// Writer/validator drift guard (outage 4 Dec 2026): whatever a real
// maintenance pass records must still pass the daemon's startup source
// validation. Run a pass that reports every optional step, then validate the
// live source exactly as startup does.
func TestRetentionPassRecordPassesStartupSourceValidation(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	cfg := retention.Config{Interval: retention.DefaultInterval, ReviewHistory: retention.DefaultHistory, JobHistory: retention.DefaultHistory, Receipts: retention.DefaultHistory, Diagnostics: retention.DefaultDiagnostics,
		Captures: func(context.Context, time.Time) (int64, error) { return 3, nil }}
	report, skipped, err := retention.RunPass(ctx, f.store, cfg, time.Now().UTC())
	if err != nil || skipped || report.Error != "" || report.Deleted["hosted_capture_files"] != 3 {
		t.Fatal(report, skipped, err)
	}
	if err := ValidateSource(ctx, f.dir); err != nil {
		t.Fatal("a recorded maintenance pass made the source invalid for startup", err)
	}
	if err := StartupGuard(ctx, f.store); err != nil {
		t.Fatal("a recorded maintenance pass failed the startup guard", err)
	}
}
