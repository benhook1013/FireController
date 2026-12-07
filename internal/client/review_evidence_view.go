package client

import (
	"regexp"
	"strings"
)

// ReviewEvidenceViewOptions selects an agent-sized view of retained evidence.
// The zero value returns the full evidence unchanged.
type ReviewEvidenceViewOptions struct {
	FindingFrom  int
	FindingLimit int // zero means every finding from FindingFrom
	Compact      bool
}

// Active reports whether the options select anything other than the full evidence.
func (o ReviewEvidenceViewOptions) Active() bool {
	return o.FindingFrom > 0 || o.FindingLimit > 0 || o.Compact
}

type ReviewEvidenceViewInfo struct {
	FindingFrom        int    `json:"finding_from"`
	FindingsReturned   int    `json:"findings_returned"`
	FindingsTotal      int    `json:"findings_total"`
	NextFindingFrom    *int   `json:"next_finding_from,omitempty"`
	Compact            bool   `json:"compact"`
	ReviewedFilesTotal int    `json:"reviewed_files_total"`
	Note               string `json:"note"`
}

// ReviewEvidenceView is retained evidence with a selected finding page. It is a
// read-side view only: stored evidence and finding indexes are unchanged.
type ReviewEvidenceView struct {
	ReviewEvidence
	View ReviewEvidenceViewInfo `json:"view"`
}

var (
	agentPromptBlock = regexp.MustCompile(`(?s)<!-- ai-agent-prompt:start -->.*?<!-- ai-agent-prompt:end -->`)
	htmlComment      = regexp.MustCompile(`(?s)<!--.*?-->`)
	pictureTag       = regexp.MustCompile(`(?s)<picture>.*?</picture>\s?`)
	extraBlankLines  = regexp.MustCompile(`\n{3,}`)
)

// CompactFindingDetail drops only provider presentation that repeats or
// decorates the finding: CodeRabbit's agent-prompt block (a restatement of the
// same finding), HTML comments and icon markup. The finding prose is kept.
func CompactFindingDetail(detail string) string {
	out := agentPromptBlock.ReplaceAllString(detail, "")
	out = htmlComment.ReplaceAllString(out, "")
	out = pictureTag.ReplaceAllString(out, "")
	out = extraBlankLines.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

// ViewReviewEvidence returns a page of findings and, when compact, finding
// detail without provider decoration and without the reviewed file list.
func ViewReviewEvidence(e ReviewEvidence, o ReviewEvidenceViewOptions) ReviewEvidenceView {
	all := e.Capture.Findings
	from := o.FindingFrom
	if from > len(all) {
		from = len(all)
	}
	end := len(all)
	if o.FindingLimit > 0 && from+o.FindingLimit < end {
		end = from + o.FindingLimit
	}
	page := make([]ReviewEvidenceFinding, 0, end-from)
	for _, finding := range all[from:end] {
		if o.Compact {
			finding.Detail = CompactFindingDetail(finding.Detail)
		}
		page = append(page, finding)
	}
	info := ReviewEvidenceViewInfo{FindingFrom: from, FindingsReturned: len(page), FindingsTotal: len(all), Compact: o.Compact, ReviewedFilesTotal: len(e.Capture.ReviewedFiles)}
	if end < len(all) {
		next := end
		info.NextFindingFrom = &next
	}
	info.Note = "Finding indexes are the stored zero-based indexes used by decide/fix calls."
	if o.Compact {
		info.Note += " Compact view: CodeRabbit agent-prompt blocks, HTML comments and icons are left out of detail and reviewed_files is empty; read without compact for the full stored text."
	}
	e.Capture.Findings = page
	if o.Compact {
		e.Capture.ReviewedFiles = []string{}
	}
	return ReviewEvidenceView{ReviewEvidence: e, View: info}
}
