package reviewruntime

import (
	"testing"
	"time"
)

// An unchanged standing summary without a command reply becomes proof only
// after it has stayed put; reusing the first capture's time would hide that.
func TestHostedSettledSinceCaptureNeedsNewProof(t *testing.T) {
	_, record := runtimeAnnotatedStandingFixture(t, nil)
	record.Snapshot.IssueComments = record.Snapshot.IssueComments[:2]
	edited := record.Snapshot.IssueComments[1].UpdatedAt
	previous, current := record, record
	previous.Snapshot.ObservedAt = edited.Add(time.Second)
	current.Snapshot.ObservedAt = edited.Add(3 * time.Minute)
	if !hostedSettledSinceCapture(previous, current) {
		t.Fatal("settled summary kept the unsettled capture")
	}
	if hostedSettledSinceCapture(previous, previous) {
		t.Fatal("unsettled re-observation replaced the original capture")
	}
	if hostedSettledSinceCapture(current, current) {
		t.Fatal("settled capture must be reused")
	}
}
