package reviews

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func historyObservationFixture(t *testing.T) *apiFixture {
	t.Helper()
	f := newAPIFixture(t)
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	return f
}
func historyObservationCounts(t *testing.T, f *apiFixture, want map[string]int) {
	t.Helper()
	for table, expected := range want {
		var count int
		if err := f.store.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != expected {
			t.Fatal("unexpected typed retained count", table, count, expected, err)
		}
	}
}
func historyObservationPost(t *testing.T, f *apiFixture, req ObservationRequest, key string) Receipt {
	t.Helper()
	response := f.call(http.MethodPost, "/api/v1/projects/"+f.project+"/reviews/observations", f.admin, key, req)
	var receipt Receipt
	if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &receipt) != nil {
		t.Fatal("versioned observation refused", response.Code, response.Body.String())
	}
	return receipt
}

func TestHistoryObservationVersionedReplayCASAndOldCursors(t *testing.T) {
	f := historyObservationFixture(t)
	base := "/api/v1/projects/" + f.project + "/reviews"
	pull := partialHistoryPull()
	pull.Runs = append(pull.Runs, RunInput{SourceRunID: "other-run", Channel: "cli", Scope: "focused", Outcome: "unknown", Findings: []Finding{}, CoverageLimits: []string{}})
	attempt := Attempt{SourceAttemptID: "attempt-one", Channel: "manual", State: "active", StartedAt: "2026-10-01T00:00:00Z", SourceRunID: pull.Runs[0].SourceRunID}
	pull.Attempts = []Attempt{attempt}
	initial := reviewRequest(0, []PullInput{pull, samplePull(9, "Merged retained")})
	firstResponse := f.call("POST", base+"/observations", f.admin, "versioned-first", initial)
	var first Receipt
	if firstResponse.Code != 201 || json.Unmarshal(firstResponse.Body.Bytes(), &first) != nil {
		t.Fatal(firstResponse.Code, firstResponse.Body.String())
	}
	var queue QueueResponse
	nativeRead(t, f, "/queue?limit=1", &queue)
	var runPage RunsResponse
	nativeRead(t, f, "/pulls/8/runs?limit=1", &runPage)
	if !queue.HasMore || queue.Cursor == "" || !runPage.HasMore || runPage.Cursor == "" {
		t.Fatal("bounded initial continuations missing")
	}
	runID := runOpaqueID(f.project, initial.Source, pull.Runs[0].SourceRunID)
	var oldDetail RunDetailResponse
	oldBytes := nativeRead(t, f, "/runs/"+runID+"?snapshot="+first.ID, &oldDetail)
	duration := int64(60)
	pull.Attempts = append([]Attempt(nil), pull.Attempts...) // Keep the first request immutable for exact retry.
	pull.Attempts[0].State = "completed"
	pull.Attempts[0].FinishedAt = "2026-10-01T00:01:00Z"
	pull.Attempts[0].DurationSeconds = &duration
	second := historyObservationPost(t, f, reviewRequest(1, []PullInput{pull, samplePull(9, "Merged retained")}), "versioned-attempt-update")
	historyObservationCounts(t, f, map[string]int{"review_snapshots": 2, "review_run_versions": 2, "review_finding_versions": 1, "review_attempt_versions": 2, "review_pull_versions": 3, "events": 2, "receipts": 2})
	beforeReplay := historyViewsDigest(t, f)
	replay := f.call("POST", base+"/observations", f.admin, "versioned-first", initial)
	if replay.Code != 201 || replay.Body.String() != firstResponse.Body.String() || beforeReplay != historyViewsDigest(t, f) {
		t.Fatal("old exact-key replay changed receipt or state", replay.Code, replay.Body.String())
	}
	changed := initial
	changed.Source = "changed-source"
	for _, test := range []struct {
		name, key, token string
		req              ObservationRequest
		code             int
	}{
		{"changed same key", "versioned-first", f.admin, changed, 409},
		{"stale CAS", "new-stale-key", f.admin, initial, 409},
		{"read-only writer", "readonly-key", f.readToken, reviewRequest(2, []PullInput{pull}), 403},
	} {
		response := f.call("POST", base+"/observations", test.token, test.key, test.req)
		if response.Code != test.code || historyViewsDigest(t, f) != beforeReplay {
			t.Fatal("rejected observation changed state", test.name, response.Code)
		}
	}
	var tail QueueResponse
	nativeRead(t, f, "/queue?limit=1&cursor="+url.QueryEscape(queue.Cursor), &tail)
	var runTail RunsResponse
	nativeRead(t, f, "/pulls/8/runs?limit=1&cursor="+url.QueryEscape(runPage.Cursor), &runTail)
	if tail.SnapshotID != first.ID || len(tail.Items) != 1 || tail.Items[0].Number != 9 || tail.Items[0].State != "merged" || runTail.SnapshotID != first.ID || len(runTail.Items) != 1 || runTail.Items[0].ID != runID {
		t.Fatal("old continuation followed current pointer")
	}
	var current AttemptsResponse
	nativeRead(t, f, "/pulls/8/attempts", &current)
	var historical AttemptsResponse
	nativeRead(t, f, "/pulls/8/attempts?snapshot="+first.ID, &historical)
	if current.SnapshotID != second.ID || current.Items[0].State != "completed" || historical.Items[0].State != "active" || historical.Items[0].DurationSeconds != nil {
		t.Fatal("attempt version was not snapshot-qualified")
	}
	if historyViewsDigest(t, f) != beforeReplay {
		t.Fatal("GET changed typed state")
	}
	omitted := samplePull(8, pull.Title)
	thirdReq := reviewRequest(2, []PullInput{omitted})
	thirdReq.Retired = []RetiredPull{{Number: 9, Reason: "superseded"}}
	third := historyObservationPost(t, f, thirdReq, "versioned-omit")
	var empty RunsResponse
	nativeRead(t, f, "/pulls/8/runs", &empty)
	if len(empty.Items) != 0 {
		t.Fatal("omitted run remains current")
	}
	if r := f.call("GET", base+"/pulls/9", f.readToken, "", nil); r.Code != 404 {
		t.Fatal("retired pull remains current", r.Code)
	}
	var retired string
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT reason FROM review_retired_pulls WHERE project_id=? AND snapshot_id=? AND number=9`, f.project, third.ID).Scan(&retired); err != nil || retired != "superseded" {
		t.Fatal("retirement not versioned", retired, err)
	}
	fourth := historyObservationPost(t, f, reviewRequest(3, []PullInput{samplePull(9, "Merged retained"), pull}), "versioned-return-reorder")
	historyObservationCounts(t, f, map[string]int{"review_run_versions": 2, "review_finding_versions": 1, "review_attempt_versions": 2, "review_retired_versions": 1})
	var afterReturn RunsResponse
	nativeRead(t, f, "/pulls/8/runs", &afterReturn)
	if afterReturn.SnapshotID != fourth.ID || len(afterReturn.Items) != 2 {
		t.Fatal("return failed")
	}
	var oldGap RunsResponse
	nativeRead(t, f, "/pulls/8/runs?snapshot="+third.ID, &oldGap)
	if len(oldGap.Items) != 0 {
		t.Fatal("return resurrected omitted gap")
	}
	var pinned RunDetailResponse
	if got := nativeRead(t, f, "/runs/"+runID+"?snapshot="+first.ID, &pinned); string(got) != string(oldBytes) {
		t.Fatal("later observations changed old exact detail")
	}
	if err := ValidateHistoryReferences(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryObservationFinalizedCumulativeFindingsSurviveOmission(t *testing.T) {
	f := historyObservationFixture(t)
	pull := partialHistoryPull()
	first := historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "finalized-first")
	var original RunDetailResponse
	originalBytes := nativeRead(t, f, "/runs/"+runOpaqueID(f.project, "test-import", pull.Runs[0].SourceRunID)+"?snapshot="+first.ID, &original)
	empty := samplePull(pull.Number, pull.Title)
	historyObservationPost(t, f, reviewRequest(1, []PullInput{empty}), "finalized-gap")
	pull.Runs[0].Findings = append(pull.Runs[0].Findings, Finding{SourceFindingID: "second", Title: "Second known title", Detail: "Second known body", Severity: "low", Disposition: "rejected"})
	enriched := historyObservationPost(t, f, reviewRequest(2, []PullInput{pull}), "finalized-enriched")
	historyObservationPost(t, f, reviewRequest(3, []PullInput{empty}), "finalized-next-gap")
	for _, test := range []struct {
		name   string
		change func(*PullInput)
	}{
		{"drop-known", func(p *PullInput) { p.Runs[0].Findings = p.Runs[0].Findings[:1] }},
		{"replace-first", func(p *PullInput) { p.Runs[0].Findings[0].Detail = "replacement" }},
		{"replace-added", func(p *PullInput) { p.Runs[0].Findings[1].Title = "replacement" }},
		{"change-count", func(p *PullInput) { p.Runs[0].Found++ }},
		{"change-owner", func(p *PullInput) { p.Number = 9 }},
		{"change-comparison", func(p *PullInput) { p.Runs[0].Scope = "changed" }},
		{"reopen", func(p *PullInput) { p.Runs[0].Finalized = false }},
	} {
		var changed PullInput
		encoded, _ := json.Marshal(pull)
		if err := json.Unmarshal(encoded, &changed); err != nil {
			t.Fatal(err)
		}
		test.change(&changed)
		req := reviewRequest(4, []PullInput{changed})
		if changed.Number != pull.Number {
			req.Queue = append([]PullInput{empty}, req.Queue...)
		}
		before := historyViewsDigest(t, f)
		response := f.call("POST", "/api/v1/projects/"+f.project+"/reviews/observations", f.admin, test.name, req)
		if response.Code != 409 || !strings.Contains(response.Body.String(), "observation_conflict") || before != historyViewsDigest(t, f) {
			t.Fatal("finalized history protection lost", test.name, response.Code, response.Body.String())
		}
	}
	pull.Runs[0].Findings[0].ProofNote = "Reviewed correction"
	historyObservationPost(t, f, reviewRequest(4, []PullInput{pull}), "finalized-correction")
	historyObservationCounts(t, f, map[string]int{"review_run_versions": 3, "review_finding_versions": 5})
	var old RunDetailResponse
	if got := nativeRead(t, f, "/runs/"+runOpaqueID(f.project, "test-import", pull.Runs[0].SourceRunID)+"?snapshot="+first.ID, &old); string(got) != string(originalBytes) {
		t.Fatal("correction rewrote original")
	}
	var added RunDetailResponse
	nativeRead(t, f, "/runs/"+runOpaqueID(f.project, "test-import", pull.Runs[0].SourceRunID)+"?snapshot="+enriched.ID, &added)
	if len(added.Findings) != 2 || added.Findings[0].ProofNote != "" {
		t.Fatal("later correction rewrote enrichment")
	}
	rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+finalizedRunQuery, f.project, "test-import", pull.Runs[0].SourceRunID)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, " | ")
	if !strings.Contains(joined, "review_run_versions_source_revision") || strings.Contains(joined, "TEMP B-TREE") || strings.Contains(joined, "SCAN review_run_versions") {
		t.Fatal("finalized lookup did not use exact producer/version index", joined)
	}
}

func TestHistoryObservationRunAndAttemptIdentityAcrossOmission(t *testing.T) {
	f := historyObservationFixture(t)
	pull := samplePull(8, "Identity owner")
	pull.Runs = []RunInput{{SourceRunID: "nonfinalized", Channel: "cli", HeadSHA: strings.Repeat("a", 40), Scope: "focused", Outcome: "unknown"}}
	pull.Attempts = []Attempt{{SourceAttemptID: "settled", Channel: "cli", HeadSHA: strings.Repeat("a", 40), State: "completed", StartedAt: "2026-10-01T00:00:00Z", FinishedAt: "2026-10-01T00:01:00Z", TriggerID: "known-trigger"}}
	historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "identity-first")
	empty := samplePull(8, pull.Title)
	historyObservationPost(t, f, reviewRequest(1, []PullInput{empty}), "identity-gap")
	for index, change := range []func(*PullInput){func(p *PullInput) { p.Number = 9 }, func(p *PullInput) { p.Runs[0].HeadSHA = strings.Repeat("b", 40) }, func(p *PullInput) { p.Attempts[0].State = "active" }, func(p *PullInput) { p.Attempts[0].TriggerID = "" }} {
		var candidate PullInput
		raw, _ := json.Marshal(pull)
		if err := json.Unmarshal(raw, &candidate); err != nil {
			t.Fatal(err)
		}
		change(&candidate)
		req := reviewRequest(2, []PullInput{candidate})
		if candidate.Number != 8 {
			req.Queue = append([]PullInput{empty}, req.Queue...)
		}
		before := historyViewsDigest(t, f)
		response := f.call("POST", "/api/v1/projects/"+f.project+"/reviews/observations", f.admin, fmt.Sprintf("identity-conflict-%d", index), req)
		if response.Code != 409 || before != historyViewsDigest(t, f) {
			t.Fatal("omission reset source identity", index, response.Code, response.Body.String())
		}
	}
	historyObservationPost(t, f, reviewRequest(2, []PullInput{pull}), "identity-return")
	historyObservationCounts(t, f, map[string]int{"review_run_versions": 1, "review_attempt_versions": 1})
}

func TestAdjacentIdenticalDeliverySkipsReviewOnlyCatalogWrites(t *testing.T) {
	f, token, base := subagentFixture(t)
	in := subagentInput()
	in.PullNumber = 99
	report := subagentRecord(t, f, token, base, "independent-report", in)
	p := nativePull(7)
	p.HeadSHA = strings.Repeat("a", 40)
	p.Runs = []RunInput{{SourceRunID: "incoming-run", Channel: "cli", Scope: "selected comparison", Outcome: "unknown"}}

	now := time.Now().UTC().Truncate(time.Second)
	var prior string
	if err := f.store.DB().QueryRow(`SELECT s.observed_at FROM review_snapshots s JOIN review_workspace w USING(project_id,snapshot_id) WHERE w.project_id=?`, f.project).Scan(&prior); err != nil {
		t.Fatal(err)
	}
	previous, err := time.Parse(time.RFC3339Nano, prior)
	if err != nil {
		t.Fatal(err)
	}
	if previous.After(now) {
		now = previous
	}

	first := reviewRequest(report.Revision, []PullInput{p})
	first.ObservedAt = now.Add(time.Second).Format(time.RFC3339Nano)
	initial := historyObservationPost(t, f, first, "delivery-with-worker-history")
	if _, err := f.store.DB().Exec(`CREATE TRIGGER assert_no_unused_catalog_write BEFORE INSERT ON review_current_totals
      WHEN NEW.pull_number=99 BEGIN SELECT RAISE(ABORT,'unnecessary catalog refresh'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`CREATE TRIGGER assert_no_unused_catalog_update BEFORE UPDATE ON review_current_totals
      WHEN OLD.pull_number=99 OR NEW.pull_number=99 BEGIN SELECT RAISE(ABORT,'unnecessary catalog refresh'); END`); err != nil {
		t.Fatal(err)
	}
	repeat := reviewRequest(initial.Revision, []PullInput{p})
	repeat.ObservedAt = now.Add(2 * time.Second).Format(time.RFC3339Nano)
	same := historyObservationPost(t, f, repeat, "identical-delivery")
	if same.Revision != initial.Revision+1 || same.ID == initial.ID {
		t.Fatal(same)
	}
	var count int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_pulls WHERE project_id=? AND snapshot_id IN (?,?) AND number=99`, f.project, initial.ID, same.ID).Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	p.Title = "Changed Delivery payload"
	p.Runs = nil
	different := reviewRequest(same.Revision, []PullInput{p})
	different.ObservedAt = now.Add(3 * time.Second).Format(time.RFC3339Nano)
	changed := historyObservationPost(t, f, different, "different-delivery-same-layout")
	var presentTitle string
	if err := f.store.DB().QueryRow(`SELECT title FROM review_pulls WHERE project_id=? AND snapshot_id=? AND number=7`, f.project, changed.ID).Scan(&presentTitle); err != nil || presentTitle != p.Title {
		t.Fatal(presentTitle, err)
	}
	var oldRuns, newRuns, privateRuns int
	if err := f.store.DB().QueryRow(`SELECT
     (SELECT count(*) FROM review_runs WHERE project_id=?1 AND snapshot_id=?2 AND pull_number=7),
     (SELECT count(*) FROM review_runs WHERE project_id=?1 AND snapshot_id=?3 AND pull_number=7),
     (SELECT count(*) FROM review_runs WHERE project_id=?1 AND snapshot_id=?3 AND pull_number=99)`, f.project, same.ID, changed.ID).Scan(&oldRuns, &newRuns, &privateRuns); err != nil || oldRuns != 1 || newRuns != 0 || privateRuns != 1 {
		t.Fatalf("stable refresh changed private or pinned history: old=%d new=%d private=%d err=%v", oldRuns, newRuns, privateRuns, err)
	}
	extra := samplePull(8, "new Delivery parent")
	reshaped := reviewRequest(changed.Revision, []PullInput{p, extra})
	reshaped.ObservedAt = now.Add(4 * time.Second).Format(time.RFC3339Nano)
	full := historyObservationPost(t, f, reshaped, "reshape-delivery")
	if full.Revision != changed.Revision+1 {
		t.Fatal(full)
	}
	var retainedRuns int
	if err := f.store.DB().QueryRow(`SELECT run_count FROM review_current_totals WHERE project_id=? AND pull_number=99`, f.project).Scan(&retainedRuns); err != nil || retainedRuns != 1 {
		t.Fatal("full Delivery reshape changed independent report totals", retainedRuns, err)
	}
}

func TestDeliveryMixedRecentRunsMatchRetainedOrderAndKeepPinnedHistory(t *testing.T) {
	f, token, path := subagentFixture(t)
	report := subagentRecord(t, f, token, path, "mixed-order-worker", subagentInput())
	var before PullResponse
	nativeRead(t, f, "/pulls/7", &before)
	if len(before.Pull.RecentRuns) != 1 || before.Pull.RecentRuns[0].ID != report.ID {
		t.Fatal("worker report not retained before observation", before.Pull.RecentRuns)
	}
	pull := nativePull(7)
	for i, id := range []string{"first-but-newest", "older-tie-first", "older-tie-last", "oldest"} {
		run := nativeRun(id)
		run.FinishedAt = []string{"2026-01-01T02:10:01+01:00", "2026-01-01T00:01:01Z", "2026-01-01T00:01:01Z", "2026-01-01T00:00:01Z"}[i]
		pull.Runs = append(pull.Runs, run)
	}
	req := reviewRequest(before.Revision, []PullInput{pull})
	f.observe(t, req, "mixed-order-delivery")
	want := []string{runOpaqueID(f.project, req.Source, "first-but-newest"), report.ID, runOpaqueID(f.project, req.Source, "older-tie-last")}
	var current PullResponse
	nativeRead(t, f, "/pulls/7", &current)
	runIDs := func(runs []RunSummary) []string {
		out := make([]string, 0, len(runs))
		for _, run := range runs {
			out = append(out, run.ID)
		}
		return out
	}
	if current.Pull.RunCount != 5 || !slices.Equal(runIDs(current.Pull.RecentRuns), want) {
		t.Fatalf("compact pulls must keep newest anywhere in Delivery plus worker: %+v", current.Pull)
	}
	var runs RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=3", &runs)
	if !slices.Equal(runIDs(runs.Items), want) {
		t.Fatal("authoritative indexed order diverged", runIDs(runs.Items), want)
	}
	var stored string
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT recent_runs_json FROM review_pulls WHERE project_id=? AND snapshot_id=? AND number=7`, f.project, current.SnapshotID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if err := validateCurrentRecentSummary(t.Context(), f.store.DB(), f.project, 7, stored); err != nil {
		t.Fatal("later writers cannot validate the compact summary", err)
	}
	if err := ValidateCurrentRunOrder(t.Context(), f.store.DB()); err != nil {
		t.Fatal("retained physical placement disagrees with its index", err)
	}
	// Mixing a worker with Delivery creates a durable ordering witness. An
	// identical adjacent observation must not re-stage it even though a
	// changed same-layout observation will retain that worker's placement.
	readBasis := func(revision int64) runOrderBasis {
		t.Helper()
		basis, err := effectiveRunOrderBasis(t.Context(), f.store.DB(), f.project, 7, revision)
		if err != nil {
			t.Fatal(err)
		}
		return basis
	}
	originalBasis := readBasis(current.Revision)
	if originalBasis.revision != current.Revision {
		t.Fatalf("fixture did not create an ordering witness: %+v", originalBasis)
	}
	repeated := historyObservationPost(t, f, reviewRequest(current.Revision, []PullInput{pull}), "mixed-order-identical-adjacent")
	if basis := readBasis(repeated.Revision); basis != originalBasis || repeated.Revision != current.Revision+1 {
		t.Fatalf("identical adjacent publication restaged the ordering witness: %+v", basis)
	}
	// A changed Delivery payload uses the actual merge path, not the
	// exact-adjacent-payload shortcut. The worker's equal placement must
	// retain its physical pointer and the prior signed continuation.
	var workerStart, workerOrder int64
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT start_revision,run_order FROM review_current_runs WHERE project_id=? AND id=?`, f.project, report.ID).Scan(&workerStart, &workerOrder); err != nil {
		t.Fatal(err)
	}
	pull.Title = "Merged report order with updated metadata"
	revised := reviewRequest(repeated.Revision, []PullInput{pull})
	later := historyObservationPost(t, f, revised, "worker-placement-unchanged")
	if basis := readBasis(later.Revision); basis.revision != later.Revision {
		t.Fatalf("changed same-layout publication did not reconcile ordering: %+v", basis)
	}
	var gotStart, gotOrder int64
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT start_revision,run_order FROM review_current_runs WHERE project_id=? AND id=?`, f.project, report.ID).Scan(&gotStart, &gotOrder); err != nil || gotStart != workerStart || gotOrder != workerOrder {
		t.Fatal("matched worker membership was rewritten", gotStart, gotOrder, workerStart, workerOrder, err)
	}
	var updated PullResponse
	nativeRead(t, f, "/pulls/7", &updated)
	if later.ID != updated.SnapshotID || updated.Pull.Title != pull.Title || updated.Pull.RunCount != 5 || !slices.Equal(runIDs(updated.Pull.RecentRuns), want) {
		t.Fatal("changed observation did not preserve exact merged compact result", updated.Pull)
	}
	var pinnedRuns RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=3&cursor="+url.QueryEscape(runs.Cursor), &pinnedRuns)
	if pinnedRuns.SnapshotID != current.SnapshotID || !slices.Equal(runIDs(pinnedRuns.Items), []string{
		runOpaqueID(f.project, req.Source, "older-tie-first"), runOpaqueID(f.project, req.Source, "oldest"),
	}) {
		t.Fatal("unchanged worker placement affected a signed earlier continuation", pinnedRuns)
	}
	attempt := nativeAttempt("unrelated-after-observation", "active")
	mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Attempt: &attempt})
	var afterAttempt PullResponse
	nativeRead(t, f, "/pulls/7", &afterAttempt)
	if afterAttempt.Pull.AttemptCount != 1 || !slices.Equal(runIDs(afterAttempt.Pull.RecentRuns), want) {
		t.Fatal("unrelated native attempt changed the mixed front", afterAttempt.Pull)
	}
	var pinned PullResponse
	nativeRead(t, f, "/pulls/7?snapshot="+before.SnapshotID, &pinned)
	if !slices.Equal(runIDs(pinned.Pull.RecentRuns), []string{report.ID}) {
		t.Fatal("mixed observation changed pinned history", pinned.Pull.RecentRuns)
	}
}

