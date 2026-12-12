package reviewexec

import (
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func TestReservationScopeHostedPerRepositoryAndPending(t *testing.T) {
	f := newAttemptFixture(t)
	f.configure(t, attemptProject, "test-capability", 0, false)
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	first := hostedAdmissionAttempt(t, f, "hosted-first-repo", "hosted", 1, attemptAnchor(attemptProject, 2))
	var err error
	first, err = f.e.Advance(t.Context(), attemptProject, first.ID, first.Revision, "active", "posted", "101")
	if err != nil {
		t.Fatal(err)
	}
	before := attemptState(t, f, first)
	blocked := f.enqueue(t, attemptProject, "hosted-same-repo", "hosted", 4, 1)
	independent := f.enqueue(t, otherAttemptProject, "hosted-other-repo", "hosted", 2, 1)
	pending, err := f.e.pending(t.Context())
	if err != nil || len(pending) != 1 || pending[0].ID != independent.ID {
		t.Fatalf("other repository hidden by account reservation: %+v %v", pending, err)
	}
	_, err = f.e.StartAttempt(t.Context(), attemptProject, blocked.ID)
	attemptCode(t, err, "review_busy")
	second := f.start(t, otherAttemptProject, independent)
	anchor := attemptAnchor(otherAttemptProject, 2)
	intent, err := reviewprovider.HostedTriggerBody(reviewprovider.HostedTriggerIntent{OperationID: second.OperationID, AttemptID: second.ID, HeadSHA: anchor.CandidateSHA})
	if err != nil {
		t.Fatal(err)
	}
	second, err = f.e.Admit(t.Context(), otherAttemptProject, second.ID, second.Revision, anchor, intent)
	if err != nil || second.State != "posting" {
		t.Fatal("independent Hosted admission", second, err)
	}
	if before != attemptState(t, f, first) || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 2 {
		t.Fatal("original active reservation changed")
	}
	// The physical constraint independently enforces the exact target, not just
	// the transaction's precheck. A failed write preserves the original rows.
	reservations := snapshotTable(t, f, "review_execution_reservations")
	for _, statement := range []string{
		`UPDATE review_execution_reservations SET repository_id=801,account='different-account' WHERE attempt_id=?`,
	} {
		if _, err := f.store.DB().Exec(statement, second.ID); err == nil {
			t.Fatal("reservation constraint accepted duplicate capacity or target")
		}
		if snapshotTable(t, f, "review_execution_reservations") != reservations {
			t.Fatal("constraint failure changed reservations")
		}
	}
	// A different account cannot acquire the same external target.
	f.configure(t, attemptProject, "other-account", 1, false)
	_, err = f.e.Enqueue(t.Context(), f.scope(t, attemptProject, f.writer, false), "hosted-exact-target-other-account", Request{ExpectedConfigurationRevision: 2, PullNumber: 2, Channel: "hosted", HeadSHA: strings.Repeat("a", 40)})
	requirePendingRequest(t, err, first.OperationID)
	// A separate account can use another target alongside the second repo's
	// reservation, without changing the first project's retained queued order.
	f.configure(t, otherAttemptProject, "other-account", 1, false)
	f.start(t, otherAttemptProject, f.enqueue(t, otherAttemptProject, "hosted-other-account-other-target", "hosted", 4, 2))
}

func TestReservationScopeCLIStillGlobalAcrossRepositories(t *testing.T) {
	f := newAttemptFixture(t)
	f.configure(t, attemptProject, "test-capability", 0, false)
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	first := f.start(t, attemptProject, f.enqueue(t, attemptProject, "cli-first-repo", "cli", 2, 1))
	queued := f.enqueue(t, otherAttemptProject, "cli-other-repo", "cli", 4, 1)
	before := attemptState(t, f, first)
	_, err := f.e.StartAttempt(t.Context(), otherAttemptProject, queued.ID)
	attemptCode(t, err, "review_busy")
	pending, err := f.e.pending(t.Context())
	if err != nil || len(pending) != 0 || before != attemptState(t, f, first) {
		t.Fatal("CLI account scope changed", pending, err)
	}
	f.configure(t, otherAttemptProject, "other-account", 1, false)
	otherScope := f.scope(t, otherAttemptProject, f.other, false)
	original := bindingOperation(t, f, otherScope, queued.ID)
	if _, err := f.e.ControlOperation(t.Context(), otherScope, "replace-original-account-intent", queued.ID, OperationControl{ExpectedRevision: original.Revision, Action: "cancel"}); err != nil {
		t.Fatal(err)
	}
	second := f.start(t, otherAttemptProject, f.enqueue(t, otherAttemptProject, "cli-other-account", "cli", 4, 2))
	// Schema twelve bounds parallel CLI runs by admission accounting rather
	// than a physical one-run account constraint.
	_ = second
}
func TestReservationScopeHostedConfirmedRunReleasesAccount(t *testing.T) {
	f := newAttemptFixture(t)
	f.configure(t, attemptProject, "test-capability", 0, false)
	first := hostedAdmissionAttempt(t, f, "hosted-confirmed-first", "hosted", 1, attemptAnchor(attemptProject, 2))
	var err error
	first, err = f.e.Advance(t.Context(), attemptProject, first.ID, first.Revision, "active", "posted", "101")
	if err != nil {
		t.Fatal(err)
	}
	next := f.enqueue(t, attemptProject, "hosted-confirmed-next", "hosted", 4, 1)
	_, err = f.e.StartAttempt(t.Context(), attemptProject, next.ID)
	attemptCode(t, err, "review_busy")
	now := time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano)
	if err = f.e.RecordActivityEvidence(t.Context(), attemptProject, first.ID, ActivityEvidence{AttemptID: first.ID, HeadSHA: strings.Repeat("a", 40), Kind: "hosted_check_observed", ObservedAt: now, TriggerID: "101", CheckRunID: 7, CheckStartedAt: now}); err != nil {
		t.Fatal(err)
	}
	pending, err := f.e.pending(t.Context())
	if err != nil || len(pending) != 1 || pending[0].ID != next.ID {
		t.Fatalf("confirmed running review still hides the next PR: %+v %v", pending, err)
	}
	f.start(t, attemptProject, next)
}
