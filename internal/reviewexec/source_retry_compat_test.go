package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

func sourceFailure(at time.Time) error {
	return PreparationFailureAt("source_resolution", &reviewprovider.Error{Code: "provider_rate_limited", Status: 429, RetryTiming: reviewprovider.RetryTimingEvidence{State: "proven", ObservedAt: at, NotBefore: at.Add(time.Minute)}})
}

func sourceFixture(t *testing.T) (*attemptFixture, Receipt, *time.Time) {
	t.Helper()
	f := supervisorFixture(t)
	r := f.enqueue(t, attemptProject, "source-retry", "cli", 2, 1)
	now := time.Now().UTC().Add(time.Second)
	f.e.schedulingNow = func() time.Time { return now }
	f.e.attemptNow = func() time.Time { return now }
	f.e.sourceReadGroups = map[string]string{"test-capability": strings.Repeat("a", 64)}
	return f, r, &now
}

func scheduleSourceFixture(t *testing.T, f *attemptFixture, r Receipt, now time.Time) Attempt {
	t.Helper()
	a := f.start(t, attemptProject, r)
	scheduled, err := f.e.ScheduleSourceRetry(t.Context(), attemptProject, a.ID, a.Revision, sourceFailure(now))
	if err != nil || !scheduled {
		t.Fatal("schedule", scheduled, err)
	}
	return a
}

func TestSourceRetryRetainsBoundedIntentAndRestarts(t *testing.T) {
	f, r, now := sourceFixture(t)
	var first Attempt
	for i := 1; i <= 3; i++ {
		a := scheduleSourceFixture(t, f, r, *now)
		if i == 1 {
			first = a
		}
		o := cliWaitRead(t, f, r.ID)
		if o.State != "queued" || o.AttemptID != "" || o.Wait == nil || o.Wait.SourceRetry == nil || o.Wait.SourceRetry.Sequence != i || o.Wait.SourceRetry.RetryNotBefore != now.Add(time.Minute).Format(time.RFC3339Nano) || o.Wait.BaselineAttemptID != "" || o.Wait.CLIAllowance != nil {
			t.Fatal(o)
		}
		if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
			t.Fatal("wait retained a reservation")
		}
		// Exact local replay cannot consume another retry or change the deadline.
		if ok, err := f.e.ScheduleSourceRetry(t.Context(), attemptProject, a.ID, a.Revision, sourceFailure(*now)); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if attemptCount(t, f.store, `SELECT count(*) FROM review_source_retries`) != i {
			t.Fatal("duplicate evidence")
		}
		if a, err := f.e.StartAttempt(t.Context(), attemptProject, r.ID); err != nil || a.ID != "" {
			t.Fatal("early claim", a, err)
		}
		if err := f.e.SourceReadGate(t.Context(), strings.Repeat("a", 64)); err == nil {
			t.Fatal("source gate open early")
		}
		if err := f.e.SourceReadGate(t.Context(), strings.Repeat("b", 64)); err != nil {
			t.Fatal("unrelated credential blocked", err)
		}
		if err := f.e.RecoverInterrupted(t.Context()); err != nil {
			t.Fatal(err)
		}
		after := cliWaitRead(t, f, r.ID)
		if after.Wait.SourceRetry.RetryNotBefore != o.Wait.SourceRetry.RetryNotBefore {
			t.Fatal("restart reset floor")
		}
		tx, err := f.store.DB().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		err = ValidateSourceRetriesSnapshot(t.Context(), tx)
		tx.Rollback()
		if err != nil {
			t.Fatal("snapshot", err)
		}
		*now = now.Add(time.Minute)
		if ok, err := f.e.ScheduleSourceRetry(t.Context(), attemptProject, a.ID, a.Revision, sourceFailure(now.Add(-time.Minute))); err != nil || !ok {
			t.Fatal("expired exact settlement replay lost retained outcome", ok, err)
		}
	}
	a := f.start(t, attemptProject, r)
	if ok, err := f.e.ScheduleSourceRetry(t.Context(), attemptProject, a.ID, a.Revision, sourceFailure(*now)); err != nil || ok {
		t.Fatal("fourth retry", ok, err)
	}
	if _, err := f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "held", "preparation_source_resolution_provider_rate_limited", ""); err != nil {
		t.Fatal(err)
	}
	// A historical terminal operation cannot be resurrected by a new timer.
	if ok, err := f.e.ScheduleSourceRetry(t.Context(), attemptProject, first.ID, first.Revision, sourceFailure(*now)); err == nil && ok {
		t.Fatal("reopened historical wait")
	}
}

