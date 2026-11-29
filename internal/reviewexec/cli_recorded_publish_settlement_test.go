package reviewexec

import (
	"errors"
	"testing"
)

func TestRecordedCLIPublishHandoffSettlesExactPositivePreflight(t *testing.T) {
	f, a, observation := cliAllowanceFixture(t)
	claim := roundOperation(t, f, a.OperationID)
	original := claim
	original.State, original.AttemptID, original.Revision = "queued", "", claim.Revision-1
	if err := f.e.RecordCLIAllowance(t.Context(), a.ProjectID, a.ID, a.Revision, observation); err != nil {
		t.Fatal(err)
	}
	retired := false
	refusal := newStoredUnavailable(storedPolicyHistory, "Prior local publication was deferred.")
	err := CLIRecordedPreflightHandoff(refusal, observation, func() bool {
		retired = true
		return true
	}, nil)
	var handoff *CLIPreparationHandoff
	if !retired || !errors.As(err, &handoff) || handoff.positive == nil || handoff.source != nil {
		t.Fatal("recorded positive permit did not enter its distinct local handoff")
	}
	if err := f.e.settleCLIPreparationHandoff(t.Context(), original, a, handoff); err != nil {
		t.Fatal(err)
	}
	queued := roundOperation(t, f, a.OperationID)
	if queued.ID != original.ID || queued.Revision != claim.Revision+1 || queued.State != "queued" || queued.AttemptID != "" {
		t.Fatal("settlement did not retain the original queued request", queued)
	}
	held, err := readAttempt(t.Context(), f.store.DB(), a.ProjectID, a.ID)
	if err != nil || held.State != "held" || held.Revision != a.Revision+1 {
		t.Fatal("exact unused attempt was not held", held, err)
	}
	retained, err := readCLIAllowanceRecord(t.Context(), f.store.DB(), claim, held)
	if err != nil || retained.Observation != observation {
		t.Fatal("original positive preflight was lost", err)
	}
	var receipts int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM events WHERE project_id=? AND resource_id=? AND event_type=?", a.ProjectID, a.ID, recordedCLIPublishSettlementEvent).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatal("expected exact recorded positive settlement receipt", receipts, err)
	}
	if attemptCount(t, f.store, "SELECT count(*) FROM review_execution_reservations") != 0 {
		t.Fatal("exact unused reservation was not released")
	}
	assertCLIWaitSnapshot(t, f)
	assertCLIWaitNoCredit(t, f)
}
