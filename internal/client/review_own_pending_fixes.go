package client

import (
	"fmt"
	"strings"
)

// OwnPendingFix names one of the PR's own accepted findings with no fix yet.
type OwnPendingFix struct {
	EvidenceID string `json:"evidence_id"`
	Finding    int64  `json:"finding"`
}

const maxOwnPendingFixItems = 5

func validOwnPendingFixes(count int64, items []OwnPendingFix) bool {
	if count < 0 || count > maxIncomingRoutePending || len(items) > maxOwnPendingFixItems || int64(len(items)) > count || count > 0 && len(items) == 0 {
		return false
	}
	for _, item := range items {
		if !validReviewOpaqueID(item.EvidenceID, "review_evidence_") || item.Finding < 0 || item.Finding > 99 {
			return false
		}
	}
	return true
}

// OwnPendingFixesAction tells the PR's worker that its own accepted findings
// still need fix evidence. Finalized review counts do not wait for fixes, so a
// finalized review is not a finished PR. Empty when none are pending.
func OwnPendingFixesAction(number, pending int64, items []OwnPendingFix) string {
	if number < 1 || pending < 1 {
		return ""
	}
	noun := "findings have"
	if pending == 1 {
		noun = "finding has"
	}
	named := make([]string, 0, len(items))
	for _, item := range items {
		named = append(named, fmt.Sprintf("%s finding %d", item.EvidenceID, item.Finding))
	}
	more := ""
	if int64(len(items)) < pending {
		more = fmt.Sprintf(" (first %d listed)", len(items))
	}
	return fmt.Sprintf("%d accepted %s no fix recorded on PR #%d: %s%s. This PR is not done until each is fixed. Read each with reviews adjudication EVIDENCE_ID (MCP review_adjudication_read), then record the fix with reviews fix (review_finding_fix) or reviews operational-fix (review_finding_operational_fix); reviews operations --pr %d (review_operations_list) lists completed results still needing fixes.", pending, noun, number, strings.Join(named, ", "), more, number)
}
