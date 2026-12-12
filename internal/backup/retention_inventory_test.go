package backup

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
	"github.com/FireController-FireDevOps/FireController/internal/retention"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func TestReviewRetentionInspectAndInactiveRestore(t *testing.T) {
	f := historyInventoryAPIFixture(t)
	ctx := t.Context()
	if err := jobs.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := reviewexec.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	var repository int64
	if err := f.store.DB().QueryRow(`SELECT github_repository_id FROM projects WHERE id=?`, f.project).Scan(&repository); err != nil {
		t.Fatal(err)
	}
	var snapshots []string
	prefix := "/api/v1/projects/" + f.project + "/reviews"
	for i, title := range []string{"Old discardable title", "Floor title", "Latest title"} {
		reply := f.request(t, http.MethodPost, prefix+"/observations", map[string]any{
			"expected_revision": i,
			"repository_id":     repository,
			"source":            "retention-fixture",
			"observed_at":       time.Now().UTC().Format(time.RFC3339Nano),
			"queue":             []map[string]any{{"number": 1, "title": title, "state": "open", "head_sha": strings.Repeat("a", 40), "base_ref": "main", "base_sha": strings.Repeat("b", 40), "ci_state": "success", "mergeability": "mergeable", "complete": true, "runs": []any{}, "attempts": []any{}}},
		})
		snapshots = append(snapshots, reply["id"].(string))
	}
	predecessor := restoreBundle(t, f)
	if err := reviews.EnsureQueueMembershipSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := reviews.MigrateQueueMembership(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := reviews.EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	var links, versions int
	if err := f.store.DB().QueryRow(`SELECT
 (SELECT count(*) FROM review_active_queue_snapshots WHERE project_id=?),
 (SELECT count(*) FROM review_active_queue_versions WHERE project_id=?)`, f.project, f.project).Scan(&links, &versions); err != nil || links != 3 || versions != 1 {
		t.Fatal("backfill did not preserve three historical reads under one shared eligibility version", links, versions, err)
	}
	if _, err := Inspect(ctx, predecessor.Path); err != nil {
		t.Fatal("preprojection signed backup no longer inspects", err)
	}
	now := time.Now().UTC()
	if _, err := f.store.DB().Exec(`UPDATE review_snapshots SET recorded_at=? WHERE project_id=? AND revision<=2`, now.Add(-31*24*time.Hour).Format(time.RFC3339Nano), f.project); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnsureIncrementalVacuum(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := retention.Config{Interval: retention.DefaultInterval, ReviewHistory: retention.DefaultHistory, JobHistory: retention.DefaultHistory, Receipts: retention.DefaultHistory, Diagnostics: retention.DefaultDiagnostics}
	report, skipped, err := retention.RunPass(ctx, f.store, cfg, now)
	if err != nil || skipped || report.Deleted["review_snapshots"] != 1 {
		t.Fatal(report, skipped, err)
	}
	var floor string
	if err = f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key=?`, core.ReviewHistoryFloorPrefix+f.project).Scan(&floor); err != nil || floor != "2" {
		t.Fatal(floor, err)
	}
	expected := backupRows(t, f.store.DB())
	bundle := restoreBundle(t, f)
	if _, err = Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	missingReadableProjection := restoreModifiedBundle(t, bundle, `DELETE FROM review_active_queue_snapshots
 WHERE snapshot_id=(SELECT snapshot_id FROM review_snapshots WHERE revision=3)`)
	_, err = Inspect(ctx, missingReadableProjection)
	backupCode(t, err, "backup_invalid")
	destination := filepath.Join(t.TempDir(), "inactive")
	result, err := Restore(ctx, bundle.Path, destination)
	if err != nil || result.State != "inactive" {
		t.Fatal(result, err)
	}
	// Inactive restore rotates instance metadata, not historical visibility.
	got := generationRead(t, destination, `SELECT key,value FROM metadata WHERE key GLOB 'retention:*' ORDER BY key`)
	if !reflect.DeepEqual(got, restoreRows(t, f.store.DB(), `SELECT key,value FROM metadata WHERE key GLOB 'retention:*' ORDER BY key`)) {
		t.Fatal("retention metadata changed on inactive restore", got)
	}
	if got := generationRead(t, destination, `SELECT s.revision, p.number
 FROM review_snapshots s JOIN review_active_queue_snapshots l ON (l.project_id,l.snapshot_id)=(s.project_id,s.snapshot_id)
 JOIN review_active_queue_positions p ON (p.project_id,p.version_id)=(l.project_id,l.version_id) ORDER BY s.revision,p.position`); !reflect.DeepEqual(got, [][]any{{int64(2), int64(1)}, {int64(3), int64(1)}}) {
		t.Fatal("projection did not follow historical floor or retain exact eligible rows on inactive restore", got)
	}
	if !reflect.DeepEqual(expected, backupRows(t, f.store.DB())) {
		t.Fatal("Inspect/Restore altered original database")
	}
	if retained := generationRead(t, destination, `SELECT revision FROM review_snapshots ORDER BY revision`); !reflect.DeepEqual(retained, [][]any{{int64(2)}, {int64(3)}}) {
		t.Fatal("unexpected restored history window", retained, snapshots)
	}
}

func TestRetentionMetadataDistinguishesCancellationFromCorruption(t *testing.T) {
	f := newRestoreFixture(t)
	if _, err := f.store.DB().Exec(`INSERT INTO metadata(key,value) VALUES('retention:last_pass','invalid')`); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	backupCode(t, validateRetentionMetadata(cancelled, f.store.DB(), 0), "backup_unavailable")
	backupCode(t, validateRetentionMetadata(t.Context(), f.store.DB(), 0), "backup_invalid")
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
