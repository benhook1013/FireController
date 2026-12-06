package reviewprovider

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// A real marked actionable-findings-layout review whose five inline roots
// GitHub stamped one second after the review's submitted_at. The roots belong
// to the review, so the inventory is complete; a root from any later second is
// still refused.
func TestHostedRootsStampedInTheNextSecondBelongToTheirReview(t *testing.T) {
	raw, err := os.ReadFile("testdata/coderabbit-hosted-next-second-roots.json")
	if err != nil {
		t.Fatal(err)
	}
	var c realHostedCapture
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	got, err := ExtractHostedFindings(c.Snapshot, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
	if err != nil || !got.Complete || got.Publication.Reason != "publication_inventory_attributed" || len(got.Findings) != 5 {
		t.Fatalf("complete=%v reason=%s/%s findings=%d err=%v", got.Complete, got.Reason, got.Publication.Reason, len(got.Findings), err)
	}
	submitted := c.Snapshot.Reviews[0].SubmittedAt
	for _, root := range c.Snapshot.ReviewComments {
		if !root.CreatedAt.Equal(submitted.Add(time.Second)) {
			t.Fatalf("fixture no longer shows the next-second stamp: root %d at %s, review at %s", root.ID, root.CreatedAt, submitted)
		}
	}
	late := c.Snapshot
	late.ReviewComments = append([]ReviewComment(nil), c.Snapshot.ReviewComments...)
	late.ReviewComments[0].CreatedAt = submitted.Add(2 * time.Second)
	late.ReviewComments[0].UpdatedAt = late.ReviewComments[0].CreatedAt
	got, err = ExtractHostedFindings(late, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
	if err != nil || got.Complete || got.Publication.Reason != "root_binding_mismatch" {
		t.Fatalf("late root accepted: complete=%v reason=%s err=%v", got.Complete, got.Publication.Reason, err)
	}
}

// A real marked actionable-findings-layout review (FireController #134) that
// lists nine inline findings plus one embedded finding, while two of the
// inline findings share one root comment. The list is matched against the
// findings the roots decode to, so the inventory is complete with ten.
func TestHostedActionableListMatchesFindingsInSharedRoots(t *testing.T) {
	raw, err := os.ReadFile("testdata/coderabbit-hosted-shared-root.json")
	if err != nil {
		t.Fatal(err)
	}
	var c realHostedCapture
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	roots := 0
	for _, root := range c.Snapshot.ReviewComments {
		if root.ReviewID == c.Snapshot.Reviews[0].ID && root.InReplyToID == 0 {
			roots++
		}
	}
	got, err := ExtractHostedFindings(c.Snapshot, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
	if roots != 8 || err != nil || !got.Complete || got.Publication.Reason != "publication_inventory_attributed" || len(got.Findings) != 10 {
		t.Fatalf("roots=%d complete=%v reason=%s/%s findings=%d err=%v", roots, got.Complete, got.Reason, got.Publication.Reason, len(got.Findings), err)
	}
}
