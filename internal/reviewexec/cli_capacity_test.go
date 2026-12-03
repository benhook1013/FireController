package reviewexec

import (
	"errors"
	"testing"
)

func parallelCLIFixture(t *testing.T, limit int) (*attemptFixture, []Attempt) {
	t.Helper()
	f := newAttemptFixture(t)
	var err error
	if f.e, err = New(f.store, attemptCapabilities, WithCLIParallelLimit(limit)); err != nil {
		t.Fatal(err)
	}
	f.configure(t, attemptProject, "test-capability", 0, false)
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	first := f.start(t, attemptProject, f.enqueue(t, attemptProject, "parallel-a", "cli", 2, 1))
	second := f.start(t, otherAttemptProject, f.enqueue(t, otherAttemptProject, "parallel-b", "cli", 4, 1))
	return f, []Attempt{first, second}
}

func admitWithAllowance(t *testing.T, f *attemptFixture, a Attempt, project string, pull, remaining int64) error {
	t.Helper()
	anchor := attemptAnchor(project, pull)
	anchor.ParentSHA = anchor.BaseSHA
	if err := f.e.RecordCLIAllowance(t.Context(), project, a.ID, 1, CLIAllowanceObservation{Anchor: anchor, ObservedAt: stamp(), Remaining: remaining, Limit: 3, RollingWindowMS: 3600000, ChangedFiles: 1}); err != nil {
		t.Fatal(err)
	}
	_, err := f.e.Admit(t.Context(), project, a.ID, a.Revision, anchor, "")
	return err
}

func TestParallelCLIRunsShareObservedAllowance(t *testing.T) {
	f, attempts := parallelCLIFixture(t, 3)
	if err := admitWithAllowance(t, f, attempts[0], attemptProject, 2, 2); err != nil {
		t.Fatal(err)
	}
	if err := admitWithAllowance(t, f, attempts[1], otherAttemptProject, 4, 2); err != nil {
		t.Fatal("second PR blocked despite allowance", err)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE action_class='cli' AND execution_ended_at=''`) != 2 {
		t.Fatal("parallel runs not both live")
	}
}

func TestParallelCLIAdmissionRespectsLastAllowance(t *testing.T) {
	f, attempts := parallelCLIFixture(t, 3)
	if err := admitWithAllowance(t, f, attempts[0], attemptProject, 2, 1); err != nil {
		t.Fatal(err)
	}
	attemptCode(t, admitWithAllowance(t, f, attempts[1], otherAttemptProject, 4, 1), CLICapacityBusyReason)
	// The supervisor returns the unused preparation to its queue.
	if _, err := f.e.Advance(t.Context(), otherAttemptProject, attempts[1].ID, attempts[1].Revision, "held", CLICapacityBusyReason, ""); err != nil {
		t.Fatal(err)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_operations WHERE attempt_id='' AND state='queued' AND reason=?`, CLICapacityBusyReason) != 1 {
		t.Fatal("busy request not requeued")
	}
	free, err := f.e.cliAccountFree(t.Context(), f.store.DB(), "coderabbit", attempts[0].Account)
	if err != nil || free != 0 {
		t.Fatal("spent allowance offered again", free, err)
	}
}

func TestParallelCLILimitBoundsLiveRuns(t *testing.T) {
	f, attempts := parallelCLIFixture(t, 2)
	free, err := f.e.cliAccountFree(t.Context(), f.store.DB(), "coderabbit", attempts[0].Account)
	if err != nil || free != 0 {
		t.Fatal("limit not applied to live preparations", free, err)
	}
	g, _ := parallelCLIFixture(t, 3)
	if free, err = g.e.cliAccountFree(t.Context(), g.store.DB(), "coderabbit", attempts[0].Account); err != nil || free != 1 {
		t.Fatal("remaining parallel slot hidden", free, err)
	}
}