func TestDeliveryMixedCompactFrontAllowsLaterNativePublication(t *testing.T) {
	f, token, path := subagentFixture(t)
	report := subagentRecord(t, f, token, path, "later-native-worker", subagentInput())
	var before PullResponse
	nativeRead(t, f, "/pulls/7", &before)
	pull := nativePull(7)
	delivery := nativeRun("newer-than-worker")
	delivery.FinishedAt = "2026-01-01T02:00:00Z"
	pull.Runs = []RunInput{delivery}
	req := reviewRequest(before.Revision, []PullInput{pull})
	f.observe(t, req, "later-native-delivery")
	var after PullResponse
	nativeRead(t, f, "/pulls/7", &after)
	want := runOpaqueID(f.project, req.Source, delivery.SourceRunID)
	if len(after.Pull.RecentRuns) != 2 || after.Pull.RecentRuns[0].ID != want || after.Pull.RecentRuns[1].ID != report.ID {
		t.Fatal("test requires a newer Delivery run and older retained worker report", after.Pull.RecentRuns)
	}
	attempt := nativeAttempt("otherwise-unrelated", "active")
	mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Attempt: &attempt})
	nativeRead(t, f, "/pulls/7", &after)
	if after.Pull.AttemptCount != 1 || len(after.Pull.RecentRuns) != 2 || after.Pull.RecentRuns[0].ID != want || after.Pull.RecentRuns[1].ID != report.ID {
		t.Fatal("native publication changed the mixed compact front", after.Pull)
	}
}

