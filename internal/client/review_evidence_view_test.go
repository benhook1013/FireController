package client

import (
	"strings"
	"testing"
)

func TestViewReviewEvidencePagesAndCompacts(t *testing.T) {
	hosted := "<!-- coderabbit-ai-generated:v1 -->\n\n**<picture><img src=\"x.svg\"></picture> Minor**\n\n**Use the retained mapping.**\n\nRead the mapping without the lock.\n\n<!-- ai-agent-prompt:start -->\n\n<details>\n<summary>Prompt to fix issue</summary>\nUpdate the lookup.\n</details>\n\n<!-- ai-agent-prompt:end -->\n\n<!-- fingerprinting:phantom -->"
	e := ReviewEvidence{ID: "review_evidence_x", Capture: ReviewEvidenceCapture{ReviewedFiles: []string{"a.go", "b.go"}}}
	for i := range 5 {
		e.Capture.Findings = append(e.Capture.Findings, ReviewEvidenceFinding{Finding: int64(i), Title: "t", Detail: hosted})
	}
	page := ViewReviewEvidence(e, ReviewEvidenceViewOptions{FindingFrom: 1, FindingLimit: 2, Compact: true})
	if len(page.Capture.Findings) != 2 || page.Capture.Findings[0].Finding != 1 || page.View.FindingsTotal != 5 || page.View.NextFindingFrom == nil || *page.View.NextFindingFrom != 3 || page.View.ReviewedFilesTotal != 2 || len(page.Capture.ReviewedFiles) != 0 {
		t.Fatalf("page = %+v", page.View)
	}
	got := page.Capture.Findings[0].Detail
	if got != "**Minor**\n\n**Use the retained mapping.**\n\nRead the mapping without the lock." {
		t.Fatalf("compact detail = %q", got)
	}
	if e.Capture.Findings[1].Detail != hosted || len(e.Capture.ReviewedFiles) != 2 {
		t.Fatal("view changed the stored evidence")
	}
	last := ViewReviewEvidence(e, ReviewEvidenceViewOptions{FindingFrom: 3})
	if len(last.Capture.Findings) != 2 || last.View.NextFindingFrom != nil || last.Capture.Findings[1].Detail != hosted || !strings.Contains(last.View.Note, "stored zero-based") {
		t.Fatalf("tail page = %+v", last.View)
	}
	if past := ViewReviewEvidence(e, ReviewEvidenceViewOptions{FindingFrom: 9}); len(past.Capture.Findings) != 0 || past.View.FindingFrom != 5 {
		t.Fatalf("past end = %+v", past.View)
	}
}
