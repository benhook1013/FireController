package reviews

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/benhook1013/FireController/internal/core"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	workspaceState := func() (revision, reports int64) {
		t.Helper()
		err := f.store.DB().QueryRowContext(t.Context(), `SELECT w.revision,
 (SELECT count(*) FROM review_runs r
 WHERE r.project_id=w.project_id AND r.snapshot_id=w.snapshot_id AND r.source=?)
 FROM review_workspace w WHERE w.project_id=?`, subagentSource, f.project).Scan(&revision, &reports)
		if err != nil {
			t.Fatal(err)
		}
		return revision, reports
	}
	beforeRevision, beforeReports := workspaceState()
	if beforeReports != 1 {
		t.Fatalf("fixture has %d reports after first record, want 1", beforeReports)
	}
	replay := subagentRecord(t, f, token, base, "record-once", in)
	if first != replay {
		t.Fatal("replay changed receipt")
	}
	if revision, reports := workspaceState(); revision != beforeRevision || reports != beforeReports {
		t.Fatalf("replay changed workspace revision or report count: (%d, %d), want (%d, %d)",
			revision, reports, beforeRevision, beforeReports)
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
	fix := SubagentUpdateRequest{ExpectedRevision: &now.Revision, Decisions: request.Decisions, Fixes: []SubagentFixInput{{Finding: 0, ExpectedSHA: &empty, FixSHA: strings.Repeat("c", 40), ProofNote: "Focused test passes"}}}
	w = f.call("POST", base+"/"+first.ID+"/updates", token, "fix", fix)
	var fixed SubagentReceipt
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &fixed) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	current := subagentRead(t, f, f.readToken, base+"/"+first.ID)
	if current.Run.Found != 1 || current.Run.Accepted != 1 || current.Run.Fixed != 1 || current.Run.HeadSHA != in.HeadSHA || current.Findings[0].Title != in.Findings[0].Title {
		t.Fatal(current)
	}
	w = f.call("POST", base+"/"+first.ID+"/updates", token, "fix", fix)
	var fixedReplay SubagentReceipt
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &fixedReplay) != nil || fixedReplay != fixed {
		t.Fatal("same-key recovery changed the proof receipt", w.Code, w.Body.String())
	}
	if current.Findings[0].DecidedAt == "" || current.Findings[0].DecidedAt != now.Findings[0].DecidedAt {
		t.Fatal("same decision changed its timestamp while applying the fix", current.Findings[0])
	}
	// A fresh key with identical decision and proof is a semantic no-op, not a new version.
	fix.ExpectedRevision = &current.Revision
	fix.Fixes[0].ExpectedSHA = &current.Findings[0].FixSHA
	w = f.call("POST", base+"/"+first.ID+"/updates", token, "repeat-proof", fix)
	var unchanged SubagentReceipt
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &unchanged) != nil ||
		unchanged.State != "unchanged" || unchanged.Revision != current.Revision {
		t.Fatal("same proof advanced report", w.Code, w.Body.String())
	}
	again := subagentRead(t, f, f.readToken, base+"/"+first.ID)
	if again.Findings[0].DecidedAt != current.Findings[0].DecidedAt {
		t.Fatal("same decision changed its timestamp", again.Findings[0])
	}
	if again.Findings[0].ResolvedAt == "" || again.Findings[0].ResolvedAt != current.Findings[0].ResolvedAt {
		t.Fatal("same proof changed the resolution timestamp", again.Findings[0])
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

// removeFindingTextsForLegacyFixture rebuilds the version-thirteen copied-text
// finding table from the split representation.
func removeFindingTextsForLegacyFixture(t *testing.T, store *core.Store) {
	t.Helper()
	if _, err := store.DB().Exec(`DROP TABLE IF EXISTS review_topology_claims`); err != nil {
		t.Fatal("review topology legacy fixture", err)
	}
	if _, err := store.DB().Exec(`DROP TABLE IF EXISTS review_size_completions`); err != nil {
		t.Fatal("review size legacy fixture", err)
	}
	var split int
	if err := store.DB().QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='review_finding_texts'").Scan(&split); err != nil {
		t.Fatal(err)
	}
	if split == 0 {
		return
	}
	var legacy string
	for _, statement := range HistorySchemaSQLV13() {
		if strings.HasPrefix(statement, "CREATE TABLE review_finding_versions ") {
			legacy = statement
		}
	}
	for _, statement := range []string{`DROP VIEW review_findings`, `ALTER TABLE review_finding_versions RENAME TO split_review_finding_versions`, legacy,
		`INSERT INTO review_finding_versions(project_id,run_id,run_version_revision,pull_number,position,source_finding_id,title,detail,severity,disposition,decision_reason,actor,decided_at,fix_sha,proof_note,resolved_at,route_json,operational_proof_json)
 SELECT f.project_id,f.run_id,f.run_version_revision,f.pull_number,f.position,f.source_finding_id,t.title,t.detail,t.severity,f.disposition,f.decision_reason,f.actor,f.decided_at,f.fix_sha,f.proof_note,f.resolved_at,f.route_json,f.operational_proof_json
 FROM split_review_finding_versions f JOIN review_finding_texts t ON t.project_id=f.project_id AND t.run_id=f.run_id AND t.source_finding_id=f.source_finding_id AND t.text_revision=f.text_revision ORDER BY f.rowid`,
		`DROP TABLE split_review_finding_versions`, `DROP TABLE review_finding_texts`, HistoryReadViewSQLV13()["review_findings"]} {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatal("finding text legacy fixture", err)
		}
	}
}