func TestSourceRetrySupervisorDoesNotDispatchOrDuplicate(t *testing.T) {
	f, r, now := sourceFixture(t)
	d := &controlledDriver{prepare: func(context.Context, Operation, Configuration, Attempt) (Preparation, error) {
		return Preparation{}, sourceFailure(*now)
	}}
	drivers := map[string]Driver{"test-capability": d}
	if err := f.e.processNext(t.Context(), drivers); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if err := f.e.processNext(t.Context(), drivers); err != nil {
			t.Fatal(err)
		}
	}
	if d.prepares.Load() != 1 || d.calls.Load() != 0 {
		t.Fatal("early network or dispatch")
	}
	*now = now.Add(time.Minute)
	d.prepare = func(context.Context, Operation, Configuration, Attempt) (Preparation, error) {
		return Preparation{}, &core.Error{Code: "review_held", Details: map[string]string{"reason": "source_changed"}}
	}
	if err := f.e.processNext(t.Context(), drivers); err != nil {
		t.Fatal(err)
	}
	if o := cliWaitRead(t, f, r.ID); o.State != "held" || o.Reason != "source_changed" {
		t.Fatal("fresh source guard lost", o)
	}
	if d.prepares.Load() != 2 || d.calls.Load() != 0 {
		t.Fatal("source failure dispatched")
	}
}

func TestSourceRetryCredentialRotationHoldsPriorOperation(t *testing.T) {
	f, r, now := sourceFixture(t)
	first := scheduleSourceFixture(t, f, r, *now)
	*now = now.Add(time.Minute)

	// A replaced installed credential changes both the group and the trusted
	// capability fingerprint. Recompose the engine with the replacement.
	replacement := f.e.capabilities["test-capability"]
	replacement.Fingerprint = strings.Repeat("d", 64)
	rotated, err := New(f.store, []Capability{replacement}, WithSourceReadGroups(map[string]string{"test-capability": strings.Repeat("b", 64)}))
	if err != nil {
		t.Fatal(err)
	}
	rotated.schedulingNow = func() time.Time { return *now }
	rotated.attemptNow = func() time.Time { return *now }
	if a, err := rotated.StartAttempt(t.Context(), attemptProject, r.ID); err != nil || a.ID != "" {
		t.Fatal("credential rotation incorrectly resumed the original operation", a, err)
	}
	o := cliWaitRead(t, f, r.ID)
	if o.State != "held" || o.Reason != "capability_changed" || o.AttemptID != "" {
		t.Fatal("missing retained capability fence", o)
	}

	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	before, err := sourceGroupRetry(t.Context(), tx, strings.Repeat("a", 64))
	if err != nil || before == nil || before.AttemptID != first.ID || before.Sequence != 1 {
		t.Fatal("credential rotation changed original floor ownership", before, err)
	}
	after, err := sourceGroupRetry(t.Context(), tx, strings.Repeat("b", 64))
	if err != nil || after != nil {
		t.Fatal("old credential floor attributed to replacement", after, err)
	}
	if err := ValidateSourceRetriesSnapshot(t.Context(), tx); err != nil {
		t.Fatal("historical floor lost on normal terminal hold", err)
	}
}

