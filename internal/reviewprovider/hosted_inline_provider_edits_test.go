package reviewprovider

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// These are real CodeRabbit inline comments from public FireController pull
// requests, as GitHub serves them after later provider edits ("Addressed in
// commit", "Addressed in the latest update", "Confirmed as addressed"); one
// ends at a bare provider reply footer.
type realInlineComment struct {
	Source            string `json:"source"`
	ID                int64  `json:"id"`
	ReviewID          int64  `json:"pull_request_review_id"`
	Path              string `json:"path"`
	Line              *int64 `json:"line"`
	StartLine         *int64 `json:"start_line"`
	OriginalLine      *int64 `json:"original_line"`
	OriginalStartLine *int64 `json:"original_start_line"`
	Side              string `json:"side"`
	Body              string `json:"body"`
}

var realInlineMarker = regexp.MustCompile(`<!-- cr-comment:v1:([a-f0-9]{24}) -->`)

func loadRealInlineComments(t *testing.T) []realInlineComment {
	t.Helper()
	raw, err := os.ReadFile("testdata/coderabbit-inline-comments.json")
	if err != nil {
		t.Fatal(err)
	}
	var comments []realInlineComment
	if err := json.Unmarshal(raw, &comments); err != nil || len(comments) != 6 {
		t.Fatal("fixture unreadable", err, len(comments))
	}
	return comments
}

func realInlineFixture(t *testing.T, declared int) (hfFixture, []realInlineComment) {
	t.Helper()
	comments := loadRealInlineComments(t)
	bodies := make([]string, len(comments))
	for i, c := range comments {
		bodies[i] = c.Body
	}
	f := hfNew(t, bodies, "")
	f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, fmt.Sprintf("posted: %d**", len(comments)), fmt.Sprintf("posted: %d**", declared), 1)
	for i, c := range comments {
		root := &f.snapshot.ReviewComments[i]
		root.Path, root.Side, root.Line, root.StartLine, root.OriginalLine, root.OriginalStartLine = c.Path, c.Side, c.Line, c.StartLine, c.OriginalLine, c.OriginalStartLine
	}
	return f, comments
}

func TestHostedInlineRealCommentsDecodeFromStructuredFieldsAfterProviderEdits(t *testing.T) {
	// One real root groups two fingerprinted findings, so the summary's
	// declared count of seven is proven only by decoding both.
	f, comments := realInlineFixture(t, 7)
	got := hfWant(t, f, true, 7)
	edited := 0
	at := 0
	for i, c := range comments {
		if strings.Contains(c.Body, "Addressed in") || strings.Contains(c.Body, "Confirmed as addressed") {
			edited++
		}
		for _, m := range realInlineMarker.FindAllStringSubmatch(c.Body, -1) {
			finding := got.Findings[at]
			at++
			want := c.OriginalLine
			if finding.Kind != "inline" || finding.Fingerprint != m[1] || finding.CommentID != int64(501+i) || finding.Path != c.Path || finding.Side != c.Side || finding.EndLine == nil || want == nil || *finding.EndLine != *want {
				t.Fatalf("%s: structured identity changed: %+v", c.Source, finding)
			}
			if strings.Contains(finding.Detail, "Addressed in") || strings.Contains(finding.Detail, "Confirmed as addressed") || strings.Contains(finding.Detail, findingCommentFooter) {
				t.Fatalf("%s: provider edit entered finding detail", c.Source)
			}
			if !strings.HasPrefix(c.Body, finding.Detail) && !strings.Contains(c.Body, finding.Detail) {
				t.Fatalf("%s: detail is not an original byte span", c.Source)
			}
		}
	}
	if edited != 5 || at != 7 {
		t.Fatalf("fixture coverage changed: edited=%d markers=%d", edited, at)
	}
}

func TestHostedInlineRealCommentsKeepSummaryCountCrossCheck(t *testing.T) {
	for _, declared := range []int{5, 8} {
		f, _ := realInlineFixture(t, declared)
		got := f.extract(t)
		if got.Complete || got.Publication.State != "ambiguous" || got.Publication.Reason != "root_count_mismatch" {
			t.Fatalf("declared=%d: count cross-check bypassed: %s/%s complete=%v", declared, got.Publication.State, got.Publication.Reason, got.Complete)
		}
	}
}

func TestHostedInlineProviderFooterBoundsGeneratedSource(t *testing.T) {
	comment := "<!-- This is an auto-generated comment by CodeRabbit -->"
	reply := "<!-- This is an auto-generated reply by CodeRabbit -->"
	for _, edit := range []string{
		comment + "\n\n✅ Addressed in commits 19f860d to 794049f",
		comment + "\n\n✅ Addressed in the latest update",
		reply + "\n\n✅ Confirmed as addressed by @synthetic-author\n\n" + comment,
		reply + "\n\n✅ Assessed as accepted",
		comment + "\n\nAny later provider prose, **even bold**.",
	} {
		got := hfWant(t, hfNew(t, []string{hfInline(1) + "\n\n_Source: Path instructions_\n\n" + edit}, ""), true, 1)
		if got.Findings[0].Detail != hfInline(1) || got.Findings[0].Title != "Retain the envelope." {
			t.Fatal("provider edit changed the finding", edit)
		}
	}
	for name, body := range map[string]string{
		"unmarked text before footer": hfInline(1) + "\n\n**Another unmarked finding.**\n\n" + comment,
		"marker after footer":         hfInline(1) + "\n\n" + comment + "\n\n**Later finding.**\n\n" + hfMarker(2),
		"footer only inside a fence":  hfInline(1) + "\n\n```\n" + comment + "\n```\n\n**Another unmarked finding.**",
		"footer before any marker":    "**Retain the envelope.**\n\n" + comment + "\n\nUnmarked.",
	} {
		if got := hfNew(t, []string{body}, "").extract(t); got.Complete {
			t.Fatal("unsupported inline source accepted:", name)
		}
	}
}