func removeOperationalProofForLegacyFixture(t *testing.T, store *core.Store) {
	t.Helper()
	removeFindingTextsForLegacyFixture(t, store)
	for _, statement := range []string{`DROP VIEW review_findings`, `ALTER TABLE review_finding_versions DROP COLUMN operational_proof_json`, HistoryReadViewSQLV12()["review_findings"]} {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
}

func removeDeliverySelectionForLegacyFixture(t *testing.T, store *core.Store) {
	t.Helper()
	removeOperationalProofForLegacyFixture(t, store)
	for _, statement := range []string{`DROP VIEW review_pulls`, `ALTER TABLE review_pull_versions DROP COLUMN delivery_selected`, HistoryReadViewSQLV10()["review_pulls"]} {
		if _, err := store.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSubagentFirstUseRetainedOutsideDeliveryAndLaterEnrollment(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing workspace", true: "new workspace"}[fresh], func(t *testing.T) {
			f, token, base := subagentFixture(t)
			if fresh {
				f = newAPIFixture(t)
				token = subagentWriter(t, f)
				base = "/api/v1/projects/" + f.project + "/reviews/subagent-reports"
			}
			in := subagentInput()
			in.PullNumber = 99
			first := subagentRecord(t, f, token, base, "first-use", in)
			if replay := subagentRecord(t, f, token, base, "first-use", in); replay != first {
				t.Fatal("duplicate first use")
			}
			state := subagentRead(t, f, f.readToken, base+"/"+first.ID)
			if state.PullNumber != 99 || state.Run.HeadSHA != in.HeadSHA || state.Run.StartedAt != in.StartedAt || state.Run.FinishedAt != in.FinishedAt || state.Findings[0].Detail != in.Findings[0].Detail {
				t.Fatal("lost original review", state)
			}
			checkQueue := func() {
				t.Helper()
				for _, suffix := range []string{"/queue", "/queue/active", "/queue?view=recent", "/queue?view=merged"} {
					w := f.call("GET", importBase(f)+suffix, f.readToken, "", nil)
					if w.Code != 200 {
						t.Fatal(suffix, w.Code, w.Body.String())
					}
					var page struct {
						Items []struct {
							Number int64 `json:"number"`
						} `json:"items"`
					}
					if json.Unmarshal(w.Body.Bytes(), &page) != nil {
						t.Fatal(w.Body.String())
					}
					for _, p := range page.Items {
						if p.Number == 99 {
							t.Fatal("side PR leaked into Delivery", suffix)
						}
					}
				}
			}
			checkQueue()
			// Parent current metadata is honestly unknown, rather than the reviewed head.
			var selected int
			var head, prState string
			if err := f.store.DB().QueryRow(`SELECT delivery_selected,head_sha,state FROM review_pull_versions WHERE project_id=? AND number=99`, f.project).Scan(&selected, &head, &prState); err != nil || selected != 0 || head != "" || prState != "unknown" {
				t.Fatal("invented source facts", err, selected, head, prState)
			}
			update := SubagentUpdateRequest{ExpectedRevision: &state.Revision, Decisions: []SubagentDecisionInput{{Finding: 0, Disposition: "accepted", Reason: "verified"}}, Finalize: true}
			w := f.call("POST", base+"/"+first.ID+"/updates", token, "finalize-side", update)
			if w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			checkQueue()
			current := subagentRead(t, f, f.readToken, base+"/"+first.ID)
			// A complete explicit queue replacement must retain the independent report.
			var revision int64
			if err := f.store.DB().QueryRow(`SELECT revision FROM review_workspace WHERE project_id=?`, f.project).Scan(&revision); err != nil {
				t.Fatal(err)
			}
			beforeRetirement := historyMigrationDatabaseDigest(t, f)
			scope := transferTestScope(t, f)
			_, err := f.store.Mutate(t.Context(), scope, core.Mutation{Operation: "test.retire.report-only", Target: "99", Key: "execution-retire-report-only", Request: 99}, func(ctx context.Context, tx *sql.Tx) (any, error) {
				return nil, RetireExecutionPull(ctx, tx, scope, 99, "defunct")
			})
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "review_queue_target_missing" {
				t.Fatalf("execution retirement did not require delivery enrollment: %v", err)
			}
			order := queueEditRequest(revision, nil, nil)
			order.Order = []int64{99}
			requireImportResponse(t, queueEditHTTP(f, order, "order-report-only"), 400, "validation_failed")
			retire := queueEditRequest(revision, nil, []RetiredPull{{Number: 99, Reason: "defunct"}})
			requireImportResponse(t, queueEditHTTP(f, retire, "retire-report-only"), 400, "validation_failed")
			if beforeRetirement != historyMigrationDatabaseDigest(t, f) {
				t.Fatal("retiring a report-only target changed retained state")
			}
			replacement := []PullInput{nativePull(1)}
			if !fresh {
				p := samplePull(7, "Independent review target")
				p.State = "open"
				p.HeadSHA = strings.Repeat("a", 40)
				p.Complete = false
				replacement = append(replacement, p)
			}
			f.observe(t, reviewRequest(revision, replacement), "replace-delivery")
			if got := subagentRead(t, f, f.readToken, base+"/"+first.ID); !reflect.DeepEqual(current, got) {
				t.Fatal("queue replacement changed independent review", got)
			}
			checkQueue()
			if err := f.store.DB().QueryRow(`SELECT revision FROM review_workspace WHERE project_id=?`, f.project).Scan(&revision); err != nil {
				t.Fatal(err)
			}
			q := QueuePullInput{Number: 99, Title: "Now selected for delivery", State: "open", HeadSHA: strings.Repeat("c", 40), BaseRef: "main", CIState: "unknown", Mergeability: "unknown"}
			if w := queueEditHTTP(f, queueEditRequest(revision, []QueuePullInput{q}, nil), "enroll-side"); w.Code != 201 {
				t.Fatal(w.Code, w.Body.String())
			}
			if got := subagentRead(t, f, f.readToken, base+"/"+first.ID); !reflect.DeepEqual(current, got) {
				t.Fatal("enrollment changed retained review")
			}
			var visible int
			if err := f.store.DB().QueryRow(`SELECT v.delivery_selected FROM review_current_pulls c JOIN review_pull_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision WHERE c.project_id=? AND c.number=99`, f.project).Scan(&visible); err != nil || visible != 1 {
				t.Fatal("not enrolled", visible, err)
			}
		})
	}
}

