package reviewprovider

import (
	"testing"
	"time"
)

// A production adapter shares a recent initial authority between collections
// of the same branch; green still needs its own live recheck, and an expired
// read is not reused.
func TestInitialAuthorityReuseIsRecentAndKeepsGreenRecheck(t *testing.T) {
	f, targets := cohortFixture(t, "")
	f.g.authorityReuse = initialAuthorityReuse
	protection := "/repos/owner/repo/branches/main/protection"
	o, e := f.g.ObserveCIGate(t.Context(), targets[0], "main")
	if e != nil || o.State != "satisfied" {
		t.Fatal(o.State, e)
	}
	_, first := f.snapshot()
	o, e = f.g.ObserveCIGate(t.Context(), targets[1], "main")
	if e != nil || o.State != "satisfied" {
		t.Fatal(o.State, e)
	}
	_, second := f.snapshot()
	if got := second[protection] - first[protection]; got != 1 {
		t.Fatal("second green collection should read authority once, for its recheck", got)
	}
	o.Authority.Checks[0].Context = "caller mutation"
	f.g.authorityMu.Lock()
	for key, a := range f.g.authority {
		if a.Checks[0].Context == "caller mutation" {
			t.Fatal("caller mutation reached the shared authority")
		}
		a.ObservedAt = time.Now().Add(-initialAuthorityReuse - time.Second)
		f.g.authority[key] = a
	}
	f.g.authorityMu.Unlock()
	if o, e = f.g.ObserveCIGate(t.Context(), targets[0], "main"); e != nil || o.State != "satisfied" {
		t.Fatal(o.State, e)
	}
	_, third := f.snapshot()
	if got := third[protection] - second[protection]; got != 2 {
		t.Fatal("expired authority was reused", got)
	}
}
