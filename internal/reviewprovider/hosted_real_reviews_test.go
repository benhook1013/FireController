package reviewprovider

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Real public FireMUD Hosted captures and their pre-trigger baselines, trimmed
// to the trigger, replies, reviews and roots the decoder reads. They cover
// CodeRabbit's "posted (N)" count heading with Outside diff range and Minor
// comments sections, a split review whose first part has no outside
// section, and CodeRabbit's December 2026 "actionable-findings-layout" with no
// count heading (FireController #134, marked and unmarked runs).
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
	if err := json.Unmarshal(raw, &captures); err != nil || len(captures) != 5 {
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
		{"publication_inventory_attributed", 16},      // actionable-findings-layout, marked
		{"submitted_review_inventory_attributed", 7},  // actionable-findings-layout, 6 inline + 1 outside diff
	} {
		c := captures[i]
		got, err := ExtractHostedFindingsWithBaseline(c.Snapshot, c.Baseline, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
		if err != nil || !got.Complete || got.Publication.Reason != want.reason || len(got.Findings) != want.findings {
			t.Fatalf("%s: complete=%v reason=%s findings=%d err=%v", c.Source, got.Complete, got.Publication.Reason, len(got.Findings), err)
		}
	}
}

// No CodeRabbit wording or block order is a fact. Every real capture must
// still decode to the same findings after its review bodies are reworded,
// reordered or given unknown blocks; only the fingerprinted items, the Run
// ID, the head, the selected file list and the API's inline roots count.
func TestHostedRealReviewsSurviveLayoutChanges(t *testing.T) {
	headings := regexp.MustCompile(`(?m)^(## [^\n]+|\*\*Actionable comments posted[^\n]*\*\*)$`)
	unknown := "<details>\n<summary>🧪 A section CodeRabbit added later: 3</summary>\n\nSome new **bold** text and a `code span`.\n\n</details>\n\n"
	mutations := map[string]func(string) string{
		"reworded headings": func(body string) string { return headings.ReplaceAllString(body, "## Things worth a look") },
		"unknown block":     func(body string) string { return strings.Replace(body, "\n<details>", "\n"+unknown+"<details>", 1) },
		"unknown divider": func(body string) string {
			return strings.Replace(body, "\n---\n", "\n---\n\n> [!NOTE]\n> A new banner.\n\n", 1)
		},
	}
	for i, c := range loadRealHostedCaptures(t) {
		want, err := ExtractHostedFindingsWithBaseline(c.Snapshot, c.Baseline, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
		if err != nil || !want.Complete {
			t.Fatalf("%d: original capture incomplete: %s", i, want.Reason)
		}
		for name, mutate := range mutations {
			snapshot := c.Snapshot
			snapshot.Reviews = append([]HostedReview(nil), c.Snapshot.Reviews...)
			for j := range snapshot.Reviews {
				if publicationActor(snapshot.Reviews[j].Author, c.ProviderActor) {
					snapshot.Reviews[j].Body = mutate(snapshot.Reviews[j].Body)
				}
			}
			got, err := ExtractHostedFindingsWithBaseline(snapshot, c.Baseline, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
			if err != nil || !got.Complete || len(got.Findings) != len(want.Findings) {
				t.Fatalf("%s, %s: complete=%v reason=%s/%s findings=%d want %d err=%v", c.Source, name, got.Complete, got.Reason, got.Publication.Reason, len(got.Findings), len(want.Findings), err)
			}
			located := map[string]string{}
			for _, finding := range want.Findings {
				located[finding.Fingerprint] = hostedFindingLocation(finding)
			}
			for _, finding := range got.Findings {
				if where, ok := located[finding.Fingerprint]; !ok || where != hostedFindingLocation(finding) {
					t.Fatalf("%s, %s: %s at %s, want %q", c.Source, name, finding.Fingerprint, hostedFindingLocation(finding), where)
				}
			}
		}
	}
}

// A fingerprinted summary finding that cannot be located is a lost finding:
// the import must stay incomplete so the lane blocks for attention.
func TestHostedUnreadableMarkedFindingStaysIncomplete(t *testing.T) {
	c := loadRealHostedCaptures(t)[4]
	snapshot := c.Snapshot
	snapshot.Reviews = append([]HostedReview(nil), c.Snapshot.Reviews...)
	changed := false
	for j := range snapshot.Reviews {
		body := snapshot.Reviews[j].Body
		if strings.Contains(body, "<code>internal/server/event_stream.go</code>, lines <code>53</code>") {
			snapshot.Reviews[j].Body = strings.Replace(body, "<code>internal/server/event_stream.go</code>, lines <code>53</code>", "the event stream", 1)
			changed = true
		}
	}
	if !changed {
		t.Fatal("fixture no longer carries the outside-diff location")
	}
	got, _ := ExtractHostedFindingsWithBaseline(snapshot, c.Baseline, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
	if got.Complete {
		t.Fatalf("unlocated marked finding accepted: %d findings", len(got.Findings))
	}
}

func hostedFindingLocation(f HostedFinding) string {
	if f.StartLine == nil || f.EndLine == nil {
		return f.Path
	}
	return fmt.Sprintf("%s:%d-%d", f.Path, *f.StartLine, *f.EndLine)
}

// layoutOnly names table cases that change only CodeRabbit's wording or
// layout. Since 2 Dec 2026 such changes must still import every fingerprinted
// finding; only lost markers, unplaceable findings, disagreeing recognised
// counts and attribution facts keep an import incomplete.
func requireLayoutTolerated(t *testing.T, got HostedFindingInventory) {
	t.Helper()
	if !got.Complete {
		t.Fatalf("layout-only change made the import incomplete: %s/%s", got.Reason, got.Publication.Reason)
	}
	for _, finding := range got.Findings {
		if finding.Fingerprint == "" || finding.Path == "" {
			t.Fatalf("layout-only change lost a finding location: %+v", finding)
		}
	}
}

func layoutOnly(names ...string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}
