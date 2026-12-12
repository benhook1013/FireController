package reviewexec

import (
	"context"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/githubhook"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// A burst of deliveries is accepted at once while both admission slots are
// busy; identical hints merge, and the queued hint is admitted once a slot frees.
func TestQueuedWebhookHintsAcceptWhileBusyAndMerge(t *testing.T) {
	f, s, _ := lifecycleFixture(t)
	attachLifecycleHints(t, f, s)
	pull := lifecyclePull(2)
	r := externalReader(externalSnapshot(0, pull.HeadSHA))
	r.pull = func(context.Context, string, int64) (reviewprovider.Pull, error) { return pull, nil }
	lifecycleTick(t, f, s, r)
	key := lifecycleKey{attemptProject, 2}
	d := s.due[key]
	d.ciGateState, d.hints[lifecycleEnrichment] = "pending", lifecycleHint{}
	s.due[key] = d

	for range cap(webhookHintSlots) {
		webhookHintSlots <- struct{}{}
	}
	hint := githubhook.Hint{RepositoryID: 801, CI: true, HeadSHA: pull.HeadSHA, Started: true}
	for range 50 {
		if err := f.e.QueueGitHubHint(t.Context(), hint); err != nil {
			t.Fatal("busy admission refused a delivery", err)
		}
	}
	hint.Started = false // a finished check merges into the started ones
	if err := f.e.QueueGitHubHint(t.Context(), hint); err != nil {
		t.Fatal(err)
	}
	f.e.webhookHints.mu.Lock()
	queued := len(f.e.webhookHints.pending)
	f.e.webhookHints.mu.Unlock()
	if queued != 1 {
		t.Fatal("identical hints did not merge", queued)
	}
	for range cap(webhookHintSlots) {
		<-webhookHintSlots
	}
	f.e.waitWebhookHints()
	s.mu.Lock()
	wanted := s.due[key].hints[lifecycleEnrichment].wanted
	s.mu.Unlock()
	if wanted != 1 {
		t.Fatal("merged hint lost its finished check, or was admitted more than once", wanted)
	}
}
