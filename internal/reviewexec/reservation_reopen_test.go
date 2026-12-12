package reviewexec

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviews"
)

func TestReviewReservationReopenRetainsHostedAndPendingCLI(t *testing.T) {
	f := newAttemptFixture(t)
	ctx := t.Context()
	if err := reviews.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	f.configure(t, attemptProject, "test-capability", 0, false)
	hosted := f.start(t, attemptProject, f.enqueue(t, attemptProject, "initial-hosted", "hosted", 2, 1))
	anchor := attemptAnchor(attemptProject, 2)
	anchor.ParentSHA = anchor.BaseSHA
	intent, err := reviewprovider.HostedTriggerBody(reviewprovider.HostedTriggerIntent{OperationID: hosted.OperationID, AttemptID: hosted.ID, HeadSHA: anchor.CandidateSHA})
	if err != nil {
		t.Fatal(err)
	}
	hosted, err = f.e.Admit(ctx, attemptProject, hosted.ID, hosted.Revision, anchor, intent)
	if err != nil {
		t.Fatal(err)
	}

	hosted, err = f.e.Advance(ctx, attemptProject, hosted.ID, hosted.Revision, "active", "trigger_recorded", "101")
	if err != nil {
		t.Fatal(err)
	}

	started := f.start(t, attemptProject, f.enqueue(t, attemptProject, "reopen-cli-active", "cli", 2, 1))
	if err := admitReopenWithAllowance(t, f, started, attemptProject, 2, 3); err != nil {
		t.Fatal(err)
	}
	if err := f.e.RecordCLIProcessExit(ctx, attemptProject, started.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	pending := f.enqueue(t, otherAttemptProject, "reopen-cli-pending", "cli", 4, 1)
	var dbPath string
	if err = f.store.DB().QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&dbPath); err != nil || dbPath == "" {
		t.Fatal(dbPath, err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(ctx, filepath.Dir(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	e, err := New(store, attemptCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	if attemptCount(t, store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=? AND action_class='hosted' AND execution_ended_at=''`, hosted.ID) != 1 {
		t.Fatal("hosted lost reservation")
	}
	if attemptCount(t, store, `SELECT count(*) FROM review_execution_attempts WHERE id=? AND state IN('active','uncertain') AND external_id='101'`, hosted.ID) != 1 {
		t.Fatal("hosted lost original external attribution")
	}
	if attemptCount(t, store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=? AND action_class='cli' AND execution_ended_at<>''`, started.ID) != 1 {
		t.Fatal("CLI lost prior exit proof or released its PR")
	}
	if attemptCount(t, store, `SELECT count(*) FROM review_operations WHERE id=? AND state='queued' AND attempt_id=''`, pending.ID) != 1 {
		t.Fatal("pending CLI changed on reopen")
	}
	if _, err = e.StartAttempt(ctx, otherAttemptProject, pending.ID); err != nil {
		t.Fatal("ended process did not free its account capacity", err)
	}
	if attemptCount(t, store, `SELECT count(*) FROM review_execution_reservations WHERE action_class='hosted'`) != 1 {
		t.Fatal("independent CLI claim changed Hosted custody")
	}
}
func admitReopenWithAllowance(t *testing.T, f *attemptFixture, a Attempt, project string, pull, remaining int64) error {
	t.Helper()
	anchor := attemptAnchor(project, pull)
	anchor.ParentSHA = anchor.BaseSHA
	if err := f.e.RecordCLIAllowance(t.Context(), project, a.ID, 1, CLIAllowanceObservation{Anchor: anchor, ObservedAt: stamp(), Remaining: remaining, Limit: 3, RollingWindowMS: 3600000, ChangedFiles: 1}); err != nil {
		t.Fatal(err)
	}
	_, err := f.e.Admit(t.Context(), project, a.ID, a.Revision, anchor, "")
	return err
}
