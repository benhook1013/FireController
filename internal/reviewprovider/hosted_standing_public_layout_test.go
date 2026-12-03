package reviewprovider

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

type cleanReviewExcerpt struct {
	URL, Head, Base, Run, Body string
	Files                      int64
}

func cleanReviewExcerpts(t *testing.T) []cleanReviewExcerpt {
	t.Helper()
	raw, err := os.ReadFile("testdata/coderabbit-clean-review-excerpts.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples []cleanReviewExcerpt
	if err := json.Unmarshal(raw, &samples); err != nil || len(samples) != 2 {
		t.Fatalf("public clean review excerpts: %d, %v", len(samples), err)
	}
	return samples
}

var strongReviewSummary = regexp.MustCompile(`(?m)^<summary><strong>(.*)</strong></summary>$`)

// The newer submitted layout keeps the same picture and label directly
// inside summary. Apply that observed presentation to each public excerpt's
// Recent review info without changing its original evidence.
func bareRecentSummaries(t *testing.T, body string) string {
	t.Helper()
	before, recent, found := strings.Cut(body, standingRecentStart)
	if !found {
		t.Fatal("excerpt lacks Recent review info")
	}
	recent, after, found := strings.Cut(recent, standingRecentEnd)
	if !found || !strongReviewSummary.MatchString(recent) {
		t.Fatal("excerpt lacks complete decorated metadata")
	}
	return before + standingRecentStart + strongReviewSummary.ReplaceAllString(recent, "<summary>${1}</summary>") + standingRecentEnd + after
}

func importCleanReviewExcerpt(t *testing.T, sample cleanReviewExcerpt, body string) HostedFindingInventory {
	t.Helper()
	snapshot, intent, poster, bot, earliest := standingTestFixture(t)
	intent.HeadSHA = sample.Head
	trigger, err := HostedTriggerBody(intent)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.IssueComments[0].Body = trigger
	snapshot.IssueComments[1].Body = body
	result, err := ExtractHostedFindings(snapshot, intent, poster, bot, earliest)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestHostedPublicCleanReviewLayouts(t *testing.T) {
	for _, sample := range cleanReviewExcerpts(t) {
		t.Run(sample.URL, func(t *testing.T) {
			for _, view := range []struct{ name, body string }{
				{"public excerpt", sample.Body},
				{"bare summaries", bareRecentSummaries(t, sample.Body)},
			} {
				t.Run(view.name, func(t *testing.T) {
					got := importCleanReviewExcerpt(t, sample, view.body)
					standing := got.Publication.StandingZero
					if !got.Complete || got.Findings == nil || len(got.Findings) != 0 || standing == nil {
						t.Fatalf("clean inventory was held: %s", got.Reason)
					}
					if standing.ProviderRunID != sample.Run || standing.SelectedFiles != sample.Files || standing.Summary.Body != view.body {
						t.Fatal("source run, selected inventory or retained comment changed")
					}
					if base, ok := ResolveHostedComparison(got.Publication, sample.Head, sample.Base, sample.Base); !ok || base != sample.Base {
						t.Fatalf("lost the exact comparison: %q, %v", base, ok)
					}
				})
			}
		})
	}
}

func TestHostedPublicCleanReviewLayoutStillRequiresEmptyInventory(t *testing.T) {
	sample := cleanReviewExcerpts(t)[1]
	body := bareRecentSummaries(t, sample.Body)
	for _, mutation := range []struct{ name, from, to string }{
		{"no affirmative zero", standingTestZeroSentence, "Review finished."},
		{"contradictory actionable section", standingRecentStart, "## Actionable comments\n\n" + standingRecentStart},
		{"positive layout marker", standingRecentStart, "<!-- actionable-findings-layout:v1 -->\n\n" + standingRecentStart},
		{"bad file count", fmt.Sprintf("Files selected for processing: %d", sample.Files), "Files selected for processing: 2"},
		{"wrong coverage head", `"coveredCommitId":"` + sample.Head, `"coveredCommitId":"` + strings.Repeat("a", 40)},
		{"unbalanced presentation", "</summary>\n<dl>", "</summary>\n<blockquote>\n<dl>"},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			if !strings.Contains(body, mutation.from) {
				t.Fatal("fixture mutation did not apply")
			}
			if got := importCleanReviewExcerpt(t, sample, strings.Replace(body, mutation.from, mutation.to, 1)); got.Complete || got.Publication.StandingZero != nil {
				t.Fatalf("incomplete or contradictory inventory imported: %s", got.Reason)
			}
		})
	}
}
