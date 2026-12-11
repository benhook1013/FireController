package reviewexec

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
	"time"
)

func holdAutomaticCLISource(t *testing.T, f *attemptFixture, o Operation, reason string) Attempt {
	t.Helper()
	a := f.start(t, attemptProject, Receipt{ID: o.ID})
	held, err := f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "held", reason, "")
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func TestAutomaticCLITransientSourceRetryPreservesQueueAndHistory(t *testing.T) {
	for _, reason := range []string{transientCLISourceHold, legacyCLISourceHold, cliAllowanceLookupHold, cliAllowanceTimeoutHold, overloadedCLISourceHold} {
		t.Run(reason, func(t *testing.T) {
			f := schedulingFixture(t)
			schedulingCLIEnable(t, f, 0, true)
			schedulingCLIGenerate(t, f, true)
			selectionNext(t, f, &refreshTestReader{})
			run := schedulingLatest(t, f)
			front := cliWaitRead(t, f, run.OperationID)
			if front.PullNumber != 2 {
				t.Fatal(front)
			}
			held := holdAutomaticCLISource(t, f, front, reason)
			stopped := cliWaitRead(t, f, front.ID)
			heldAt, _ := attemptRecordedTime(stopped.UpdatedAt)
			delay := unusedPreparationRetrySchedule[0]
			now := heldAt.Add(delay - time.Nanosecond)
			f.e.schedulingNow = func() time.Time { return now }

			// A later PR can acquire its own request while the front is held.
			schedulingCLIGenerate(t, f, true)
			selectionNext(t, f, &refreshTestReader{})
			successor := cliWaitRead(t, f, schedulingLatest(t, f).OperationID)
			if successor.PullNumber != 4 || successor.State != "queued" {
				t.Fatal(successor)
			}
			schedulingCLIGenerate(t, f, false)
			now = heldAt.Add(delay)
			if reason == legacyCLISourceHold {
				schedulingCLIGenerate(t, f, false)
				refresh := refreshEnqueue(t, f, "exact-source-recovered", refreshRequest())
				worked, err := f.e.refreshNext(t.Context(), map[string]TargetReader{"test-capability": &refreshTestReader{}})
				if err != nil || !worked || refreshRead(t, f, refresh.ID).State != "completed" {
					t.Fatal(worked, err)
				}
			}

			schedulingCLIGenerate(t, f, true)
			retried := cliWaitRead(t, f, front.ID)
			if retried.State != "queued" || retried.Revision != stopped.Revision+1 || retried.AttemptID != "" ||
				retried.CreatedAt != front.CreatedAt || !reflect.DeepEqual(successor, cliWaitRead(t, f, successor.ID)) ||
				!reflect.DeepEqual(run, selectionRead(t, f, run.ID)) {
				t.Fatal(retried)
			}
			if n := attemptCount(t, f.store, "SELECT count(*) FROM review_operations"); n != 2 {
				t.Fatal("retry created another operation", n)
			}
			if n := attemptCount(t, f.store, "SELECT count(*) FROM review_execution_attempts"); n != 1 {
				t.Fatal("scheduling retry started an attempt", n)
			}
			old, err := readAttempt(t.Context(), f.store.DB(), attemptProject, held.ID)
			if err != nil || !reflect.DeepEqual(held, old) {
				t.Fatal(old, err)
			}
			if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				return ValidateOperationWaitsSnapshot(ctx, tx)
			}); err != nil {
				t.Fatal("historical attempt failed backup validation", err)
			}
			if reason == cliAllowanceLookupHold || reason == cliAllowanceTimeoutHold {
				var action, attempt string
				err := f.store.DB().QueryRow(`SELECT json_extract(payload_json,'$.action'),json_extract(payload_json,'$.attempt_id')
				 FROM events WHERE project_id=? AND event_type='review.operation_updated' AND resource_id=? AND revision=?`, attemptProject, retried.ID, retried.Revision).Scan(&action, &attempt)
				if err != nil || action != "retry_allowance_lookup" || attempt != held.ID {
					t.Fatal("allowance retry lost its original attempt attribution", action, attempt, err)
				}
			}
			a, err := f.e.StartAttempt(t.Context(), attemptProject, successor.ID)
			if err != nil || a.ID != "" {
				t.Fatal("successor bypassed earlier eligible request", a, err)
			}

			if reason != legacyCLISourceHold {
				// A transient hold keeps retrying on the growing schedule.
				again := holdAutomaticCLISource(t, f, retried, reason)
				againAt, _ := attemptRecordedTime(cliWaitRead(t, f, front.ID).UpdatedAt)
				now = againAt.Add(unusedPreparationRetrySchedule[1] - time.Nanosecond)
				schedulingCLIGenerate(t, f, false)
				if early := cliWaitRead(t, f, front.ID); early.AttemptID != again.ID || early.State != "held" {
					t.Fatal("second retry ran before its backoff", early)
				}
				now = againAt.Add(unusedPreparationRetrySchedule[1])
				schedulingCLIGenerate(t, f, true)
				if second := cliWaitRead(t, f, front.ID); second.State != "queued" {
					t.Fatal("transient hold did not retry a second time", second)
				}
				if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					return ValidateOperationWaitsSnapshot(ctx, tx)
				}); err != nil {
					t.Fatal("repeated retries failed backup validation", err)
				}
				return
			}
			// A legacy generic hold needs fresh proof of a recovered read each time.
			heldAgain := holdAutomaticCLISource(t, f, retried, legacyCLISourceHold)
			now = now.Add(2 * unusedPreparationRetrySchedule[1])
			schedulingCLIGenerate(t, f, false)
			if final := cliWaitRead(t, f, front.ID); final.AttemptID != heldAgain.ID || final.State != "held" {
				t.Fatal("legacy retry ran without recovered source proof", final)
			}
		})
	}
}