func TestDeliveryWorkerPresenceProbesIndexedPullsWithoutDeduplication(t *testing.T) {
	f := historyObservationFixture(t)
	for _, tc := range []struct {
		name, query, tableAlias string
		args                    []any
	}{
		{"legacy", workerReportPresenceQuery(2), "c", []any{7, 99, f.project, subagentSource}},
		{"basis-enabled", indexedWorkerReportPresenceQuery(2), "t", []any{7, 99, f.project}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var plan []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				plan = append(plan, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(plan, " | ")
			if (!strings.Contains(joined, "CORRELATED") && !strings.Contains(joined, " EXISTS USING ")) ||
				!strings.Contains(joined, "SEARCH "+tc.tableAlias+" ") ||
				!strings.Contains(joined, "project_id=? AND pull_number=?") || strings.Contains(joined, "TEMP B-TREE") {
				t.Fatal("mixed-source detection must short-circuit indexed existence for each requested pull", joined)
			}
		})
	}
}

func TestFirstWorkerReportOrdersExistingDeliveryRunsByEventTime(t *testing.T) {
	f, token, path := subagentFixture(t)
	pull := nativePull(7)
	newest, oldest := nativeRun("delivery-newest"), nativeRun("delivery-oldest")
	newest.FinishedAt, oldest.FinishedAt = "2026-01-01T12:00:00Z", "2026-01-01T10:00:00Z"
	pull.Runs = []RunInput{newest, oldest}
	before := reviewRequest(1, []PullInput{pull})
	historyObservationPost(t, f, before, "pre-worker-delivery-order")

	worker := subagentInput()
	worker.FinishedAt = "2026-01-01T11:00:00Z"
	report := subagentRecord(t, f, token, path, "first-mixed-worker", worker)
	want := []string{runOpaqueID(f.project, before.Source, newest.SourceRunID), report.ID, runOpaqueID(f.project, before.Source, oldest.SourceRunID)}

	var detail PullResponse
	nativeRead(t, f, "/pulls/7", &detail)
	got := make([]string, 0, len(detail.Pull.RecentRuns))
	for _, run := range detail.Pull.RecentRuns {
		got = append(got, run.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("mixed compact order: got %v want %v", got, want)
	}
	const route = "/pulls/7/runs?limit=1"
	var history []string
	cursor := ""
	for range len(want) {
		pageRoute := route
		if cursor != "" {
			pageRoute += "&cursor=" + url.QueryEscape(cursor)
		}
		var page RunsResponse
		nativeRead(t, f, pageRoute, &page)
		wantMore := len(history) < len(want)-1
		if len(page.Items) != 1 || page.SnapshotID != detail.SnapshotID || page.HasMore != wantMore || (page.Cursor != "") != wantMore {
			t.Fatalf("wrong mixed page %d (want HasMore and cursor: %t): %+v", len(history)+1, wantMore, page)
		}
		history = append(history, page.Items[0].ID)
		cursor = page.Cursor
	}
	if !slices.Equal(history, want) {
		t.Fatalf("mixed paginated order: got %v want %v", history, want)
	}
}
