package reviewexec

import "testing"

// A recovered Hosted review earns round credit only where an ordinary
// completion would; otherwise it is read without credit (see
// completeRoundControl).
func TestRoundCreditableMirrorsCompletionChecks(t *testing.T) {
	base := roundRecord{RoundControl: RoundControl{Configured: true, Epoch: 1, Maximum: 2, Used: 1}, grantRevision: 2}
	original := RoundControl{Maximum: 2, Used: 0}
	if !roundCreditable(base, original, 1, 2, 1) {
		t.Fatal("room in the same grant refused")
	}
	closed := base
	closed.Closed = true
	full := base
	full.Used, full.Maximum = 2, 2
	regranted := base
	regranted.grantRevision = 4
	for name, c := range map[string]roundRecord{"closed": closed, "exhausted": full, "regranted": regranted} {
		if roundCreditable(c, original, 1, 2, c.Used) {
			t.Fatal(name, "credited")
		}
	}
	if roundCreditable(base, RoundControl{Maximum: 2, Used: 2}, 1, 2, 1) {
		t.Fatal("original grant usage ahead of completions credited")
	}
}

// A recovered Hosted review finalized after its lane closed records no round
// completion; snapshot validation (and so every backup) must accept that, and
// still refuse a missing completion for any other finalized review.
func TestRecoveredHostedUncreditedFinalizationKeepsSnapshotValid(t *testing.T) {
	f := roundFixture(t)
	roundGrant(t, f, 2, "cli", 0, 0, 8, "grant")
	a, evidence := roundCapture(t, f, 0, true)
	revision := int64(1)
	if _, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.writer, false), "close", 2, "cli", RoundControlRequest{ExpectedRevision: &revision, Action: "close"}); err != nil {
		t.Fatal(err)
	}
	admissionSQL(t, f, `UPDATE review_operations SET reason=? WHERE id=?`, hostedRecoveredReason, a.OperationID)
	roundFinalize(t, f, a, evidence, 0, true)
	if n := attemptCount(t, f.store, "SELECT count(*) FROM review_round_completions"); n != 0 {
		t.Fatal("uncreditable recovered review was credited", n)
	}
	adoptionValid(t, f)
	admissionSQL(t, f, `UPDATE review_operations SET reason='' WHERE id=?`, a.OperationID)
	if err := ValidateRoundSnapshot(t.Context(), f.store.DB()); err == nil {
		t.Fatal("finalized review without completion accepted")
	}
}
