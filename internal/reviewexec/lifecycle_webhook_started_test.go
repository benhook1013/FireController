package reviewexec

import (
	"context"
	"testing"

	"github.com/benhook1013/FireController/internal/githubhook"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

// A check run that has only started cannot move a pending verdict, so it must
// not cost a full CI collection. Any other verdict, or a finished check, still
// forces one.
func TestLifecycleStartedCheckSkipsOnlyPendingVerdicts(t *testing.T) {
	f, s, _ := lifecycleFixture(t)
	attachLifecycleHints(t, f, s)
	pull := lifecyclePull(2)
	r := externalReader(externalSnapshot(0, pull.HeadSHA))
	r.pull = func(context.Context, string, int64) (reviewprovider.Pull, error) { return pull, nil }
	lifecycleTick(t, f, s, r)
	key := lifecycleKey{attemptProject, 2}
	due := s.due[key]
	if due.ciHead != pull.HeadSHA {
		t.Fatal("fixture did not record CI for the current comparison", due.ciHead)
	}
	for _, tc := range []struct {
		state   string
		started bool
		want    bool
	}{{"pending", true, false}, {"pending", false, true}, {"failure", true, true}, {"success", true, true}, {"", true, true}} {
		d := due
		d.ciGateState, d.hints[lifecycleEnrichment] = tc.state, lifecycleHint{}
		s.due[key] = d
		hintLifecycle(t, f, githubhook.Hint{RepositoryID: 801, CI: true, HeadSHA: pull.HeadSHA, Started: tc.started})
		got := s.due[key].hints[lifecycleEnrichment].wanted > 0
		if got != tc.want {
			t.Fatalf("state %q started %v: CI hint queued = %v, want %v", tc.state, tc.started, got, tc.want)
		}
	}
}
