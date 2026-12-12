package reviewexec

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

var receiptSizeFixtureRegister sync.Once
var receiptSizeFixtureReads atomic.Int64

func TestEnqueueReceiptCommitsWhenOptionalReviewSizeTimesOut(t *testing.T) {
	receiptSizeFixtureRegister.Do(func() {
		sqlite.MustRegisterScalarFunction("review_receipt_test_slow_count", 0, func(_ *sqlite.FunctionContext, _ []driver.Value) (driver.Value, error) {
			receiptSizeFixtureReads.Add(1)
			time.Sleep(100 * time.Millisecond)
			return int64(1), nil
		})
	})
	f := attemptProjectionFixture(t, true)
	if _, err := f.store.DB().Exec(`DROP TABLE IF EXISTS project_presentations; CREATE TABLE project_presentations(project_id TEXT PRIMARY KEY,state_json TEXT NOT NULL);
		INSERT INTO project_presentations VALUES(?, '{"suggested_max_pr_files":80}')`, attemptProject); err != nil {
		t.Fatal(err)
	}
	// Delay only the optional aggregate in a disposable native workspace.
	if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET run_count=1 WHERE project_id=? AND number=2;
		DROP VIEW review_runs;
		CREATE VIEW review_runs AS SELECT w.project_id,w.snapshot_id,2 AS pull_number,'completed' AS outcome,review_receipt_test_slow_count() AS complete,1 AS attributable FROM review_workspace w`, attemptProject); err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("a", 40)
	scope := f.scope(t, attemptProject, f.writer, false)
	request := Request{ExpectedConfigurationRevision: 1, PullNumber: 2, Channel: "cli", HeadSHA: head}
	before := receiptSizeFixtureReads.Load()
	raw, err := f.e.Enqueue(t.Context(), scope, "optional-size", request)
	if err != nil {
		t.Fatal(err)
	}
	var got Receipt
	if err := json.Unmarshal(raw, &got); err != nil || got.ID == "" || got.State != "queued" || got.ReviewSize == nil || !got.ReviewSize.Unavailable {
		t.Fatalf("enqueue did not preserve optional unavailability: %s %v", raw, err)
	}
	if reads := receiptSizeFixtureReads.Load(); reads != before+1 {
		t.Fatalf("optional count did not execute once: %d", reads-before)
	}
	if count := attemptCount(t, f.store, `SELECT count(*) FROM review_operations WHERE state='queued'`); count != 1 {
		t.Fatal("enqueue did not commit", count)
	}
	if count := attemptCount(t, f.store, `SELECT count(*) FROM events WHERE event_type='review.requested'`); count != 1 {
		t.Fatal("request event did not commit", count)
	}
	replayed, err := f.e.Enqueue(t.Context(), scope, "optional-size", request)
	if err != nil || !bytes.Equal(raw, replayed) || receiptSizeFixtureReads.Load() != before+1 {
		t.Fatalf("receipt changed or re-queried optional sizing: %s %v", replayed, err)
	}
}
