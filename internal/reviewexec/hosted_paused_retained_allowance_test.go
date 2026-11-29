package reviewexec

import "testing"

func TestHostedPositiveAllowanceReadsAndReplaysAfterPauseDetachesAttempt(t *testing.T) {
	f, a, _, input := hostedAllowanceFixture(t)
	if err := f.e.RecordHostedAllowance(t.Context(), a.ProjectID, a.ID, a.Revision, input); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Advance(t.Context(), a.ProjectID, a.ID, a.Revision, "held", "pull_scheduling_paused", ""); err != nil {
		t.Fatal(err)
	}
	before := hostedAllowanceState(t, f, a)
	got, err := f.e.ReadHostedAllowance(t.Context(), a.ProjectID, a.ID)
	if err != nil || got != input {
		t.Fatal("retained positive allowance was not read exactly", got, err)
	}
	if err := f.e.RecordHostedAllowance(t.Context(), a.ProjectID, a.ID, a.Revision, input); err != nil {
		t.Fatal("exact retained allowance was not acknowledged", err)
	}
	if after := hostedAllowanceState(t, f, a); after != before {
		t.Fatal("read or exact replay changed detached preparation")
	}
	assertCLIWaitSnapshot(t, f)
	if err := ValidateAllowanceSnapshot(t.Context(), f.store.DB(), 10); err != nil {
		t.Fatal("valid detached Hosted preflight did not survive snapshot validation", err)
	}
}