func TestSourceRetryRefusesMissingSchemaMarker(t *testing.T) {
	f, r, now := sourceFixture(t)
	scheduleSourceFixture(t, f, r, *now)
	if _, err := f.store.DB().ExecContext(t.Context(), `DELETE FROM metadata WHERE key='schema:review_source_retries'`); err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateSourceRetriesSnapshot(t.Context(), tx); !isWaitUnavailable(err) {
		t.Errorf("partial snapshot accepted or wrong error: %v", err)
	}
	tx.Rollback()
	if err := f.e.SourceReadGate(t.Context(), strings.Repeat("a", 64)); !isWaitUnavailable(err) {
		t.Errorf("partial retry ledger opened provider gate: %v", err)
	}
}

func TestSourceRetryTimingStaysOutOfOrdinaryOperationWait(t *testing.T) {
	internal := &OperationWait{SourceRetry: &SourceRetry{Sequence: 2, TimingState: "conservative"}}
	for _, version := range []string{"1", "2", "3", "5"} {
		if legacy := operationWaitForResponse(internal, "hosted", version, false); legacy != nil {
			t.Fatalf("version %s gained a source-retry-only wait without opt-in", version)
		}
		visible := operationWaitForResponse(internal, "hosted", version, true)
		if version == "1" {
			if visible != nil {
				t.Fatal("version 1 gained a source-retry-only wait")
			}
		} else if visible.SourceRetry == nil || visible.SourceRetry.Sequence != 2 || visible.SourceRetry.TimingState != "" {
			t.Fatalf("incorrect version %s projection: %+v", version, visible.SourceRetry)
		}
	}
	internal.QueueAheadPullNumber = 12
	if visible := operationWaitForResponse(internal, "hosted", "5", false); visible == nil || visible.QueueAheadPullNumber != 12 || visible.SourceRetry != nil {
		t.Fatalf("version 5 lost the existing queue priority: %+v", visible)
	}
	if internal.SourceRetry.TimingState != "conservative" {
		t.Fatal("public projection modified the retained fact")
	}
}

func TestSourceRetryLocalWriteOverloadAndAmbiguousCommit(t *testing.T) {
	for _, fault := range []string{"before-callback", "after-commit", "after-rollback", "persistent-overload"} {
		t.Run(fault, func(t *testing.T) {
			f, r, now := sourceFixture(t)
			a := f.start(t, attemptProject, r)
			ctx := t.Context()
			if fault == "persistent-overload" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 40*time.Millisecond)
				defer cancel()
			}
			writes := 0
			overload := core.Fail("overloaded", "synthetic writer overload", 503)
			got, err := f.e.scheduleSourceRetryWithWrite(ctx, attemptProject, a.ID, a.Revision, sourceFailure(*now), func(ctx context.Context, apply func(context.Context, *sql.Tx) error) error {
				writes++
				if fault == "persistent-overload" || fault == "before-callback" && writes == 1 {
					return overload
				}
				if fault == "after-rollback" {
					return f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
						if err := apply(ctx, tx); err != nil {
							return err
						}
						return overload
					})
				}
				err := f.store.BackgroundWrite(ctx, apply)
				if err == nil && fault == "after-commit" {
					return overload
				}
				return err
			})
			want := fault == "before-callback" || fault == "after-commit"
			wantWrites := 1
			if fault == "before-callback" {
				wantWrites = 2
			}
			if got != want || (err == nil) != want || writes != wantWrites {
				t.Fatalf("scheduled=%t err=%v writes=%d; require scheduled=%t and writes=%d", got, err, writes, want, wantWrites)
			}
			o := cliWaitRead(t, f, r.ID)
			count := attemptCount(t, f.store, `SELECT count(*) FROM review_source_retries`)
			if want && (o.State != "queued" || o.AttemptID != "" || o.Wait == nil || o.Wait.SourceRetry == nil || o.Wait.SourceRetry.AttemptID != a.ID || o.Wait.SourceRetry.Sequence != 1 || count != 1) {
				t.Fatal("did not retain exactly one retry for the original preparation", o, count)
			}
			if !want && (o.State != "preparing" || o.AttemptID != a.ID || count != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 1) {
				t.Fatal("unreconciled failure changed or released the original preparation", o, count)
			}
		})
	}
}

