package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func partialHistoryPull() PullInput {
	pull := samplePull(8, "Retained partial history")
	pull.Runs = []RunInput{{SourceRunID: "partial-history", Channel: "manual", Scope: "bounded", Outcome: "unknown", Found: 2, Accepted: 1, Finalized: true, Findings: []Finding{{SourceFindingID: "first", Title: "First immutable title", Detail: "First immutable detail", Severity: "medium", Disposition: "accepted"}}}}
	return pull
}

func historyReadBody(t *testing.T, f *apiFixture, snapshot string) string {
	t.Helper()
	response := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/runs/"+runOpaqueID(f.project, "test-import", "partial-history")+"?snapshot="+snapshot, f.readToken, "", nil)
	if response.Code != 200 {
		t.Fatal("historical detail unavailable", response.Code, response.Body.String())
	}
	return response.Body.String()
}

func TestFinalizedHistoryPreservesEnrichmentAcrossOmittedRunGaps(t *testing.T) {
	f := newAPIFixture(t)
	pull := partialHistoryPull()
	first := f.observe(t, reviewRequest(0, []PullInput{pull}), "history-first")["id"].(string)
	firstBody := historyReadBody(t, f, first)
	// Omitting a run does not erase earlier finalized source authority.
	empty := pull
	empty.Runs = nil
	f.observe(t, reviewRequest(1, []PullInput{empty}), "history-gap")
	pull.Runs[0].Findings = append(pull.Runs[0].Findings, Finding{SourceFindingID: "second", Title: "Second immutable title", Detail: "Second immutable detail", Severity: "low", Disposition: "rejected"})
	added := f.observe(t, reviewRequest(2, []PullInput{pull}), "history-enrichment")["id"].(string)
	addedBody := historyReadBody(t, f, added)
	f.observe(t, reviewRequest(3, []PullInput{empty}), "history-second-gap")
	for _, test := range []struct {
		name   string
		change func(*PullInput)
	}{
		{"remove-added-finding", func(p *PullInput) { p.Runs[0].Findings = p.Runs[0].Findings[:1] }},
		{"replace-old-text", func(p *PullInput) { p.Runs[0].Findings[0].Detail = "Replacement old detail" }},
		{"replace-new-text", func(p *PullInput) { p.Runs[0].Findings[1].Title = "Replacement added title" }},
		{"change-count", func(p *PullInput) { p.Runs[0].Found++ }},
		{"change-identity", func(p *PullInput) { p.Runs[0].Scope = "other comparison" }},
		{"unfinalize", func(p *PullInput) { p.Runs[0].Finalized = false }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var changed PullInput
			data, _ := json.Marshal(pull)
			if err := json.Unmarshal(data, &changed); err != nil {
				t.Fatal(err)
			}
			test.change(&changed)
			before := [3]int{countRows(t, f.store, "review_snapshots"), countRows(t, f.store, "events"), countRows(t, f.store, "receipts")}
			response := f.call("POST", "/api/v1/projects/"+f.project+"/reviews/observations", f.admin, test.name, reviewRequest(4, []PullInput{changed}))
			if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "observation_conflict") {
				t.Fatal("historical source invariant lost", response.Code, response.Body.String())
			}
			if before != ([3]int{countRows(t, f.store, "review_snapshots"), countRows(t, f.store, "events"), countRows(t, f.store, "receipts")}) {
				t.Fatal("historical conflict partially committed")
			}
		})
	}
	pull.Runs[0].Findings[0].ProofNote = "Current accepted proof correction"
	f.observe(t, reviewRequest(4, []PullInput{pull}), "history-proof-correction")
	if historyReadBody(t, f, first) != firstBody || historyReadBody(t, f, added) != addedBody {
		t.Fatal("new observations rewrote historical detail")
	}
	var mismatches int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_runs r JOIN review_snapshots s ON s.project_id=r.project_id AND s.snapshot_id=r.snapshot_id WHERE r.snapshot_revision!=s.revision`).Scan(&mismatches); err != nil || mismatches != 0 {
		t.Fatal("new run did not retain owning revision", mismatches, err)
	}
}

func TestFinalizedHistoryLookupUsesOrderedSourceIndex(t *testing.T) {
	f := newAPIFixture(t)
	pull := partialHistoryPull()
	f.observe(t, reviewRequest(0, []PullInput{pull}), "query-plan-source")
	rows, err := f.store.DB().Query("EXPLAIN QUERY PLAN "+finalizedRunQuery, f.project, "test-import", pull.Runs[0].SourceRunID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "USING INDEX review_run_versions_source_revision") || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN review_run_versions") {
		t.Fatal("finalized lookup scans or sorts history", plan)
	}
	// The selected source can be read with a bounded read-only transaction.
	tx, err := f.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := validateFinalizedCounts(context.Background(), tx, f.project, "test-import", []PullInput{pull}); err != nil {
		t.Fatal(err)
	}
}