func TestDeliveryRecentRunsKeepNewerObservationBesideWorkerHistory(t *testing.T) {
	recent := []RunSummary{{ID: "new-cli", Channel: "cli", FinishedAt: "2026-12-01T00:00:00Z"}, {ID: "older-hosted", Channel: "hosted", StartedAt: "2026-11-15T00:00:00Z"}}
	for _, r := range []RunSummary{
		{ID: "old-worker-1", Channel: "subagent", FinishedAt: "2026-10-01T00:00:00Z"},
		{ID: "old-worker-2", Channel: "subagent", FinishedAt: "2026-10-02T00:00:00Z"},
		{ID: "old-worker-3", Channel: "subagent", FinishedAt: "2026-10-03T00:00:00Z"},
	} {
		recent = addRecentDeliveryRun(recent, r)
	}
	if len(recent) != 3 || recent[0].ID != "new-cli" || recent[1].ID != "older-hosted" || recent[2].ID != "old-worker-3" {
		t.Fatal(recent)
	}
}

func TestSubagentRecordDistinguishesLiveReportFromImportedHistory(t *testing.T) {
	f, token, base := subagentFixture(t)
	check := func(revision int64, source string, imported bool) {
		t.Helper()
		var event string
		err := f.store.DB().QueryRow(`SELECT payload_json FROM events WHERE project_id=? AND event_type='review.observed' AND revision=?`, f.project, revision).Scan(&event)
		var payload struct {
			Source          string `json:"source"`
			ImportedHistory *bool  `json:"imported_history"`
			Coverage        string `json:"coverage"`
		}
		if err != nil || json.Unmarshal([]byte(event), &payload) != nil || payload.Source != source ||
			payload.ImportedHistory == nil || *payload.ImportedHistory != imported || payload.Coverage != "partial" {
			t.Fatalf("wrong review observation provenance: %s (%v)", event, err)
		}
	}
	record := subagentRecord(t, f, token, base, "live-report", subagentInput())
	check(record.Revision, subagentSource, false)
	req := transferAdmissionBatch(1)
	req.ExpectedRevision = &record.Revision
	transfer, _, _ := transferApplyFor(t, f, req, "historical-report")
	check(transfer.Revision, req.Publisher, true)

	// An additive historical transfer to a report-only PR should not
	// prevent later live reports from using the mixed ordering contract.
	side := subagentInput()
	side.PullNumber = 99
	first := subagentRecord(t, f, token, base, "live-side-report", side)
	newer := nativeRun("historical-side-CLI")
	newer.FinishedAt = "2026-01-01T01:05:00Z"
	const cliProducer = "imported-cli-history"
	pull := PullInput{Number: 99, Title: "PR #99", State: "unknown", CIState: "unknown", Mergeability: "unknown", Runs: []RunInput{newer}}
	transferApplyFor(t, f, transferRequest(first.Revision, TransferGroup{Source: cliProducer, Pulls: []PullInput{pull}}), "historical-side-report")
	subagentRecord(t, f, token, base, "live-side-report-after-import", side)
	var list RunsResponse
	nativeRead(t, f, "/pulls/99/runs?limit=3", &list)
	if len(list.Items) != 3 || list.Items[0].ID != runOpaqueID(f.project, cliProducer, newer.SourceRunID) {
		t.Fatalf("report-only history did not preserve the newest run first: %+v", list.Items)
	}
}

