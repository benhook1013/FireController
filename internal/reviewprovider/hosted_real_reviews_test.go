package reviewprovider

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// Real public FireMUD Hosted captures and their pre-trigger baselines, trimmed
// to the trigger, replies, reviews and roots the decoder reads. They cover
// CodeRabbit's "posted (N)" count heading with Outside diff range and Minor
// comments sections, and a split review whose first part has no outside
// section.
type realHostedCapture struct {
	Source          string                    `json:"source"`
	Intent          HostedTriggerIntent       `json:"intent"`
	PostingActor    Author                    `json:"posting_actor"`
	ProviderActor   Author                    `json:"provider_actor"`
	EarliestPosting time.Time                 `json:"earliest_posting"`
	Snapshot        HostedPublicationSnapshot `json:"snapshot"`
	Baseline        HostedPublicationSnapshot `json:"baseline"`
}

func loadRealHostedCaptures(t *testing.T) []realHostedCapture {
	t.Helper()
	raw, err := os.ReadFile("testdata/coderabbit-hosted-reviews.json")
	if err != nil {
		t.Fatal(err)
	}
	var captures []realHostedCapture
	if err := json.Unmarshal(raw, &captures); err != nil || len(captures) != 3 {
		t.Fatal("fixture unreadable", err, len(captures))
	}
	return captures
}

func TestHostedRealReviewsDecodeCurrentCodeRabbitShapes(t *testing.T) {
	captures := loadRealHostedCaptures(t)
	for i, want := range []struct {
		reason   string
		findings int
	}{
		{"publication_inventory_attributed", 7},       // marked, "posted (5)", outside diff
		{"submitted_review_inventory_attributed", 12}, // "posted (11)", minor comments
		{"submitted_review_inventory_attributed", 21}, // split; first part has no outside section
	} {
		c := captures[i]
		got, err := ExtractHostedFindingsWithBaseline(c.Snapshot, c.Baseline, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
		if err != nil || !got.Complete || got.Publication.Reason != want.reason || len(got.Findings) != want.findings {
			t.Fatalf("%s: complete=%v reason=%s findings=%d err=%v", c.Source, got.Complete, got.Publication.Reason, len(got.Findings), err)
		}
	}
}
