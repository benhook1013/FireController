package reviews

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func subagentFixture(t *testing.T) (*apiFixture, string, string) {
	t.Helper()
	f := newAPIFixture(t)
	p := samplePull(7, "Independent review target")
	p.State = "open"
	p.Complete = false
	p.HeadSHA = strings.Repeat("a", 40)
	f.observe(t, reviewRequest(0, []PullInput{p}), "subagent-seed")
	return f, subagentWriter(t, f), "/api/v1/projects/" + f.project + "/reviews/subagent-reports"
}
func subagentWriter(t *testing.T, f *apiFixture) string {
	t.Helper()
	token := "subagent-writer-token-00000000000000000"
	sum := sha256.Sum256([]byte(token))
	if _, err := f.store.DB().Exec(`INSERT INTO credentials(id,principal_id,token_sha256,is_admin,revoked) VALUES('subagent-writer','subagent-principal',?,0,0)`, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('subagent-writer',?,1,1)`, f.project); err != nil {
		t.Fatal(err)
	}
	return token
}
func subagentInput() SubagentRecordRequest {
	return SubagentRecordRequest{PullNumber: 7, HeadSHA: strings.Repeat("b", 40), Reviewer: "Independent agent", Scope: "Database invariants", StartedAt: "2026-01-01T01:00:00Z", FinishedAt: "2026-01-01T01:02:00Z", Findings: []SubagentFindingInput{{Title: "Retain owner identity", Detail: "**Proof** in `source.go:12`.", Severity: "high"}}}
}
func subagentRecord(t *testing.T, f *apiFixture, token, base, key string, in SubagentRecordRequest) SubagentReceipt {
	t.Helper()
	w := f.call(http.MethodPost, base, token, key, in)
	var out SubagentReceipt
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.State != "recorded" || !subagentRunID.MatchString(out.ID) {
		t.Fatal("record", w.Code, w.Body.String())
	}
	return out
}
func subagentRead(t *testing.T, f *apiFixture, token, path string) SubagentReport {
	t.Helper()
	w := f.call(http.MethodGet, path, token, "", nil)
	var out SubagentReport
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatal("read", w.Code, w.Body.String())
	}
	return out
}
func TestSubagentWorkerLifecycleStableRevisionAndFrozenCounts(t *testing.T) {
	f, token, base := subagentFixture(t)
	in := subagentInput()
	first := subagentRecord(t, f, token, base, "record-once", in)
	replay := subagentRecord(t, f, token, base, "record-once", in)
	if first != replay {
		t.Fatal("replay duplicated")
	}
	state := subagentRead(t, f, f.readToken, base+"/"+first.ID)
	if state.Revision != first.Revision || state.Run.Source != subagentSource || state.Run.Channel != "subagent" || state.Run.HeadSHA != in.HeadSHA || state.Run.Finalized || state.Run.Found != 1 || state.Findings[0].Detail != in.Findings[0].Detail {
		t.Fatal(state)
	}
	oldSnapshot := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/runs/"+first.ID, f.readToken, "", nil)
	initialVersion := state.Revision
	// This independent append advances workspace only, leaving report CAS stable.
	other := in
	other.Findings = []SubagentFindingInput{}
	other.Finalized = true
	subagentRecord(t, f, token, base, "other-report", other)
	if subagentRead(t, f, f.readToken, base+"/"+first.ID).Revision != initialVersion {
		t.Fatal("unrelated append changed CAS")
	}
	request := SubagentUpdateRequest{ExpectedRevision: &initialVersion, Decisions: []SubagentDecisionInput{{Finding: 0, Disposition: "accepted", Reason: "Confirmed against source"}}, Finalize: true}
	w := f.call("POST", base+"/"+first.ID+"/updates", token, "decide-finalize", request)
	var updated SubagentReceipt
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &updated) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	now := subagentRead(t, f, f.readToken, base+"/"+first.ID)
	if !now.Run.Finalized || now.Run.Accepted != 1 || now.Findings[0].FixSHA != "" {
		t.Fatal(now)
	}
	empty := ""
	fix := SubagentUpdateRequest{ExpectedRevision: &now.Revision, Fixes: []SubagentFixInput{{Finding: 0, ExpectedSHA: &empty, FixSHA: strings.Repeat("c", 40), ProofNote: "Focused test passes"}}}
	w = f.call("POST", base+"/"+first.ID+"/updates", token, "fix", fix)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	current := subagentRead(t, f, f.readToken, base+"/"+first.ID)
	if current.Run.Found != 1 || current.Run.Accepted != 1 || current.Run.Fixed != 1 || current.Run.HeadSHA != in.HeadSHA || current.Findings[0].Title != in.Findings[0].Title {
		t.Fatal(current)
	}
	if w = f.call("POST", base+"/"+first.ID+"/updates", token, "fix", fix); w.Code != 200 {
		t.Fatal("same-key recovery failed")
	}
	// Original pinned history remains the original unadjudicated report.
	var detail RunDetailResponse
	if oldSnapshot.Code != http.StatusOK || json.Unmarshal(oldSnapshot.Body.Bytes(), &detail) != nil || detail.Run.ID != first.ID {
		t.Fatal("initial detail did not return its snapshot and run identity", oldSnapshot.Code, oldSnapshot.Body.String())
	}
	suffix, ok := strings.CutPrefix(detail.SnapshotID, "review_snapshot_")
	if decoded, err := hex.DecodeString(suffix); !ok || err != nil || len(decoded) != 16 {
		t.Fatal("initial detail returned invalid snapshot", detail.SnapshotID)
	}
	old := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/runs/"+first.ID+"?snapshot="+detail.SnapshotID, f.readToken, "", nil)
	if old.Code != 200 || !strings.Contains(old.Body.String(), `"disposition":"unadjudicated"`) {
		t.Fatal("historical source changed")
	}
}
func TestSubagentTimelinePreservesOriginalFinalizedSeverity(t *testing.T) {
	f, token, base := subagentFixture(t)
	in := subagentInput()
	first := subagentRecord(t, f, token, base, "severity-report", in)
	reportPath := base + "/" + first.ID
	readTimeline := func() RunSummary {
		t.Helper()
		var response RunsResponse
		nativeRead(t, f, "/pulls/7/runs?view=timeline&channel=subagent", &response)
		if len(response.Items) != 1 || response.Items[0].ID != first.ID {
			t.Fatal("wrong timeline report", response.Items)
		}
		return response.Items[0]
	}
	if before := readTimeline(); before.Finalized || before.Accepted != 0 {
		t.Fatal("unfinalized run already counted", before)
	}
	update := func(key, disposition string, finalize bool) SubagentReport {
		t.Helper()
		version := subagentRead(t, f, f.readToken, reportPath).Revision
		req := SubagentUpdateRequest{ExpectedRevision: &version, Decisions: []SubagentDecisionInput{{Finding: 0, Disposition: disposition, Reason: "Reviewed ordinary source evidence"}}, Finalize: finalize}
		resp := f.call(http.MethodPost, reportPath+"/updates", token, key, req)
		if resp.Code != http.StatusOK {
			t.Fatal(resp.Code, resp.Body.String())
		}
		return subagentRead(t, f, f.readToken, reportPath)
	}
	update("severity-finalize", "accepted", true)
	firstFinalized := readTimeline()
	current := update("severity-correction", "rejected", false)
	if current.Findings[0].Disposition != "rejected" || current.Run.Accepted != 1 || !current.Run.Finalized {
		t.Fatal("expected a corrected decision and unchanged frozen accepted inventory", current)
	}
	want := AcceptedSeverity{Major: 1, Complete: true}
	if corrected := readTimeline(); corrected.Accepted != 1 || corrected.AcceptedSeverity == nil || *corrected.AcceptedSeverity != want || firstFinalized.AcceptedSeverity == nil || *firstFinalized.AcceptedSeverity != want {
		t.Fatal("timeline did not retain the severity at first finalization", firstFinalized, corrected)
	}
}

func TestSubagentZeroAndAtomicValidationAuth(t *testing.T) {
	f, token, base := subagentFixture(t)
	zero := subagentInput()
	zero.Findings = []SubagentFindingInput{}
	zero.Finalized = true
	r := subagentRecord(t, f, token, base, "zero-review", zero)
	state := subagentRead(t, f, f.readToken, base+"/"+r.ID)
	if !state.Run.Finalized || state.Run.Found != 0 || len(state.Findings) != 0 {
		t.Fatal(state)
	}
	original := subagentInput()
	created := subagentRecord(t, f, token, base, "report", original)
	before := importDatabaseState(t, f)
	for _, body := range []string{`null`, `{}`, `{"pull_number":7,"head_sha":null}`, `{"pull_number":7,"head_sha":"` + strings.Repeat("b", 40) + `","reviewer":"x","scope":"x","started_at":"2026-01-01T00:00:00Z","finished_at":"2026-01-01T00:01:00Z","findings":null}`, `{"pull_number":7,"head_sha":"` + strings.Repeat("b", 40) + `","reviewer":"x","scope":"x","started_at":"2026-01-01T00:00:00Z","finished_at":"2026-01-01T00:01:00Z","findings":[{"title":"x","severity":"high"}]}`, `{"provider":"coderabbit"}`} {
		if w := f.call("POST", base, token, "invalid", json.RawMessage(body)); w.Code != 400 {
			t.Fatal("invalid accepted", w.Code)
		}
	}
	if w := f.call("POST", base, f.readToken, "readonly", original); w.Code != 403 {
		t.Fatal("reader wrote", w.Code)
	}
	req := SubagentUpdateRequest{ExpectedRevision: &created.Revision, Decisions: []SubagentDecisionInput{{Finding: 0, Disposition: "accepted", Reason: "verified"}, {Finding: 9, Disposition: "rejected", Reason: "bad index"}}}
	if w := f.call("POST", base+"/"+created.ID+"/updates", token, "bad-later", req); w.Code != 400 {
		t.Fatal(w.Code, w.Body.String())
	}
	if !reflect.DeepEqual(before, importDatabaseState(t, f)) {
		t.Fatal("invalid or failed batch left effects")
	}
}

func TestSubagentLiveProducerCannotBeForgedOrOverwrittenByImport(t *testing.T) {
	f, token, base := subagentFixture(t)
	in := subagentInput()
	created := subagentRecord(t, f, token, base, "live", in)
	state := subagentRead(t, f, f.readToken, base+"/"+created.ID)
	run := RunInput{SourceRunID: state.Run.SourceRunID, Channel: "subagent", HeadSHA: in.HeadSHA, Reviewer: in.Reviewer, Scope: in.Scope, Outcome: "completed", Attributable: true, Complete: true, StartedAt: in.StartedAt, FinishedAt: in.FinishedAt, Found: 1, Findings: []Finding{state.Findings[0].Finding}}
	pull := samplePull(7, "Independent review target")
	pull.State = "open"
	pull.HeadSHA = strings.Repeat("a", 40)
	pull.Complete = false
	pull.Runs = []RunInput{run}
	before := importDatabaseState(t, f)
	for _, forged := range []bool{false, true} {
		changed := pull
		changed.Runs = append([]RunInput(nil), pull.Runs...)
		changed.Runs[0].Findings = append([]Finding(nil), run.Findings...)
		if forged {
			changed.Runs[0].SourceRunID = "forged-live-report"
		} else {
			changed.Runs[0].Findings[0].Detail = "rewritten unfinalized capture"
		}
		req := transferRequest(state.Revision, TransferGroup{Source: subagentSource, Pulls: []PullInput{changed}})
		preview := f.call("POST", "/api/v1/projects/"+f.project+"/reviews/transfer/preview", f.admin, "", req)
		if preview.Code != 409 {
			t.Fatal("history transfer altered live producer", preview.Code, preview.Body.String())
		}
		obs := reviewRequest(state.Revision, []PullInput{changed})
		obs.Source = subagentSource
		if w := f.call("POST", "/api/v1/projects/"+f.project+"/reviews/observations", f.admin, "forged-observation", obs); w.Code != 409 {
			t.Fatal("observation altered live producer", w.Code, w.Body.String())
		}
	}
	if !reflect.DeepEqual(before, importDatabaseState(t, f)) {
		t.Fatal("rejected imports left effects")
	}
	// A byte-equivalent retained copy remains usable for deliberate history transfer.
	transferPreviewFor(t, f, transferRequest(state.Revision, TransferGroup{Source: subagentSource, Pulls: []PullInput{pull}}))
}

func TestSubagentRecordPreservesCompletePRFacts(t *testing.T) {
	f, token, base := subagentFixture(t)
	p := samplePull(7, "Independent review target")
	p.State = "open"
	p.HeadSHA = strings.Repeat("a", 40)
	f.observe(t, reviewRequest(1, []PullInput{p}), "complete-pr-observation")
	subagentRecord(t, f, token, base, "independent-complete-pr", subagentInput())
	w := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/pulls/7", f.readToken, "", nil)
	var out PullResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || !out.Pull.Complete || out.Pull.HeadSHA != p.HeadSHA || out.Pull.CIState != p.CIState {
		t.Fatal("report replaced PR facts", w.Code, w.Body.String())
	}
}

func TestSubagentReportFollowsPullThroughDeliveryPlacement(t *testing.T) {
	f := newAPIFixture(t)
	token := subagentWriter(t, f)
	base := importBase(f) + "/subagent-reports"
	created := subagentRecord(t, f, token, base, "independent-report", subagentInput())
	reportPath := base + "/" + created.ID
	initial := subagentRead(t, f, f.readToken, reportPath)
	p := samplePull(7, "Delivery metadata")
	p.Runs = []RunInput{{SourceRunID: "delivery-retained", Channel: "cli", Scope: "delivery observation", Outcome: "unknown"}}
	other := samplePull(8, "Other Delivery pull")
	queued := reviewRequest(created.Revision, []PullInput{p, other})
	f.observe(t, queued, "delivery-select")
	assertReport := func(wantRuns int64, wantSelected bool) {
		t.Helper()
		got := subagentRead(t, f, f.readToken, reportPath)
		if !reflect.DeepEqual(got, initial) {
			t.Fatal("Delivery placement changed independent review", got)
		}
		var selected, complete bool
		var runs int64
		if err := f.store.DB().QueryRow(`SELECT v.delivery_selected,v.run_count,v.complete FROM review_current_pulls c JOIN review_pull_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision WHERE c.project_id=? AND c.number=7`, f.project).Scan(&selected, &runs, &complete); err != nil || selected != wantSelected || runs != wantRuns || complete != wantSelected {
			t.Fatalf("Delivery=%v runs=%d complete=%v, want %v, %d, %v; err=%v", selected, runs, complete, wantSelected, wantRuns, wantSelected, err)
		}
		assertCurrentSummaryReduction(t, f, 7)
	}
	assertReport(2, true)
	retired := reviewRequest(created.Revision+1, []PullInput{other})
	retired.Retired = []RetiredPull{{Number: 7, Reason: "superseded"}}
	f.observe(t, retired, "delivery-retire")
	assertReport(1, false)
	// A replacement may omit the already retired pull and explicitly retire
	// another at position zero. The retained marker must not collide.
	replacement := reviewRequest(created.Revision+2, nil)
	replacement.Retired = []RetiredPull{{Number: 8, Reason: "defunct"}}
	f.observe(t, replacement, "delivery-omit-retired")
	assertReport(1, false)
	var position int
	var reason string
	if err := f.store.DB().QueryRow(`SELECT c.position,v.reason FROM review_current_retired c JOIN review_retired_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision JOIN review_retired_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision WHERE c.project_id=? AND c.number=7`, f.project).Scan(&position, &reason); err != nil || position != 1 || reason != "superseded" {
		t.Fatalf("retained marker position=%d reason=%q err=%v", position, reason, err)
	}
	update := SubagentUpdateRequest{ExpectedRevision: &initial.Revision, Decisions: []SubagentDecisionInput{{Finding: 0, Disposition: "rejected", Reason: "Verified existing coverage"}}, Finalize: true}
	w := f.call(http.MethodPost, reportPath+"/updates", token, "adjudicate-retired-report", update)
	if w.Code != http.StatusOK {
		t.Fatalf("retired Delivery pull's report cannot be updated: %d %s", w.Code, w.Body.String())
	}
	if got := subagentRead(t, f, f.readToken, reportPath); !got.Run.Finalized || got.Findings[0].Disposition != "rejected" {
		t.Fatal("independent report adjudication did not survive retirement", got)
	}
	f.observe(t, reviewRequest(created.Revision+4, []PullInput{p}), "delivery-reactivate")
	var markers int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_current_retired WHERE project_id=? AND number=7`, f.project).Scan(&markers); err != nil || markers != 0 {
		t.Fatalf("explicit enrollment left retirement marker: count=%d err=%v", markers, err)
	}
}