func TestSubagentRedundantFinalizePreservesReportRevision(t *testing.T) {
	f, token, base := subagentFixture(t)
	report := subagentInput()
	report.Finalized = true
	report.Findings = []SubagentFindingInput{}
	first := subagentRecord(t, f, token, base, "already-final", report)
	path := base + "/" + first.ID + "/updates"
	req := SubagentUpdateRequest{ExpectedRevision: &first.Revision, Finalize: true}
	before := subagentRead(t, f, token, base+"/"+first.ID)
	const worker = "redundant-finalizer"
	if _, err := f.store.DB().Exec(`INSERT INTO workers VALUES(?,?,?)`, f.project, worker, worker); err != nil {
		t.Fatal(err)
	}
	call := func() *httptest.ResponseRecorder {
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-FC-Worker", worker)
		r.Header.Set("Idempotency-Key", "redundant-finalize")
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		return w
	}
	post := call()
	var out SubagentReceipt
	if post.Code != http.StatusOK || json.Unmarshal(post.Body.Bytes(), &out) != nil || out.ID != first.ID ||
		out.State != "unchanged" || out.Revision != before.Revision {
		t.Fatalf("redundant finalization changed report receipt: %d %s", post.Code, post.Body.String())
	}
	after := subagentRead(t, f, token, base+"/"+first.ID)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("redundant finalization changed report: before=%+v after=%+v", before, after)
	}
	pref, err := ReadFollowing(t.Context(), f.store.DB(), f.project, worker, report.PullNumber)
	if err != nil || pref.Revision != 0 {
		t.Fatalf("redundant finalization recorded participation: %+v (%v)", pref, err)
	}
	replay := call()
	if replay.Code != post.Code || replay.Body.String() != post.Body.String() {
		t.Fatalf("redundant finalize receipt did not replay: %d %s", replay.Code, replay.Body.String())
	}
}

