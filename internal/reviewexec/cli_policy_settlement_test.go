package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestPreparedCLIAdmissionRefusalSettlement(t *testing.T) {
	for _, scenario := range []string{"policy", "scheduling", "absent", "exhausted", "different-comparison", "publication-failure"} {
		t.Run(scenario, func(t *testing.T) {
			f, a, input := cliAllowanceFixture(t)
			anchor := input.Anchor
			switch scenario {
			case "absent":
			case "exhausted":
				input.Remaining = 0
				if err := f.e.RecordCLIExhaustion(t.Context(), a.ProjectID, a.ID, a.Revision, input); err != nil {
					t.Fatal(err)
				}
			default:
				if err := f.e.RecordCLIAllowance(t.Context(), a.ProjectID, a.ID, a.Revision, input); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "different-comparison" {
				anchor.PatchSHA256 = strings.Repeat("9", 64)
			}
			refusal := newStoredUnavailable(storedPolicyHistory, "Policy history unavailable in fixture.")
			if scenario == "scheduling" {
				refusal = schedulingUnavailable()
			}
			publicationFailure := errors.New("attempt projection unavailable in fixture")
			if scenario == "publication-failure" {
				f.e.publishAttempt = func(context.Context, *sql.Tx, Attempt) error {
					return publicationFailure
				}
			}
			before := cliAllowanceState(t, f, a)
			original := roundOperation(t, f, a.OperationID)
			var settled Attempt
			var receipt *preparedCLISettlement
			err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				op, err := readOperationBase(ctx, tx, a.ProjectID, a.OperationID)
				if err != nil {
					return err
				}
				kind := preparedCLIRefusalPolicy
				if scenario == "scheduling" {
					kind = preparedCLIRefusalScheduling
				}
				receipt = &preparedCLISettlement{operation: op, attempt: a, anchor: anchor, refusal: refusal, kind: kind}
				settled, err = f.e.recordPreparedCLISettlement(ctx, tx, receipt)
				if scenario == "publication-failure" && !errors.Is(err, publicationFailure) {
					t.Errorf("expected attempt publication to fail, got %v", err)
				}
				return err
			})
			if scenario != "policy" && scenario != "scheduling" {
				if err == nil || scenario != "publication-failure" && !errors.Is(err, refusal) {
					t.Fatalf("expected settlement to be refused, got %v", err)
				}
				if after := cliAllowanceState(t, f, a); after != before {
					t.Fatal("refused settlement changed the journal, allowance, or reservation")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if exact, err := f.e.readPreparedCLISettlement(t.Context(), receipt); err != nil || !exact {
				t.Fatal("ordinary settlement did not retain its exact positive allowance acknowledgement", exact, err)
			}
			queued := roundOperation(t, f, a.OperationID)
			if settled.ID != a.ID || settled.Revision != 2 || settled.State != "held" ||
				queued.ID != original.ID || queued.Revision != original.Revision+1 || queued.State != "queued" ||
				queued.AttemptID != "" || queued.Reason != "automatic_scheduling_unavailable" {
				t.Fatalf("expected the original request to be queued with its unused attempt held, got %+v and %+v", queued, settled)
			}
			if attemptCount(t, f.store, "SELECT count(*) FROM review_execution_reservations") != 0 {
				t.Fatal("unused attempt retained its reservation")
			}
			assertCLIWaitSnapshot(t, f)
			assertCLIWaitNoCredit(t, f)
		})
	}
}

func TestPreparedCLISettlementDoesNotAdmitAfterPolicyRecovers(t *testing.T) {
	f, a, input := cliAllowanceFixture(t)
	if err := f.e.RecordCLIAllowance(t.Context(), a.ProjectID, a.ID, a.Revision, input); err != nil {
		t.Fatal(err)
	}
	o := roundOperation(t, f, a.OperationID)
	refused := newStoredUnavailable(storedPolicyHistory, "Policy history was not available before retry.")
	pending := &preparedCLISettlement{operation: o, attempt: a, anchor: input.Anchor, refusal: refused, kind: preparedCLIRefusalPolicy}
	held, err := f.e.retryPreparedCLISettlement(t.Context(), pending)
	if err != nil || held.ID != a.ID || held.State != "held" || held.Revision != a.Revision+1 {
		t.Fatalf("repaired policy did not retire the exact unused preparation: %+v %v", held, err)
	}
	queued := roundOperation(t, f, a.OperationID)
	if queued.ID != o.ID || queued.State != "queued" || queued.AttemptID != "" || queued.Revision != o.Revision+1 {
		t.Fatal("retry re-admitted or replaced the original request", queued)
	}
	if attemptCount(t, f.store, "SELECT count(*) FROM review_execution_reservations") != 0 {
		t.Fatal("repaired policy left the unused preparation reserved")
	}
	if committed, err := f.e.readPreparedCLISettlement(t.Context(), pending); err != nil || !committed {
		t.Fatal("the repaired-policy settlement has no exact acknowledgement", err)
	}
	assertCLIWaitSnapshot(t, f)
}

func TestCLIPauseSettlementReadsOnlyOriginalReceipt(t *testing.T) {
	f := schedulingFixture(t)
	request := f.enqueue(t, attemptProject, "pause-original-receipt", "cli", 2, 1)
	original := roundOperation(t, f, request.ID)
	prepared, err := f.e.startAttempt(t.Context(), original.ProjectID, original.ID, 0, original.Revision)
	if err != nil {
		t.Fatal(err)
	}
	anchor := attemptAnchor(original.ProjectID, original.PullNumber)
	observation := CLIAllowanceObservation{Anchor: anchor, ObservedAt: stamp(), Remaining: 2, Limit: 5, RollingWindowMS: 3600000, ChangedFiles: 2}
	if err = f.e.RecordCLIAllowance(t.Context(), original.ProjectID, prepared.ID, prepared.Revision, observation); err != nil {
		t.Fatal(err)
	}
	admitted, err := f.e.Admit(t.Context(), original.ProjectID, prepared.ID, prepared.Revision, anchor, "")
	if err != nil {
		t.Fatal(err)
	}
	schedulingPause(t, f, 2, 0, true)
	refusal, err := f.e.VerifyCLIAction(t.Context(), original.ProjectID, admitted.ID, admitted.Revision)
	if err != nil || !refusal.HasCLIStartRefusal() {
		t.Fatalf("scoped pause not recognized: %v", err)
	}
	if err = f.e.settleCLIPauseNoStart(t.Context(), original, admitted, refusal.cliPause); err != nil {
		t.Fatal(err)
	}
	var sequence int64
	if err = f.store.DB().QueryRow("SELECT sequence FROM events WHERE project_id=? AND resource_id=? AND event_type=?", original.ProjectID, admitted.ID, cliPauseNoStartEvent).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	schedulingPause(t, f, 2, 1, false)
	queued := roundOperation(t, f, request.ID)
	successor, err := f.e.startAttempt(t.Context(), queued.ProjectID, queued.ID, 0, queued.Revision)
	if err != nil || successor.ID == "" || successor.ID == admitted.ID {
		t.Fatalf("ordinary successor did not receive a fresh claim: %v", err)
	}
	before := roundOperation(t, f, request.ID)
	if committed, err := f.e.readCLIPauseSettlement(t.Context(), refusal.cliPause, sequence); err != nil || !committed {
		t.Fatalf("original acknowledgement not confirmed: %v", err)
	}
	if committed, err := f.e.readCLIPauseSettlement(t.Context(), refusal.cliPause, sequence+1); err != nil || committed {
		t.Fatalf("a different sequence acknowledged the original settlement: %v", err)
	}
	if err = f.e.settleCLIPauseNoStart(t.Context(), original, admitted, refusal.cliPause); err == nil {
		t.Fatal("separate invocation reused consumed witness")
	}
	after := roundOperation(t, f, request.ID)
	if after.Revision != before.Revision || after.AttemptID != before.AttemptID || after.State != before.State {
		t.Fatal("original acknowledgement changed successor")
	}
}
