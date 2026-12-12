package reviewexec

import (
	"net/http"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func TestCLIExitTimestampBoundsOnAdmittedAttempt(t *testing.T) {
	f, a, _ := cliPublicationFixture(t, 0, "completed")
	var boundary string
	if err := f.store.DB().QueryRow(`SELECT created_at FROM review_execution_transitions WHERE attempt_id=? AND state='active'`, a.ID).Scan(&boundary); err != nil {
		t.Fatal(err)
	}
	admitted, err := time.Parse(time.RFC3339Nano, boundary)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		at   time.Time
	}{
		{"zero", time.Time{}},
		{"before-admission", admitted.Add(-time.Nanosecond)},
		{"future", time.Now().Add(time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := f.e.RecordCLIProcessExit(t.Context(), a.ProjectID, a.ID, tc.at)
			attemptCode(t, err, "validation_failed")
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=? AND execution_ended_at=''`, a.ID) != 1 {
				t.Fatal("rejected exit changed the exact reservation")
			}
		})
	}
	if err := f.e.RecordCLIProcessExit(t.Context(), a.ProjectID, a.ID, admitted); err != nil {
		t.Fatal(err)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=? AND execution_ended_at=?`, a.ID, boundary) != 1 {
		t.Fatal("admission-boundary exit proof was not retained")
	}
}

func TestRecoverInvalidCLIProjectionUpdatesAlreadyPublishedRun(t *testing.T) {
	f, a, old, input := invalidProjectionFixture(t)
	mux := http.NewServeMux()
	reviews.Register(mux, f.store)
	f.handler = mux
	if _, err := f.e.PublishEvidence(t.Context(), a.ProjectID, old.ID, cliPublicationPull(old.Anchor.PullNumber)); err != nil {
		t.Fatal(err)
	}
	before := cliPublicationDetail(t, f, old.Anchor.PullNumber, old.ID)
	if before.Run.Complete || before.Run.Outcome != "uncertain" || len(before.Findings) != 0 {
		t.Fatal("fixture did not publish an empty uncertain run", before.Run)
	}
	if _, err := f.e.RecoverInvalidCLIProjection(t.Context(), a.ProjectID, a.ID, a.Revision, input); err != nil {
		t.Fatal(err)
	}
	after := cliPublicationDetail(t, f, old.Anchor.PullNumber, old.ID)
	if after.Run.ID != before.Run.ID || after.Run.SourceRunID != old.ID || !after.Run.Complete || after.Run.Outcome != "completed" || len(after.Findings) != 1 || after.Run.Found != 1 || after.Findings[0].Detail != input.Review.Findings[0].Detail {
		t.Fatal("existing published run did not converge on recovered evidence", after.Run)
	}
	if _, err := f.e.RecoverInvalidCLIProjection(t.Context(), a.ProjectID, a.ID, a.Revision, input); err != nil {
		t.Fatal(err)
	}
	if replay := cliPublicationDetail(t, f, old.Anchor.PullNumber, old.ID); replay.SnapshotID != after.SnapshotID || replay.Revision != after.Revision {
		t.Fatal("exact reparse replay changed the already corrected published run")
	}
}

func TestRetainedCompleteCLIWaitsForTrustedExit(t *testing.T) {
	f, a, _ := cliPublicationFixture(t, 0, "completed")
	_, err := f.e.Advance(t.Context(), a.ProjectID, a.ID, a.Revision, "uncertain", "execution_interrupted", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.RecoverRetainedCLI(t.Context(), "test-capability"); err != nil {
		t.Fatal(err)
	}
	if got := attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts WHERE id=? AND state='uncertain'`, a.ID); got != 1 {
		t.Fatal("complete capture released reservation without process exit", got)
	}
	if got := attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, a.ID); got != 1 {
		t.Fatal("reservation not retained", got)
	}
	if err := f.e.RecordCLIProcessExit(t.Context(), a.ProjectID, a.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := f.e.RecoverRetainedCLI(t.Context(), "test-capability"); err != nil {
			t.Fatal(err)
		}
	}
	if got := attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts WHERE id=? AND state='completed'`, a.ID); got != 1 {
		t.Fatal("trusted exit did not allow recovery", got)
	}
}