func TestSubagentRecordAndUpdatePreserveCompleteDeliveryWithIncompleteRun(t *testing.T) {
	f, token, base := subagentFixture(t)
	p := samplePull(7, "Complete Delivery PR")
	p.HeadSHA = strings.Repeat("a", 40)
	run := nativeRun("incomplete-delivery-run")
	run.Complete = false
	run.Finalized = false
	p.Runs = []RunInput{run}
	f.observe(t, reviewRequest(1, []PullInput{p}), "delivery-complete-with-incomplete-run")
	var before, after PullResponse
	nativeRead(t, f, "/pulls/7", &before)
	if !before.Pull.Complete || len(before.Pull.RecentRuns) != 1 || before.Pull.RecentRuns[0].Complete {
		t.Fatalf("fixture did not retain independent completeness facts: %+v", before.Pull)
	}
	record := subagentRecord(t, f, token, base, "preserve-delivery-completeness", subagentInput())
	nativeRead(t, f, "/pulls/7", &after)
	if !after.Pull.Complete || after.Pull.Title != p.Title || after.Pull.HeadSHA != p.HeadSHA || after.Pull.RunCount != 2 {
		t.Fatalf("worker report changed Delivery PR facts: %+v", after.Pull)
	}
	update := SubagentUpdateRequest{ExpectedRevision: &record.Revision, Decisions: []SubagentDecisionInput{
		{Finding: 0, Disposition: "rejected", Reason: "Reviewed source evidence"},
	}, Finalize: true}
	reportPath := base + "/" + record.ID
	response := f.call(http.MethodPost, reportPath+"/updates", token, "preserve-delivery-on-update", update)
	if response.Code != http.StatusOK {
		t.Fatalf("worker report finalization failed: %d %s", response.Code, response.Body.String())
	}
	updated := subagentRead(t, f, token, reportPath)
	if updated.Revision <= record.Revision || !updated.Run.Finalized || updated.Findings[0].Disposition != "rejected" {
		t.Fatalf("worker report was not updated: %+v", updated)
	}
	nativeRead(t, f, "/pulls/7", &after)
	if !after.Pull.Complete || after.Pull.Title != p.Title || after.Pull.HeadSHA != p.HeadSHA || after.Pull.RunCount != 2 {
		t.Fatalf("worker report update changed Delivery PR facts: %+v", after.Pull)
	}
}