func TestRetainedSourceGateDoesNotSpendIndependentPreparationRetry(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		t.Run(channel, func(t *testing.T) { checkRetainedSourceGate(t, channel, false) })
	}
}

func checkRetainedSourceGate(t *testing.T, channel string, rebind bool) {
	t.Helper()
	f := supervisorFixture(t)
	f.e.publishAttempt = publishAttemptTransition
	first := f.enqueue(t, attemptProject, "source-retry", channel, 2, 1)
	clock := time.Now().UTC().Add(time.Second)
	now := &clock
	f.e.schedulingNow = func() time.Time { return clock }
	f.e.attemptNow = func() time.Time { return clock }
	f.e.sourceReadGroups = map[string]string{"test-capability": strings.Repeat("a", 64)}
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	peer := f.enqueue(t, otherAttemptProject, "source-retry-peer", "cli", 4, 1)
	f.e.cliParallelLimit = 2
	group := strings.Repeat("a", 64)
	providerReads := 0
	d := &controlledDriver{prepare: func(ctx context.Context, o Operation, _ Configuration, _ Attempt) (Preparation, error) {
		if o.ID != first.ID {
			t.Fatalf("unexpected preparation %s", o.ID)
		}
		// The peer enters preparation before the shared floor is closed,
		// and records its fresh refusal while this attempt is preparing.
		a := f.start(t, otherAttemptProject, peer)
		if ok, err := f.e.ScheduleSourceRetry(ctx, otherAttemptProject, a.ID, a.Revision, sourceFailure(*now)); err != nil || !ok {
			t.Fatal("schedule peer", ok, err)
		}
		if err := f.e.SourceReadGate(ctx, group); err != nil {
			return Preparation{}, PreparationFailureAt("source_resolution", err)
		}
		providerReads++
		return Preparation{}, sourceFailure(*now)
	}}
	if err := f.e.processNext(t.Context(), map[string]Driver{"test-capability": d}); err != nil {
		t.Fatal(err)
	}
	if providerReads != 0 || d.calls.Load() != 0 {
		t.Fatal("retained cooldown allowed provider work")
	}
	peerState, err := readOperation(t.Context(), f.store.DB(), otherAttemptProject, peer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if peerState.Wait == nil || peerState.Wait.SourceRetry == nil || peerState.Wait.SourceRetry.Sequence != 1 {
		t.Fatalf("fresh refusal did not count once: %#v", peerState.Wait)
	}
	ours := cliWaitRead(t, f, first.ID)
	charged := ours.Wait != nil && ours.Wait.SourceRetry != nil
	if ours.State != "queued" || ours.AttemptID != "" || charged {
		t.Fatalf("shared retained gate spent independent retry=%t or stranded request, state=%s reason=%s", charged, ours.State, ours.Reason)
	}
	if a, err := f.e.StartAttempt(t.Context(), attemptProject, first.ID); err != nil || a.ID != "" {
		t.Fatalf("claim before floor: %q %v", a.ID, err)
	}
	if ours.Reason != sourceGateReason {
		t.Fatalf("expected an unused local deferral, got %s", ours.Reason)
	}
	validate := func() {
		t.Helper()
		tx, err := f.store.DB().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := ValidateOperationWaitsSnapshot(t.Context(), tx); err != nil {
			t.Fatal("retained wait failed snapshot validation", err)
		}
		if err := ValidateSourceRetriesSnapshot(t.Context(), tx); err != nil {
			t.Fatal("retained source failed snapshot validation", err)
		}
	}
	validate()
	if err := f.e.RecoverInterrupted(t.Context()); err != nil {
		t.Fatal(err)
	}
	validate()
	*now = now.Add(time.Minute)
	if rebind {
		current := cliWaitRead(t, f, first.ID)
		source := freshIntentSource(current)
		source.ObservedAt = now.Format(time.RFC3339Nano)
		replacement, err := f.e.rebindQueuedIntent(t.Context(), current, source)
		if err != nil || replacement.ID == current.ID || replacement.HeadSHA != source.HeadSHA {
			t.Fatal(replacement, err)
		}
		return
	}
	a := f.start(t, attemptProject, first)
	if _, err := f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "held", sourceGateReason, ""); err == nil {
		t.Fatal("unguarded deferral was accepted")
	}
	if ok, err := f.e.ScheduleSourceRetry(t.Context(), attemptProject, a.ID, a.Revision, sourceFailure(*now)); err != nil || !ok {
		t.Fatal("the first actual refusal must still schedule", ok, err)
	}
	state := cliWaitRead(t, f, first.ID)
	if state.Wait == nil || state.Wait.SourceRetry == nil || state.Wait.SourceRetry.Sequence != 1 {
		t.Fatal("the first actual provider refusal did not receive the first slot")
	}
}