func TestParallelCLICapacityBusyRetainsHistoricalProjection(t *testing.T) {
	f := attemptProjectionFixture(t, true)
	WithCLIParallelLimit(3)(f.e)
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	first := f.start(t, otherAttemptProject, f.enqueue(t, otherAttemptProject, "history-busy-donor", "cli", 4, 1))
	receipt := f.enqueue(t, attemptProject, "history-busy", "cli", 2, 1)
	second := f.start(t, attemptProject, receipt)
	if err := admitWithAllowance(t, f, first, otherAttemptProject, 4, 1); err != nil {
		t.Fatal(err)
	}
	attemptCode(t, admitWithAllowance(t, f, second, attemptProject, 2, 1), CLICapacityBusyReason)
	before, err := readOperation(t.Context(), f.store.DB(), attemptProject, receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	original, err := readCLIAllowanceRecord(t.Context(), f.store.DB(), before, second)
	if err != nil || original.Observation.Remaining != 1 {
		t.Fatal("missing original allowance", err)
	}
	second, err = f.e.Advance(t.Context(), attemptProject, second.ID, second.Revision, "held", CLICapacityBusyReason, "")
	if err != nil {
		t.Fatal("atomic native projection blocked requeue", err)
	}
	_, display := projectedAttempt(t, f, second)
	assertProjectedTimes(t, f, second, display, true)
	if display.Reason != CLICapacityBusyReason || display.SourceRunID != "" {
		t.Fatal("projected busy prepare lost history or implied dispatch", display)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, second.ID) != 0 {
		t.Fatal("detached attempt retains capacity")
	}
	after, err := readOperation(t.Context(), f.store.DB(), attemptProject, receipt.ID)
	if err != nil || after.State != "queued" || after.AttemptID != "" {
		t.Fatal("busy attempt did not detach", after, err)
	}
	checkSnapshot := func() {
		t.Helper()
		tx, err := f.store.DB().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := ValidateOperationWaitsSnapshot(t.Context(), tx); err != nil {
			t.Fatal("busy history not valid in snapshot", err)
		}
	}
	checkHistory := func(operation Operation) {
		t.Helper()
		retained, err := readCLIAllowanceRecord(t.Context(), f.store.DB(), operation, second)
		if err != nil || retained != original {
			t.Fatal("detached original observation changed", err)
		}
	}
	checkSnapshot()
	checkHistory(after)
	if _, err := f.e.PublishAttempt(t.Context(), attemptProject, second.ID, nil); err != nil {
		t.Fatal("historical projection replay failed", err)
	}
	first, err = readAttempt(t.Context(), f.store.DB(), otherAttemptProject, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Advance(t.Context(), otherAttemptProject, first.ID, first.Revision, "failed", "review_command_failed", ""); err != nil {
		t.Fatal(err)
	}
	next := f.start(t, attemptProject, receipt)
	current, err := readOperation(t.Context(), f.store.DB(), attemptProject, receipt.ID)
	if err != nil || next.ID == second.ID || current.AttemptID != next.ID {
		t.Fatal("new preparation did not get independent ownership", current, err)
	}
	if _, err := readCLIAllowanceRecord(t.Context(), f.store.DB(), current, next); !errors.Is(err, errAllowanceObservationAbsent) {
		t.Fatal("current attempt reused historical proof", err)
	}
	anchor := attemptAnchor(attemptProject, 2)
	anchor.ParentSHA = anchor.BaseSHA
	if err := f.e.RecordCLIAllowance(t.Context(), attemptProject, next.ID, next.Revision, CLIAllowanceObservation{Anchor: anchor, ObservedAt: stamp(), Remaining: 2, Limit: 3, RollingWindowMS: 3600000, ChangedFiles: 1}); err != nil {
		t.Fatal(err)
	}
	fresh, err := readCLIAllowanceRecord(t.Context(), f.store.DB(), current, next)
	if err != nil || fresh.Observation.Remaining != 2 || fresh.AttemptID != next.ID {
		t.Fatal("current allowance attribution changed", fresh, err)
	}
	checkHistory(current)
	checkSnapshot()
}

func TestParallelCLICapacityBusyAllowsNoObservation(t *testing.T) {
	f, attempts := parallelCLIFixture(t, 2)
	if err := admitWithAllowance(t, f, attempts[0], attemptProject, 2, 2); err != nil {
		t.Fatal(err)
	}
	// Model a tighter configured parallel limit at admission after both
	// preparations were already reserved. The check refuses before allowance.
	WithCLIParallelLimit(1)(f.e)
	a := attempts[1]
	_, err := f.e.Admit(t.Context(), otherAttemptProject, a.ID, a.Revision, attemptAnchor(otherAttemptProject, 4), "")
	attemptCode(t, err, CLICapacityBusyReason)
	if _, err := f.e.Advance(t.Context(), otherAttemptProject, a.ID, a.Revision, "held", CLICapacityBusyReason, ""); err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := ValidateOperationWaitsSnapshot(t.Context(), tx); err != nil {
		t.Fatal("parallel-limit history should not require a provider observation", err)
	}
}