func TestSubagentRecordMixedOrderUsesEventTimeAndPreservesPinnedHistory(t *testing.T) {
	f, token, base := subagentFixture(t)
	p := nativePull(7)
	for i, id := range []string{"recent", "tied"} {
		run := nativeRun(id)
		run.FinishedAt = []string{"2026-01-01T02:05:00+01:00", "2026-01-01T01:02:00Z"}[i]
		p.Runs = append(p.Runs, run)
	}
	req := reviewRequest(1, []PullInput{p})
	f.observe(t, req, "subagent-mixed-delivery-seed")
	old := subagentRecord(t, f, token, base, "existing-worker-tie", subagentInput())
	var before, after, historical PullResponse
	nativeRead(t, f, "/pulls/7", &before)
	newReport := subagentRecord(t, f, token, base, "reported-later-not-newest", subagentInput())
	deliveryRecent, deliveryTie := runOpaqueID(f.project, req.Source, "recent"), runOpaqueID(f.project, req.Source, "tied")
	ids := func(rs []RunSummary) []string {
		result := make([]string, 0, len(rs))
		for _, run := range rs {
			result = append(result, run.ID)
		}
		return result
	}
	nativeRead(t, f, "/pulls/7", &after)
	var page RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=4", &page)
	nativeRead(t, f, "/pulls/7?snapshot="+before.SnapshotID, &historical)
	want := []string{deliveryRecent, deliveryTie, newReport.ID, old.ID}
	if !reflect.DeepEqual(ids(page.Items), want) || !reflect.DeepEqual(ids(after.Pull.RecentRuns), want[:3]) {
		t.Fatalf("mixed order ignored event times or stable ties: page=%v recent=%v want=%v", ids(page.Items), ids(after.Pull.RecentRuns), want)
	}
	// The worker appends physically after the Delivery run, but at the
	// same finish time Delivery comes first in the mixed timeline.
	var deliveryOrder, workerOrder int
	if err := f.store.DB().QueryRow(`SELECT
		(SELECT run_order FROM review_current_runs WHERE project_id=?1 AND id=?2),
		(SELECT run_order FROM review_current_runs WHERE project_id=?1 AND id=?3)`,
		f.project, deliveryTie, newReport.ID).Scan(&deliveryOrder, &workerOrder); err != nil {
		t.Fatal(err)
	}
	if workerOrder <= deliveryOrder {
		t.Fatalf("fixture did not distinguish physical and mixed tie order: Delivery %d, worker %d", deliveryOrder, workerOrder)
	}
	var cursor string
	for i, id := range want {
		var timeline RunsResponse
		path := "/pulls/7/runs?view=timeline&limit=1"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		nativeRead(t, f, path, &timeline)
		if len(timeline.Items) != 1 || timeline.Items[0].ID != id {
			t.Fatalf("timeline page %d: want %s, got %v", i+1, id, ids(timeline.Items))
		}
		if more := i+1 < len(want); timeline.HasMore != more || (timeline.Cursor != "") != more {
			t.Fatalf("timeline page %d: continuation does not match remaining history", i+1)
		}
		cursor = timeline.Cursor
	}
	if !reflect.DeepEqual(ids(historical.Pull.RecentRuns), []string{deliveryRecent, deliveryTie, old.ID}) {
		t.Fatalf("pinned mixed ordering changed: %v", ids(historical.Pull.RecentRuns))
	}
	if err := ValidateCurrentRunOrder(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
}

func TestSubagentPureHistoryRemainsAppendOrdered(t *testing.T) {
	f, token, base := subagentFixture(t)
	newer := subagentInput()
	newer.StartedAt, newer.FinishedAt = "2026-02-01T01:00:00Z", "2026-02-01T01:02:00Z"
	first := subagentRecord(t, f, token, base, "pure-newer-event-first", newer)
	last := subagentRecord(t, f, token, base, "pure-older-event-last", subagentInput())
	var page RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=2", &page)
	if len(page.Items) != 2 || page.Items[0].ID != last.ID || page.Items[1].ID != first.ID {
		t.Fatal("pure worker history should stay append-ordered", page.Items)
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

func TestDeliveryGrowthAndReorderPreserveReportOnlyMembership(t *testing.T) {
	f := newAPIFixture(t)
	one, two, three := nativePull(1), nativePull(2), nativePull(3)
	f.observe(t, reviewRequest(0, []PullInput{one, two}), "delivery-seed")
	base := importBase(f) + "/subagent-reports"
	in := subagentInput()
	in.PullNumber = 99
	side := subagentRecord(t, f, subagentWriter(t, f), base, "report-only", in)
	report := subagentRead(t, f, f.readToken, base+"/"+side.ID)

	type retainedMembership struct {
		start, position, pullIntervals, runIntervals int64
	}
	readMembership := func() retainedMembership {
		t.Helper()
		var got retainedMembership
		if err := f.store.DB().QueryRow(`
			SELECT c.start_revision, c.position,
				(SELECT count(*) FROM review_pull_memberships m WHERE m.project_id=c.project_id AND m.number=c.number),
				(SELECT count(*) FROM review_run_memberships m WHERE m.project_id=c.project_id AND m.pull_number=c.number)
			FROM review_current_pulls c WHERE c.project_id=? AND c.number=?`, f.project, in.PullNumber).
			Scan(&got.start, &got.position, &got.pullIntervals, &got.runIntervals); err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := readMembership()
	if before.pullIntervals != 1 || before.runIntervals != 1 {
		t.Fatalf("expected one report-only pull and run interval, got %+v", before)
	}

	var first, continuation QueueResponse
	nativeRead(t, f, "/queue?limit=1", &first)
	if first.Cursor == "" || len(first.Items) != 1 || first.Items[0].Number != 1 {
		t.Fatalf("unexpected initial Delivery page: %+v", first)
	}
	path := "/queue?limit=1&cursor=" + url.QueryEscape(first.Cursor)
	pinned := nativeRead(t, f, path, &continuation)
	if continuation.SnapshotID != first.SnapshotID || len(continuation.Items) != 1 || continuation.Items[0].Number != 2 {
		t.Fatalf("unexpected initial Delivery continuation: %+v", continuation)
	}

	f.observe(t, reviewRequest(first.Revision, []PullInput{three, two, one}), "delivery-grow-and-reorder")
	var current QueueResponse
	nativeRead(t, f, "/queue?limit=10", &current)
	if len(current.Items) != 3 || current.Items[0].Number != 3 || current.Items[1].Number != 2 || current.Items[2].Number != 1 {
		t.Fatalf("unexpected grown Delivery order: %+v", current)
	}
	if got := nativeRead(t, f, path, &continuation); !bytes.Equal(got, pinned) {
		t.Fatal("Delivery change moved pinned continuation")
	}
	if got := readMembership(); got != before {
		t.Fatalf("Delivery change rewrote report-only pull or run membership: %+v -> %+v", before, got)
	}
	if got := subagentRead(t, f, f.readToken, base+"/"+side.ID); !reflect.DeepEqual(got, report) {
		t.Fatal("Delivery change rewrote the independent report")
	}
}