func TestCancelQueuedOperationWithUnreadableSourceRetry(t *testing.T) {
	f, r, now := sourceFixture(t)
	a := scheduleSourceFixture(t, f, r, *now)
	o := cliWaitRead(t, f, r.ID)
	scope := f.scope(t, attemptProject, f.writer, false)
	admissionSQL(t, f, `UPDATE review_source_retries SET retry_not_before='invalid retained timestamp' WHERE attempt_id=?`, a.ID)
	history := snapshotTable(t, f, "review_source_retries") + snapshotTable(t, f, "review_execution_attempts")
	for _, action := range []string{"pause", "resume"} {
		if _, err := f.e.ControlOperation(t.Context(), scope, "strict-"+action, o.ID, OperationControl{ExpectedRevision: o.Revision, Action: action}); !isWaitUnavailable(err) {
			t.Fatalf("%s did not require valid retry evidence: %v", action, err)
		}
	}
	_, err := f.e.ControlOperation(t.Context(), scope, "stale-cancel", o.ID, OperationControl{ExpectedRevision: o.Revision - 1, Action: "cancel"})
	attemptCode(t, err, "review_conflict")
	first, err := f.e.ControlOperation(t.Context(), scope, "cancel-corrupt-retry", o.ID, OperationControl{ExpectedRevision: o.Revision, Action: "cancel"})
	if err != nil {
		t.Fatal("unreadable retry blocked queued cancellation:", err)
	}
	var receipt OperationControlReceipt
	if err := json.Unmarshal(first, &receipt); err != nil || receipt.State != "cancelled" || receipt.Revision != o.Revision+1 {
		t.Fatalf("wrong cancellation receipt: %+v, %v", receipt, err)
	}
	replay, err := f.e.ControlOperation(t.Context(), scope, "cancel-corrupt-retry", o.ID, OperationControl{ExpectedRevision: o.Revision, Action: "cancel"})
	if err != nil || string(replay) != string(first) {
		t.Fatal("cancel was not replayable", err)
	}
	if history != snapshotTable(t, f, "review_source_retries")+snapshotTable(t, f, "review_execution_attempts") {
		t.Fatal("cancellation changed source retry or provider attempt history")
	}
	if count := attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`); count != 0 {
		t.Fatal("cancellation reserved provider work", count)
	}
}

func TestSourceRetryPreEntryCancellationLeavesOrdinaryShutdownSettlement(t *testing.T) {
	f, r, now := sourceFixture(t)
	a := f.start(t, attemptProject, r)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	write := func(_ context.Context, _ func(context.Context, *sql.Tx) error) error {
		cancel()
		return core.NormalizeStorageError(context.Canceled)
	}
	ok, err := f.e.scheduleSourceRetryWithWrite(ctx, attemptProject, a.ID, a.Revision, sourceFailure(*now), write)
	var stopping *unusedSourceRetryShutdown
	if ok || !errors.As(err, &stopping) || !errors.Is(err, context.Canceled) {
		t.Fatalf("unused shutdown was not distinguished from ambiguous write failure: %v, %v", ok, err)
	}
	if n := attemptCount(t, f.store, `SELECT count(*) FROM review_source_retries`); n != 0 {
		t.Fatal("shutdown created retry history", n)
	}
}

func TestRetainedSourceGateAcceptsLaterSameGroupFloor(t *testing.T) {
	f, r, now := sourceFixture(t)
	f.e.cliParallelLimit = 2
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	peer := f.enqueue(t, otherAttemptProject, "newer-source-floor", "cli", 4, 1)
	ours := f.start(t, attemptProject, r)
	schedulePeer := func() {
		t.Helper()
		a := f.start(t, otherAttemptProject, peer)
		ok, err := f.e.ScheduleSourceRetry(t.Context(), otherAttemptProject, a.ID, a.Revision, sourceFailure(*now))
		if !ok || err != nil {
			t.Fatalf("could not schedule peer retry: %v, %v", ok, err)
		}
	}
	schedulePeer()
	old := f.e.SourceReadGate(t.Context(), strings.Repeat("a", 64))
	if old == nil {
		t.Fatal("expected an active original floor")
	}
	*now = now.Add(time.Minute)
	schedulePeer()
	ok, err := f.e.deferRetainedSourceGate(t.Context(), ours, PreparationFailureAt("source_resolution", old))
	if !ok || err != nil {
		t.Fatalf("new same-group floor did not permit unused deferral: %v, %v", ok, err)
	}
	if got := cliWaitRead(t, f, r.ID); got.State != "queued" || got.Reason != sourceGateReason {
		t.Fatal(got)
	}
	if n := attemptCount(t, f.store, `SELECT count(*) FROM review_source_retries WHERE operation_id=?`, r.ID); n != 0 {
		t.Fatal("unused deferral charged a retry", n)
	}
}

func TestRetainedSourceGateExpiryBeforeSettlementDoesNotStrandPreparation(t *testing.T) {
	f, r, now := sourceFixture(t)
	f.e.cliParallelLimit = 2
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	peer := f.enqueue(t, otherAttemptProject, "expiry-source-floor", "cli", 4, 1)
	ours := f.start(t, attemptProject, r)
	first := f.start(t, otherAttemptProject, peer)
	if ok, err := f.e.ScheduleSourceRetry(t.Context(), otherAttemptProject, first.ID, first.Revision, sourceFailure(*now)); !ok || err != nil {
		t.Fatalf("ordinary peer retry: %t %v", ok, err)
	}
	group := strings.Repeat("a", 64)
	refusal := f.e.SourceReadGate(t.Context(), group)
	if refusal == nil {
		t.Fatal("expected an active retained deadline before settlement")
	}
	*now = now.Add(time.Minute)
	if err := f.e.SourceReadGate(t.Context(), group); err != nil {
		t.Fatalf("ordinary source admission still held after expiry: %v", err)
	}
	ok, err := f.e.deferRetainedSourceGate(t.Context(), ours, PreparationFailureAt("source_resolution", refusal))
	if !ok || err != nil {
		t.Fatalf("unused preparation did not settle after ordinary expiry: %t %v", ok, err)
	}
	if got := cliWaitRead(t, f, r.ID); got.State != "queued" || got.Reason != sourceGateReason || got.AttemptID != "" {
		t.Fatal("wanted same queued intent without its unused preparation", got)
	}
	for _, query := range []string{
		"SELECT count(*) FROM review_source_retries WHERE operation_id=?",
		"SELECT count(*) FROM review_execution_reservations WHERE attempt_id=(SELECT id FROM review_execution_attempts WHERE operation_id=?)",
	} {
		if count := attemptCount(t, f.store, query, r.ID); count != 0 {
			t.Fatalf("expired retained floor charged a retry or kept the reservation: %d", count)
		}
	}
}

func TestSourceRetryAmbiguousCommitPreservesOrdinaryQueuedCancellation(t *testing.T) {
	for _, mode := range []string{"proven", "conservative"} {
		t.Run(mode, func(t *testing.T) {
			f, r, now := sourceFixture(t)
			a := f.start(t, attemptProject, r)
			ctx := t.Context()
			failure := sourceFailure(*now)
			if mode == "conservative" {
				failure = PreparationFailureAt("source_resolution", &reviewprovider.Error{Code: "provider_rate_limited",
					Status: 429, RetryTiming: reviewprovider.RetryTimingEvidence{State: "unknown", ObservedAt: *now}})
			}
			scope := f.scope(t, attemptProject, f.writer, false)
			var exact OperationControlReceipt
			writes := 0
			write := func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
				writes++
				if err := f.store.BackgroundWrite(ctx, fn); err != nil {
					return err
				}
				o := cliWaitRead(t, f, r.ID)
				body, err := f.e.ControlOperation(ctx, scope, "cancel-after-committed-retry", o.ID,
					OperationControl{ExpectedRevision: o.Revision, Action: "cancel"})
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(body, &exact); err != nil || exact.State != "cancelled" {
					t.Fatalf("ordinary queued cancellation: %s %v", body, err)
				}
				// Only the caller's acknowledgement is lost. Both normal
				// state transitions committed; reconciliation must not write.
				return core.Fail("overloaded", "simulated loss of the commit acknowledgement", 503)
			}
			ok, err := f.e.scheduleSourceRetryWithWrite(ctx, attemptProject, a.ID, a.Revision, failure, write)
			if !ok || err != nil || writes != 1 {
				t.Fatalf("committed retry was not reconciled exactly once: %t %v writes=%d", ok, err, writes)
			}
			o := cliWaitRead(t, f, r.ID)
			if o.State != exact.State || o.Revision != exact.Revision || o.AttemptID != "" || o.Wait == nil ||
				o.Wait.SourceRetry == nil || o.Wait.SourceRetry.AttemptID != a.ID {
				t.Fatal("reconciliation altered the terminal parent or its original proof", o)
			}
			if count := attemptCount(t, f.store, "SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?", a.ID); count != 0 {
				t.Fatalf("reconciliation reopened execution: %d", count)
			}
		})
	}
}

func TestSourceRetryReconcilesOrdinaryPauseAndLaterClaim(t *testing.T) {
	for _, state := range []string{"paused", "preparing"} {
		t.Run(state, func(t *testing.T) {
			f, receipt, now := sourceFixture(t)
			a := f.start(t, attemptProject, receipt)
			failure := sourceFailure(*now)
			var preserved Operation
			writes := 0
			write := func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
				writes++
				if err := f.store.BackgroundWrite(ctx, fn); err != nil {
					return err
				}
				o := cliWaitRead(t, f, receipt.ID)
				if state == "paused" {
					scope := f.scope(t, attemptProject, f.writer, false)
					if _, err := f.e.ControlOperation(ctx, scope, "pause-after-retry", o.ID,
						OperationControl{ExpectedRevision: o.Revision, Action: "pause"}); err != nil {
						t.Fatal(err)
					}
				} else {
					*now = now.Add(time.Minute + time.Second)
					f.start(t, attemptProject, receipt)
				}
				preserved = cliWaitRead(t, f, receipt.ID)
				if state == "paused" && (preserved.State != "queued" || preserved.Wait == nil || !preserved.Wait.Paused) || state == "preparing" && preserved.State != state {
					t.Fatalf("expected ordinary %s transition: %+v", state, preserved)
				}
				return core.Fail("overloaded", "simulated acknowledgement loss", 503)
			}
			ok, err := f.e.scheduleSourceRetryWithWrite(t.Context(), attemptProject, a.ID, a.Revision, failure, write)
			if !ok || err != nil || writes != 1 {
				t.Fatalf("exact durable retry was not reconciled: %t %v writes=%d", ok, err, writes)
			}
			got := cliWaitRead(t, f, receipt.ID)
			if got.State != preserved.State || got.Revision != preserved.Revision || got.AttemptID != preserved.AttemptID || state == "paused" && (got.Wait == nil || !got.Wait.Paused) {
				t.Fatalf("reconciliation changed newer state: %+v, want %+v", got, preserved)
			}
		})
	}
}

func TestUnusedPreparationWaitRecognizesElapsedSourceRetry(t *testing.T) {
	due := time.Now().UTC()
	wait := &OperationWait{SourceRetry: &SourceRetry{RetryNotBefore: due.Format(time.RFC3339Nano)}}
	if !unusedPreparationWaitActive(wait, due.Add(-time.Nanosecond)) || unusedPreparationWaitActive(wait, due) {
		t.Fatal("source deadline must expire exactly at the recorded boundary")
	}
	wait.QueueAheadPullNumber = 2
	if !unusedPreparationWaitActive(wait, due) {
		t.Fatal("source expiry must not bypass a separate queue condition")
	}
}

func TestRetainedSourceGatePreEntryCancellationPreservesAttempt(t *testing.T) {
	f, receipt, now := sourceFixture(t)
	f.e.cliParallelLimit = 2
	f.configure(t, otherAttemptProject, "test-capability", 0, false)
	other := f.enqueue(t, otherAttemptProject, "retained-gate-shutdown", "cli", 4, 1)
	ours := f.start(t, attemptProject, receipt)
	candidate := f.start(t, otherAttemptProject, other)
	if ok, err := f.e.ScheduleSourceRetry(t.Context(), otherAttemptProject, candidate.ID, candidate.Revision, sourceFailure(*now)); err != nil || !ok {
		t.Fatalf("ordinary peer retry: %t %v", ok, err)
	}
	refusal := f.e.SourceReadGate(t.Context(), strings.Repeat("a", 64))
	if refusal == nil {
		t.Fatal("expected a retained source gate")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ok, err := f.e.deferRetainedSourceGate(ctx, ours, PreparationFailureAt("source_resolution", refusal))
	var stopping *unusedSourceRetryShutdown
	if ok || !errors.As(err, &stopping) || !errors.Is(err, context.Canceled) {
		t.Fatalf("uncertain versus unused shutdown not distinguished: %t %v", ok, err)
	}
	if err := f.e.finishPreparation(ours, "cancelled", "supervisor_stopping"); err != nil {
		t.Fatal(err)
	}
	if got := cliWaitRead(t, f, receipt.ID); got.State != "cancelled" || got.Reason != "supervisor_stopping" {
		t.Fatalf("normal shutdown did not settle: %+v", got)
	}
}

func TestAutomaticSourceRetryHistoryAcceptsRecoveredReadHold(t *testing.T) {
	f := selectionFixture(t)
	r, _ := selectionEnqueue(t, f, "source-hold-after-restart", "cli", nil)
	ctx := t.Context()
	update := func(state, reason string) {
		t.Helper()
		err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			run, err := readRun(ctx, tx, attemptProject, r.ID)
			if err != nil {
				return err
			}
			return updateRunAt(ctx, tx, run, state, reason, "", time.Now().UTC())
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	update("selecting", "")
	if err := f.e.RecoverReviewRuns(ctx); err != nil {
		t.Fatal(err)
	}
	if run := selectionRead(t, f, r.ID); run.State != "queued" || run.Revision != 3 {
		t.Fatalf("ordinary restart did not retain the same selection: %+v", run)
	}
	update("selecting", "")
	update("held", automaticLocalReadHold)
	run := selectionRead(t, f, r.ID)
	if run.Revision != 5 || !transientAutomaticSourceHold(run) {
		t.Fatalf("ordinary read hold did not fit the existing retry budget: %+v", run)
	}
	if err := f.e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		verified, err := automaticSourceRetryHistory(ctx, tx, run)
		if !verified {
			t.Fatalf("ordinary restart history did not verify: %v", err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestQueuedIntentRebindAfterOrdinarySharedSourceGate(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		t.Run(channel, func(t *testing.T) { checkRetainedSourceGate(t, channel, true) })
	}
}
