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