func TestAutomaticCLITransientSourceRetryRefusesAttemptWithAllowance(t *testing.T) {
	for _, reason := range []string{transientCLISourceHold, cliAllowanceLookupHold} {
		t.Run(reason, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			schedulingCLIEnable(t, f, 0, true)
			schedulingCLIGenerate(t, f, true)
			selectionNext(t, f, &refreshTestReader{})
			o := cliWaitRead(t, f, schedulingLatest(t, f).OperationID)
			a := f.start(t, attemptProject, Receipt{ID: o.ID})
			input := CLIAllowanceObservation{Anchor: attemptAnchor(attemptProject, 2), ObservedAt: stamp(), Remaining: 0, Limit: 3, FullCapacityInMS: 86400000, RollingWindowMS: 86400000, ChangedFiles: 2}
			if err := f.e.RecordCLIExhaustion(t.Context(), attemptProject, a.ID, a.Revision, input); err != nil {
				t.Fatal(err)
			}
			if _, err := f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "held", reason, ""); err != nil {
				t.Fatal(err)
			}
			f.e.schedulingNow = func() time.Time { return time.Now().Add(time.Minute) }
			schedulingCLIGenerate(t, f, false)
		})
	}
}

// A transient GitHub source failure (FireController #135 CLI and nine Hosted
// lanes on 9 Dec 2026) retries on the shared schedule on both lanes; once it
// runs out the lane stays held and counts as a stuck review.
func TestAutomaticTransientSourceRetryBothLanesUntilScheduleEnds(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		t.Run(channel, func(t *testing.T) {
			enable, generate := schedulingLaneHelpers(channel)
			f := schedulingFixtureWithQueue(t, []int64{2})
			enable(t, f, 0, true)
			generate(t, f, true)
			selectionNext(t, f, &refreshTestReader{})
			o := cliWaitRead(t, f, schedulingLatest(t, f).OperationID)
			if o.Channel != channel {
				t.Fatal(o)
			}
			now := time.Now()
			f.e.schedulingNow = func() time.Time { return now }
			faulty := func() bool {
				var n int
				if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_operations o WHERE o.id=? AND `+FaultStopSQL("o"), o.ID).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n == 1
			}
			for i, delay := range unusedPreparationRetrySchedule {
				held := holdAutomaticCLISource(t, f, cliWaitRead(t, f, o.ID), transientCLISourceHold)
				if faulty() {
					t.Fatal("retrying hold alerted as stuck", i)
				}
				heldAt, _ := attemptRecordedTime(cliWaitRead(t, f, o.ID).UpdatedAt)
				now = heldAt.Add(delay - time.Nanosecond)
				generate(t, f, false)
				if early := cliWaitRead(t, f, o.ID); early.AttemptID != held.ID {
					t.Fatal("retry ran before its backoff", i, early)
				}
				now = heldAt.Add(delay)
				generate(t, f, true)
				if retried := cliWaitRead(t, f, o.ID); retried.State != "queued" {
					t.Fatal("transient hold did not retry", i, retried)
				}
			}
			last := holdAutomaticCLISource(t, f, cliWaitRead(t, f, o.ID), transientCLISourceHold)
			now = now.Add(2 * time.Hour)
			generate(t, f, false)
			if final := cliWaitRead(t, f, o.ID); final.AttemptID != last.ID || final.State != "held" {
				t.Fatal("retries did not stop at the end of the schedule", final)
			}
			if !faulty() {
				t.Fatal("exhausted transient hold did not alert")
			}
			// Closing the lane by hand ends the wait: the stop alerts no more.
			lane := roundRead(t, f, 2, channel)
			if _, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.admin, true), "close-stuck-"+channel, 2, channel, RoundControlRequest{ExpectedRevision: &lane.Revision, Action: "close"}); err != nil {
				t.Fatal(err)
			}
			if faulty() {
				t.Fatal("stop on a lane closed by hand still alerted")
			}
			if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				return ValidateOperationWaitsSnapshot(ctx, tx)
			}); err != nil {
				t.Fatal("retry history failed backup validation", err)
			}
		})
	}
}
