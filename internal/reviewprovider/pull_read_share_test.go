package reviewprovider

import (
	"testing"
)

// A marked context lets the observation's PR response serve the CI
// candidate's first read once; the candidate's final read and any later
// collection read live.
func TestSharedPullReadServesOnlyTheNextCandidateRead(t *testing.T) {
	f, targets := cohortFixture(t, "")
	path := "/repos/owner/repo/pulls/7"
	ctx := WithSharedPullRead(t.Context())
	if _, _, err := f.g.PullWithRepository(ctx, "owner/repo", 7); err != nil {
		t.Fatal(err)
	}
	_, before := f.snapshot()
	var target CITarget
	for _, candidate := range targets {
		if candidate.PullNumber == 7 {
			target = candidate
		}
	}
	if target.PullNumber == 0 {
		t.Fatal("fixture has no PR 7")
	}
	if o, err := f.g.ObserveCIGate(ctx, target, "main"); err != nil || o.State != "satisfied" {
		t.Fatal(o.State, err)
	}
	_, shared := f.snapshot()
	if o, err := f.g.ObserveCIGate(ctx, target, "main"); err != nil || o.State != "satisfied" {
		t.Fatal(o.State, err)
	}
	_, live := f.snapshot()
	if saved := (live[path] - shared[path]) - (shared[path] - before[path]); saved != 1 {
		t.Fatal("shared read saved", saved, "requests, want exactly the first candidate read")
	}
}
