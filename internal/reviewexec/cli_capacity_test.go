package reviewexec

import (
	"errors"
	"testing"
	"time"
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

func TestParallelCLIStaleForecastOffersOneUnusedPreparation(t *testing.T) {
	f := newAttemptFixture(t)
	WithCLIParallelLimit(3)(f.e)
	f.configure(t, attemptProject, "test-capability", 0, false)
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	live := f.start(t, attemptProject, f.enqueue(t, attemptProject, "occupied-cli", "cli", 2, 1))
	if err := admitWithAllowance(t, f, live, attemptProject, 2, 1); err != nil {
		t.Fatal(err)
	}
	next := f.enqueue(t, otherAttemptProject, "refresh-cli", "cli", 4, 1)
	clock := time.Now().UTC().Add(2 * time.Minute)
	// Advance only the local forecast clock. No provider work or execution
	// transition is involved in refreshing the preparation opportunity.
	f.e.schedulingNow = func() time.Time { return clock }
	free, err := f.e.cliAccountFree(t.Context(), f.store.DB(), live.Provider, live.Account)
	if err != nil || free != 1 {
		t.Fatalf("stale forecast did not offer exactly one preparation: %d %v", free, err)
	}
	preparing := f.start(t, otherAttemptProject, next)
	free, err = f.e.cliAccountFree(t.Context(), f.store.DB(), live.Provider, live.Account)
	if err != nil || free > 0 {
		t.Fatalf("an attached preparation did not coalesce refresh: %d %v", free, err)
	}
	// Both original ownership and the new unused state are durable.
	original, err := readAttempt(t.Context(), f.store.DB(), attemptProject, live.ID)
	if err != nil || original.State != "active" || preparing.State != "preparing" {
		t.Fatalf("forecast changed execution authority: %s %s %v", original.State, preparing.State, err)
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

func TestParallelCLIRespectsOnlyBoundPreselectionAllowance(t *testing.T) {
	f, attempts := parallelCLIFixture(t, 3)
	first, second := attempts[0], attempts[1]
	if err := admitWithAllowance(t, f, first, attemptProject, 2, 3); err != nil {
		t.Fatal(err)
	}
	anchor := attemptAnchor(otherAttemptProject, 4)
	anchor.ParentSHA = anchor.BaseSHA
	// Keep the live run's valid positive observation and a newer authentic
	// zero observation, then damage only the latter's retained owner.
	time.Sleep(2 * time.Millisecond)
	if err := f.e.RecordCLIAllowance(t.Context(), otherAttemptProject, second.ID, 1, CLIAllowanceObservation{
		Anchor: anchor, ObservedAt: stamp(), Remaining: 2, Limit: 3, RollingWindowMS: 3600000, ChangedFiles: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE review_cli_preflight SET body_json=json_set(body_json,'$.operation_id','other-operation','$.observation.remaining',0) WHERE attempt_id=?`, second.ID); err != nil {
		t.Fatal(err)
	}
	free, err := f.e.cliAccountFree(t.Context(), f.store.DB(), first.Provider, first.Account)
	if err != nil || free != 1 {
		t.Fatalf("damaged peer allowance blocked a free preparation: free=%d err=%v", free, err)
	}
	// The soft capacity forecast does not make the damaged attempt admissible.
	if _, err := f.e.Admit(t.Context(), otherAttemptProject, second.ID, second.Revision, anchor, ""); !storedAllowanceUnavailable(err) {
		t.Fatalf("damaged attached allowance became authoritative: %v", err)
	}
}

func TestParallelCLIConsumptionSurvivesProcessExitAndSettlement(t *testing.T) {
	f, attempts := parallelCLIFixture(t, 3)
	first := attempts[0]
	if err := admitWithAllowance(t, f, first, attemptProject, 2, 3); err != nil {
		t.Fatal(err)
	}
	var text string
	if err := f.store.DB().QueryRow(`SELECT created_at FROM review_execution_transitions WHERE attempt_id=? AND reason='admitted'`, first.ID).Scan(&text); err != nil {
		t.Fatal(err)
	}
	admitted, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := admitted.Add(time.Second)
	f.e.attemptNow = func() time.Time { return snapshot.Add(time.Second) }
	countAt := func(at time.Time, want int64) {
		t.Helper()
		count, err := cliAdmittedSince(t.Context(), f.store.DB(), first.Provider, first.Account, "", at)
		if err != nil || count != want {
			t.Fatalf("allowance consumption=%d want=%d: %v", count, want, err)
		}
	}
	countAt(snapshot, 1)
	countAt(admitted.Add(6*time.Minute), 1)
	if err := f.e.RecordCLIProcessExit(t.Context(), attemptProject, first.ID, snapshot.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	countAt(snapshot, 1)
	if _, err := f.e.Advance(t.Context(), attemptProject, first.ID, first.Revision+1, "failed", "synthetic_capture_missing", ""); err != nil {
		t.Fatal(err)
	}
	if n := attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, first.ID); n != 0 {
		t.Fatal("terminal run still owns a reservation")
	}
	countAt(snapshot, 1)
	countAt(snapshot.Add(3*time.Second), 0)
}

func TestParallelCLICapacityBusyRetainsZeroObservationWithoutPermission(t *testing.T) {
	f := attemptProjectionFixture(t, true)
	receipt := f.enqueue(t, attemptProject, "history-busy-zero", "cli", 2, 1)
	a := f.start(t, attemptProject, receipt)
	anchor := attemptAnchor(attemptProject, 2)
	anchor.ParentSHA = anchor.BaseSHA
	observed := CLIAllowanceObservation{Anchor: anchor, ObservedAt: stamp(), Limit: 3, FullCapacityInMS: 1000, RollingWindowMS: 3600000, ChangedFiles: 1}
	if err := f.e.RecordCLIExhaustion(t.Context(), attemptProject, a.ID, a.Revision, observed); err != nil {
		t.Fatal(err)
	}
	_, err := f.e.Admit(t.Context(), attemptProject, a.ID, a.Revision, anchor, "")
	attemptCode(t, err, CLICapacityBusyReason)
	a, err = f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "held", CLICapacityBusyReason, "")
	if err != nil {
		t.Fatal(err)
	}
	op, err := readOperation(t.Context(), f.store.DB(), attemptProject, receipt.ID)
	if err != nil || op.State != "queued" || op.AttemptID != "" {
		t.Fatalf("zero allowance was not held without dispatch: %+v, %v", op, err)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got, err := readCLIAllowanceRecord(t.Context(), tx, op, a)
	if err != nil || got.Observation != observed {
		t.Fatalf("zero observation did not survive provenance read: %+v, %v", got, err)
	}
	if err := ValidateOperationWaitsSnapshot(t.Context(), tx); err != nil {
		t.Fatalf("snapshot rejected proven zero allowance history: %v", err)
	}
}

func TestParallelCLIForecastSkipsDetachedPausedPreparation(t *testing.T) {
	f, attempts := parallelCLIFixture(t, 3)
	paused := attempts[1]
	anchor := attemptAnchor(otherAttemptProject, 4)
	anchor.ParentSHA = anchor.BaseSHA
	if err := f.e.RecordCLIAllowance(t.Context(), otherAttemptProject, paused.ID, paused.Revision, CLIAllowanceObservation{
		Anchor: anchor, ObservedAt: stamp(), Remaining: 2, Limit: 3, RollingWindowMS: 3600000, ChangedFiles: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Advance(t.Context(), otherAttemptProject, paused.ID, paused.Revision, "held", "pull_scheduling_paused", ""); err != nil {
		t.Fatal(err)
	}
	free, err := f.e.cliAccountFree(t.Context(), f.store.DB(), paused.Provider, paused.Account)
	if err != nil || free != 2 {
		t.Fatalf("detached history affected another preparation: free=%d err=%v", free, err)
	}
}