// A local clock time sent as UTC (NZ is UTC+13) must not record a future review.
func TestSubagentRecordRefusesFutureTimes(t *testing.T) {
	now := "2026-12-05T11:40:00Z"
	in := subagentInput()
	in.StartedAt, in.FinishedAt = "2026-12-05T11:30:00Z", "2026-12-05T11:43:00Z"
	if _, err := subagentRun(in, "validation", "actor", now); err != nil {
		t.Fatal("past and skew-bounded times refused", err)
	}
	for _, times := range [][2]string{
		{"2026-12-06T00:30:00Z", "2026-12-06T00:32:00Z"},
		{"2026-12-05T11:30:00Z", "2026-12-06T00:32:00Z"},
		{"2026-12-05T11:30:00Z", "2026-12-05T11:46:00Z"},
	} {
		in.StartedAt, in.FinishedAt = times[0], times[1]
		if _, err := subagentRun(in, "validation", "actor", now); err == nil || !strings.Contains(err.Error(), "future") {
			t.Fatal("future review time accepted", times, err)
		}
	}
	in.StartedAt, in.FinishedAt = "2026-12-06T00:30:00+13:00", "2026-12-06T00:35:00+13:00"
	if _, err := subagentRun(in, "validation", "actor", now); err != nil {
		t.Fatal("explicit offset refused", err)
	}
}
