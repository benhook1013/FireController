package jobs

import (
	"encoding/json"
	"testing"
)

func TestRetainedHistoryBudgetKeepsAuthoritativeIdentityAllowance(t *testing.T) {
	project := "imported \u2028 project <name>"
	encoded, err := json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	// Removing the retained project field's surrounding quotes leaves
	// its actual encoded contribution; other data still has a fixed budget.
	if !fitsRetainedHistoryState(maxJobContext+len(encoded)-2, len(project)) {
		t.Fatal("ordinary retained project encoding was charged to the response budget")
	}
	if fitsRetainedHistoryState(maxJobContext+6*len(project)+1, len(project)) {
		t.Fatal("retained history allowance grew beyond its authoritative ID")
	}
	if fitsRetainedHistoryState(maxJobContext+1, 0) {
		t.Fatal("empty identity expanded the fixed allowance")
	}
}
