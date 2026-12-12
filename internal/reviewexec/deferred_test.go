package reviewexec

import (
	"context"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// A deferred finding is a closed decision: it finalizes the source like a
// rejection, carries no fix, and is listed until it is re-decided.
func TestDeferredFindingClosesAndIsListedUntilRedecided(t *testing.T) {
	f, a, evidence := projectionFixture(t)
	adjudicationComplete(t, f, a)
	run := projectionRun(evidence)
	projectionPublish(t, f, reviews.NativePublication{Pull: projectionPull(2), Run: &run})

	adjudicationDecide(t, f, evidence.ID, "defer-0", 0, 0, "deferred")
	adjudicationDecide(t, f, evidence.ID, "reject-1", 1, 1, "rejected")
	got := adjudicationRead(t, f, evidence.ID)
	if !got.Finalized || *got.FrozenCounts != (FindingCounts{Found: 2}) || got.Findings[0].Disposition != "deferred" {
		t.Fatal("deferred decision did not close the source like a rejection", got)
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	_, err := f.e.RecordFindingFix(context.Background(), scope, "fix-deferred", evidence.ID, FindingFixRequest{ExpectedRevision: adjudicationRevision(got.Revision), Finding: 0, ExpectedSHA: adjudicationSHA(""), FixSHA: "0123456789abcdef0123456789abcdef01234567", ProofNote: "proof"})
	attemptCode(t, err, "review_conflict")

	var list reviews.DeferredFindings
	projectionRead(t, f, "/deferred", &list)
	if list.Total != 1 || len(list.Items) != 1 || list.Items[0].PullNumber != 2 || list.Items[0].Finding != 0 || list.Items[0].SourceRunID != evidence.ID || list.Items[0].Reason == "" {
		t.Fatal("deferred finding not listed", list)
	}
	projectionRead(t, f, "/deferred?pull_number=3", &list)
	if list.Total != 0 || len(list.Items) != 0 {
		t.Fatal("PR filter leaked another PR's deferred finding", list)
	}

	adjudicationDecide(t, f, evidence.ID, "collect-0", got.Revision, 0, "accepted")
	projectionRead(t, f, "/deferred", &list)
	if list.Total != 0 || len(list.Items) != 0 {
		t.Fatal("a re-decided finding stayed in the deferred list", list)
	}
}
