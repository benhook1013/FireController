package reviewprovider

import (
	"encoding/json"
	"os"
	"testing"
)

// GitHub stamps a review's inline roots as it writes them, after the review's
// submitted_at: one second for five roots (opencode-worker #2), up to two
// seconds for 26 roots (FireController #137). The roots are bound to their
// review by ID, so both real reviews decode to complete inventories.
func TestHostedRootsStampedAfterSubmissionBelongToTheirReview(t *testing.T) {
	for file, findings := range map[string]int{
		"testdata/coderabbit-hosted-next-second-roots.json":  5,
		"testdata/coderabbit-hosted-late-stamped-roots.json": 27,
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var c realHostedCapture
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		submitted := c.Snapshot.Reviews[0].SubmittedAt
		late := false
		for _, root := range c.Snapshot.ReviewComments {
			late = late || root.CreatedAt.After(submitted)
		}
		if !late {
			t.Fatalf("%s: fixture no longer has a root stamped after %s", file, submitted)
		}
		got, err := ExtractHostedFindings(c.Snapshot, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
		if err != nil || !got.Complete || got.Publication.Reason != "publication_inventory_attributed" || len(got.Findings) != findings {
			t.Fatalf("%s: complete=%v reason=%s/%s findings=%d err=%v", file, got.Complete, got.Reason, got.Publication.Reason, len(got.Findings), err)
		}
	}
}
