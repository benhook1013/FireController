package reviewexec

import (
	"context"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/githubhook"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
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

// A known verdict is judged on its required checks only. Events naming
// another check, or a run that is only starting, skip the collection; a
// required check, an unknown requirement set or an unsettled verdict does not.
func TestLifecycleHintSkipsChecksThatCannotMoveTheVerdict(t *testing.T) {
	f, s, _ := lifecycleFixture(t)
	attachLifecycleHints(t, f, s)
	pull := lifecyclePull(2)
	r := externalReader(externalSnapshot(0, pull.HeadSHA))
	r.pull = func(context.Context, string, int64) (reviewprovider.Pull, error) { return pull, nil }
	lifecycleTick(t, f, s, r)
	key := lifecycleKey{attemptProject, 2}
	due := s.due[key]
	for _, tc := range []struct {
		name     string
		state    string
		required string
		hint     githubhook.Hint
		want     bool
	}{
		{"other check, pending", "pending", "\x00validate\x00", githubhook.Hint{CheckName: "lint"}, false},
		{"other check, success", "success", "\x00validate\x00", githubhook.Hint{CheckName: "lint"}, false},
		{"other check, failure", "failure", "\x00validate\x00", githubhook.Hint{CheckName: "lint"}, false},
		{"required check", "pending", "\x00validate\x00", githubhook.Hint{CheckName: "validate"}, true},
		{"requirements unknown", "pending", "", githubhook.Hint{CheckName: "lint"}, true},
		{"unsettled verdict", "unknown", "\x00validate\x00", githubhook.Hint{CheckName: "lint"}, true},
		{"run starting, pending", "pending", "", githubhook.Hint{Progress: true}, false},
		{"run starting, unsettled", "", "", githubhook.Hint{Progress: true}, true},
		{"unnamed completion", "pending", "\x00validate\x00", githubhook.Hint{}, true},
	} {
		d := due
		d.ciGateState, d.ciRequiredNames, d.hints[lifecycleEnrichment] = tc.state, tc.required, lifecycleHint{}
		s.due[key] = d
		h := tc.hint
		h.RepositoryID, h.CI, h.HeadSHA = 801, true, pull.HeadSHA
		hintLifecycle(t, f, h)
		if got := s.due[key].hints[lifecycleEnrichment].wanted > 0; got != tc.want {
			t.Fatalf("%s: CI hint queued = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCIWatchHintSkipsChecksThatCannotMoveTheVerdict(t *testing.T) {
	required := CIWatchItem{State: "pending", Required: 1, Checks: []SourceCIContext{{Context: "validate"}}}
	for _, tc := range []struct {
		name   string
		result CIWatchItem
		hint   githubhook.Hint
		want   bool
	}{
		{"other check", required, githubhook.Hint{CheckName: "lint"}, true},
		{"required check", required, githubhook.Hint{CheckName: "validate"}, false},
		{"run starting", required, githubhook.Hint{Progress: true}, true},
		{"required check started while pending", required, githubhook.Hint{CheckName: "validate", Started: true}, true},
		{"unnamed completion", required, githubhook.Hint{}, false},
		{"incomplete required set", CIWatchItem{State: "pending", Required: 2, Checks: required.Checks}, githubhook.Hint{CheckName: "lint"}, false},
		{"unsettled", CIWatchItem{State: "unproven", Required: 1, Checks: required.Checks}, githubhook.Hint{CheckName: "lint"}, false},
		{"required restarted after failure", CIWatchItem{State: "failed", Required: 1, Checks: required.Checks}, githubhook.Hint{CheckName: "validate", Started: true}, false},
	} {
		if got := ciWatchHintIrrelevant(tc.result, tc.hint); got != tc.want {
			t.Fatalf("%s: irrelevant = %v, want %v", tc.name, got, tc.want)
		}
	}
}
