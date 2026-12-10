package reviews

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

func TestActiveQueueFiltersBeforePagingPinsSnapshotAndConserves(t *testing.T) {
	f := newAPIFixture(t)
	base := importBase(f)
	if _, err := f.store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('active-other-cursor','Other',702,'owner/other')`); err != nil {
		t.Fatal(err)
	}
	otherProject := "/api/v1/projects/active-other-cursor/reviews/queue/active"
	if _, err := f.store.DB().Exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('review-read-credential','active-other-cursor',1,0)`); err != nil {
		t.Fatal(err)
	}
	if r := f.call("GET", otherProject, f.readToken, "", nil); r.Code != http.StatusOK {
		t.Fatalf("same reader must be authorized on both projects: %d %s", r.Code, r.Body.String())
	}
	empty := f.call("GET", base+"/queue/active", f.readToken, "", nil)
	var initial ActiveQueueResponse
	if empty.Code != 200 || json.Unmarshal(empty.Body.Bytes(), &initial) != nil || initial.Configured || initial.Items == nil || len(initial.Items) != 0 || initial.SnapshotID != "" || initial.Revision != 0 || initial.HasMore {
		t.Fatal("invalid unconfigured queue", empty.Body.String())
	}
	var pulls []PullInput
	for n := int64(1); n <= 20; n++ {
		p := samplePull(n, fmt.Sprintf("Pull %d", n))
		if n > 10 {
			p.State = "open"
		}
		if n == 12 {
			p.State = "closed"
		}
		if n == 13 {
			p.State = "unknown"
		}
		if n == 11 {
			p.Runs = []RunInput{{SourceRunID: "private-run", Channel: "manual", Scope: "private-scope", Outcome: "unknown", Found: 1, Findings: []Finding{{SourceFindingID: "private-finding", Title: "Private title", Detail: "PRIVATE_FINDING_DETAIL", Severity: "unknown", Disposition: "unadjudicated"}}}}
		}
		pulls = append(pulls, p)
	}
	f.observe(t, reviewRequest(0, pulls), "active-initial")
	if r := queueEditHTTP(f, queueEditRequest(1, nil, []RetiredPull{{Number: 15, Reason: "defunct"}}), "active-retire"); r.Code != 201 {
		t.Fatal(r.Code, r.Body.String())
	}
	// Native retention may leave an open parent record beside its explicit
	// retirement. That record must remain invisible in both queue views.
	scope := transferTestScope(t, f)
	native := NativePublication{Pull: PullInput{Number: 15, Title: "Retired open pull", State: "open", CIState: "unknown", Mergeability: "unknown"}, Attempt: &Attempt{SourceAttemptID: "private-retired-attempt", Channel: "cli", State: "unknown"}}
	if _, err := f.store.Mutate(t.Context(), scope, core.Mutation{Operation: "test.active.retained", Target: "workspace", Key: "active-retained", Request: native}, func(ctx context.Context, tx *sql.Tx) (any, error) { return PublishNative(ctx, tx, scope, native) }); err != nil {
		t.Fatal(err)
	}
	read := func(path string) ActiveQueueResponse {
		t.Helper()
		r := f.call("GET", path, f.readToken, "", nil)
		var out ActiveQueueResponse
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &out) != nil {
			t.Fatal(r.Code, r.Body.String())
		}
		for _, hidden := range []string{"PRIVATE_FINDING_DETAIL", "private-scope", `"recent_runs"`, `"observed_at"`, `"state"`, `"source"`, `"complete"`, `"observer"`} {
			if strings.Contains(r.Body.String(), hidden) {
				t.Fatal("unselected data in active queue", hidden)
			}
		}
		return out
	}
	before := importDatabaseState(t, f)
	first := read(base + "/queue/active")
	if !first.Configured || len(first.Items) != 5 || !first.HasMore || first.Cursor == "" || first.Items[0].Number != 11 || first.Items[0].Position != 10 || first.Items[0].RunCount != 1 {
		t.Fatal("merged prefix consumed active page", first)
	}
	if r := f.call("GET", otherProject+"?cursor="+url.QueryEscape(first.Cursor), f.readToken, "", nil); r.Code != 400 {
		t.Fatal("signed cursor crossed project scope", r.Code)
	}
	if !reflect.DeepEqual(before, importDatabaseState(t, f)) {
		t.Fatal("active read wrote state")
	}
	var fullBeforeAdvance QueueResponse
	w := f.call("GET", base+"/queue?limit=100", f.readToken, "", nil)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &fullBeforeAdvance) != nil ||
		fullBeforeAdvance.SnapshotID != first.SnapshotID || fullBeforeAdvance.HasMore || len(fullBeforeAdvance.Items) != len(pulls)-1 {
		t.Fatalf("full queue did not cover the same retained snapshot: %d %s", w.Code, w.Body.String())
	}
	for _, item := range fullBeforeAdvance.Items {
		if item.Number == 15 {
			t.Fatal("full queue exposed retained retired pull")
		}
	}
	// Publish new current display facts; the old continuation must retain its
	// snapshot and every original open entry exactly once.
	change := queueEditRequest(first.Revision, []QueuePullInput{{Number: 20, Title: "Now merged", State: "merged", CIState: "unknown", Mergeability: "unknown"}, {Number: 21, Title: "New current open", State: "open", CIState: "unknown", Mergeability: "unknown"}}, nil)
	if r := queueEditHTTP(f, change, "active-new-current"); r.Code != 201 {
		t.Fatal(r.Code, r.Body.String())
	}
	before = importDatabaseState(t, f)
	seen := []int64{}
	for _, p := range first.Items {
		seen = append(seen, p.Number)
	}
	tail := read(base + "/queue/active?limit=100&cursor=" + url.QueryEscape(first.Cursor))
	if tail.SnapshotID != first.SnapshotID || tail.Revision != first.Revision || tail.HasMore || tail.Cursor != "" {
		t.Fatal("continuation escaped pinned snapshot", tail)
	}
	for _, p := range tail.Items {
		seen = append(seen, p.Number)
	}
	if !reflect.DeepEqual(seen, []int64{11, 14, 16, 17, 18, 19, 20}) {
		t.Fatal("missing/duplicate/inactive entries", seen)
	}
	current := read(base + "/queue/active?limit=100")
	if current.SnapshotID == first.SnapshotID || len(current.Items) == 0 || current.Items[len(current.Items)-1].Number != 21 {
		t.Fatal("current view failed to advance", current)
	}
	full := f.call("GET", base+"/queue?limit=1", f.readToken, "", nil)
	var legacy QueueResponse
	if full.Code != 200 || json.Unmarshal(full.Body.Bytes(), &legacy) != nil || len(legacy.Items) != 1 || legacy.Items[0].State != "merged" || !legacy.HasMore || legacy.Cursor == "" {
		t.Fatalf("full queue changed: %d %s", full.Code, full.Body.String())
	}
	for _, path := range []string{base + "/queue/active?cursor=" + url.QueryEscape(legacy.Cursor), base + "/queue?cursor=" + url.QueryEscape(first.Cursor), base + "/queue/active?cursor=forged", base + "/queue/active?limit=0", base + "/queue/active?limit=101", base + "/queue/active?limit=1&limit=2", base + "/queue/active?cursor=x&cursor=y", base + "/queue/active?view=recent"} {
		if r := f.call("GET", path, f.readToken, "", nil); r.Code != 400 {
			t.Fatal("accepted wrong/malformed selection", path, r.Code)
		}
	}
	if !reflect.DeepEqual(before, importDatabaseState(t, f)) {
		t.Fatal("queue reads changed retained state")
	}
}

func TestActiveQueueScopeAndConfiguredEmpty(t *testing.T) {
	f := newAPIFixture(t)
	base := importBase(f)
	if r := f.call("GET", base+"/queue/active", "", "", nil); r.Code != 401 {
		t.Fatal(r.Code)
	}
	// One byte beyond the existing input cap must fail before field parsing,
	// even though the unknown field itself would otherwise fail validation.
	query := "unknown=" + strings.Repeat("a", 4097-len("unknown="))
	if r := f.call("GET", base+"/queue/active?"+query, f.readToken, "", nil); r.Code != 400 || !strings.Contains(r.Body.String(), "The query exceeds its bounded size.") {
		t.Fatalf("bounded query did not reject before parsing fields: %d %s", r.Code, r.Body.String())
	}
	if _, err := f.store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('active-other','Other',702,'owner/other')`); err != nil {
		t.Fatal(err)
	}
	f.observe(t, reviewRequest(0, []PullInput{samplePull(1, "Merged history")}), "active-no-open")
	if r := f.call("GET", "/api/v1/projects/active-other/reviews/queue/active", f.readToken, "", nil); r.Code != 403 {
		t.Fatal("cross-project read", r.Code)
	}
	r := f.call("GET", base+"/queue/active", f.readToken, "", nil)
	var out ActiveQueueResponse
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &out) != nil || !out.Configured || out.Revision != 1 || out.SnapshotID == "" || out.Items == nil || len(out.Items) != 0 || out.HasMore {
		t.Fatal("configured empty active queue", r.Code, r.Body.String())
	}
}

func TestActiveQueueReviewSizeProjectsLimitsAndPullFacts(t *testing.T) {
	f := newAPIFixture(t)
	one, two := samplePull(1, "small"), samplePull(2, "large")
	one.State, two.State = "open", "open"
	one.Diff, two.Diff = &PullDiff{Files: 4}, &PullDiff{Files: 18}
	f.observe(t, reviewRequest(0, []PullInput{one, two}), "active-sizes")
	if _, err := f.store.DB().Exec(`CREATE TABLE project_presentations(project_id TEXT PRIMARY KEY,state_json TEXT NOT NULL);
		INSERT INTO project_presentations VALUES(?, '{"suggested_max_pr_files":10}')`, f.project); err != nil {
		t.Fatal(err)
	}
	read := func() []ActiveQueueItem {
		t.Helper()
		w := f.call("GET", importBase(f)+"/queue/active", f.readToken, "", nil)
		var out ActiveQueueResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Items) != 2 {
			t.Fatal(w.Code, w.Body.String())
		}
		return out.Items
	}
	for i, item := range read() {
		wantFiles := []int64{4, 18}[i]
		a := item.ReviewSize
		if a == nil || a.Unavailable || a.PullNumber != item.Number || a.SuggestedMaxPRFiles != 10 || a.Files == nil || *a.Files != wantFiles || a.AboveSuggested != (wantFiles > 10) {
			t.Fatalf("wrong assessment for pull %d: %+v", item.Number, a)
		}
	}
	for _, raw := range []string{`{"suggested_max_pr_files":null}`, `null`, `{}`} {
		if _, err := f.store.DB().Exec(`UPDATE project_presentations SET state_json=? WHERE project_id=?`, raw, f.project); err != nil {
			t.Fatal(err)
		}
		for _, item := range read() {
			if raw == `{}` {
				if item.ReviewSize != nil {
					t.Fatalf("an empty object should omit review size for pull %d: %+v", item.Number, item.ReviewSize)
				}
				continue
			}
			if item.ReviewSize == nil || !item.ReviewSize.Unavailable || item.ReviewSize.PullNumber != item.Number {
				t.Fatalf("invalid stored size %s did not preserve the page for pull %d: %+v", raw, item.Number, item.ReviewSize)
			}
		}
	}
	if _, err := f.store.DB().Exec(`DELETE FROM project_presentations WHERE project_id=?`, f.project); err != nil {
		t.Fatal(err)
	}
	for _, item := range read() {
		if item.ReviewSize != nil {
			t.Fatalf("a missing row should omit review size for pull %d: %+v", item.Number, item.ReviewSize)
		}
	}
}

func TestActiveQueueReviewSizesReservePageBudget(t *testing.T) {
	parent, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	sizeCtx, cancelSize := optionalReviewSizeContext(parent)
	if sizeCtx == nil {
		t.Fatal("sizing skipped with ample page budget")
	}
	defer cancelSize()
	deadline, ok := sizeCtx.Deadline()
	if !ok || time.Until(deadline) > 100*time.Millisecond {
		t.Fatal("optional read is not independently bounded")
	}
	cancelSize()
	if parent.Err() != nil || sizeCtx.Err() != context.Canceled {
		t.Fatal("cancelling optional work cancelled the page")
	}

	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	items := []ActiveQueueItem{{Number: 3, Position: 2}}
	// A nil transaction must not be touched after the page budget is spent.
	attachActiveQueueReviewSizes(expired, nil, "project", "snapshot", items)
	if items[0].Number != 3 || items[0].Position != 2 || items[0].ReviewSize != nil {
		t.Fatal("optional sizing changed the selected page")
	}
}

func TestFallbackQueueRefusesDamagedLookahead(t *testing.T) {
	f := newAPIFixture(t)
	a, b := samplePull(1, "first"), samplePull(2, "second")
	a.State, b.State = "open", "open"
	f.observe(t, reviewRequest(0, []PullInput{a, b}), "fallback-lookahead")
	if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET title='' WHERE project_id=? AND number=2`, f.project); err != nil {
		t.Fatal(err)
	}
	w := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/queue/active?limit=1", f.readToken, "", nil)
	if w.Code < 500 || strings.Contains(w.Body.String(), `"cursor":`) {
		t.Fatalf("a damaged lookahead earned a cursor: %d %s", w.Code, w.Body.String())
	}
}

// Use the production handlers, including the explicit browser display opt-in.
func currentFindingsDisplayRead(t *testing.T, f *apiFixture, route string, dst any) []byte {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews"+route, nil)
	r.Header.Set("Authorization", "Bearer "+f.readToken)
	r.Header.Set(displayStartHeader, "v1")
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), dst) != nil {
		t.Fatalf("display read %s: %d %s", route, w.Code, w.Body.String())
	}
	return append([]byte(nil), w.Body.Bytes()...)
}

func assertCurrentFindingCounts(t *testing.T, run RunSummary, accepted, pending int64) {
	t.Helper()
	if run.CurrentAccepted == nil || *run.CurrentAccepted != accepted || run.CurrentPendingFixes == nil || *run.CurrentPendingFixes != pending {
		t.Fatalf("wrong current obligations: %+v; want accepted=%d pending=%d", run, accepted, pending)
	}
}

func TestCurrentFindingsDisplayPostFinalizationCorrectionAndSnapshotScope(t *testing.T) {
	f := newAPIFixture(t)
	otherPullRun := nativeRun("other-pull")
	mustNativePublish(t, f, NativePublication{Pull: nativePull(2), Run: &otherPullRun})
	run := nativeUndecidedRun("frozen-three", 3)
	mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &run})
	input := nativeAdjudicationInput(run)
	for i := range input.Findings {
		decideNativeFinding(&input.Findings[i], "accepted")
	}
	input.Finalized, input.FrozenCounts = true, &NativeCounts{Found: 3, Accepted: 3}
	frozen, changed, err := applyNativeAdjudication(f, input)
	if err != nil || !changed {
		t.Fatal("finalization failed", changed, err)
	}
	id := runOpaqueID(f.project, nativeSource, run.SourceRunID)
	routes := []string{"/queue", "/queue?view=recent", "/pulls/1", "/pulls/1/runs", "/pulls/1/runs?view=timeline", "/runs/" + id}
	assertPinnedCounts := func(body []byte) {
		t.Helper()
		var value any
		if err := json.Unmarshal(body, &value); err != nil {
			t.Fatal(err)
		}
		var verify func(any) bool
		verify = func(node any) bool {
			switch node := node.(type) {
			case map[string]any:
				if node["id"] == id && node["source_run_id"] == run.SourceRunID {
					if node["current_accepted"] != float64(3) || node["current_pending_fixes"] != float64(3) {
						t.Fatalf("original pinned run lacks its finding counts: %+v", node)
					}
					return true
				}
				for _, child := range node {
					if verify(child) {
						return true
					}
				}
			case []any:
				for _, child := range node {
					if verify(child) {
						return true
					}
				}
			}
			return false
		}
		if !verify(value) {
			t.Fatalf("original pinned response lacks the selected run: %s", body)
		}
	}
	pinned := make(map[string][]byte)
	for _, route := range routes {
		if strings.HasPrefix(route, "/queue") {
			separator := "?"
			if strings.Contains(route, "?") {
				separator = "&"
			}
			var first QueueResponse
			currentFindingsDisplayRead(t, f, route+separator+"limit=1", &first)
			if !first.HasMore || first.Cursor == "" {
				t.Fatal("missing pinned queue continuation", first)
			}
			selected := route + separator + "limit=1&cursor=" + url.QueryEscape(first.Cursor)
			var value any
			pinned[selected] = currentFindingsDisplayRead(t, f, selected, &value)
			assertPinnedCounts(pinned[selected])
			continue
		}
		separator := "?"
		if strings.Contains(route, "?") {
			separator = "&"
		}
		selected := route + separator + "snapshot=" + frozen.ID
		var value any
		pinned[selected] = currentFindingsDisplayRead(t, f, selected, &value)
		assertPinnedCounts(pinned[selected])
	}
	// An identical source identity in another project must not affect this one.
	if _, err := f.store.DB().Exec(`INSERT INTO projects VALUES('current-findings-other','Other',702,'owner/other')`); err != nil {
		t.Fatal(err)
	}
	other := *f
	other.project = "current-findings-other"
	otherRun := nativeRun(run.SourceRunID)
	otherReceipt := mustNativePublish(t, &other, NativePublication{Pull: nativePull(1), Run: &otherRun})
	otherDigest := nativeSnapshotBytes(t, &other, otherReceipt.ID)
	for i := 0; i < 2; i++ {
		input.Findings[i].FixSHA = strings.Repeat("c", 40)
		input.Findings[i].ProofNote = "Current retained fix"
		input.Findings[i].ResolvedAt = "2026-01-01T00:05:00Z"
	}
	decideNativeFinding(&input.Findings[2], "rejected")
	if _, changed, err := applyNativeAdjudication(f, input); err != nil || !changed {
		t.Fatal("correction failed", changed, err)
	}
	for _, route := range routes {
		var got RunSummary
		switch {
		case strings.HasPrefix(route, "/queue"):
			var value QueueResponse
			currentFindingsDisplayRead(t, f, route, &value)
			if len(value.Items) != 2 {
				t.Fatalf("unexpected queue: %+v", value)
			}
			for _, pull := range value.Items {
				if pull.Number == 1 {
					got = pull.RecentRuns[0]
				}
			}
		case route == "/pulls/1":
			var value PullResponse
			currentFindingsDisplayRead(t, f, route, &value)
			got = value.Pull.RecentRuns[0]
		case strings.HasPrefix(route, "/pulls/1/runs"):
			var value RunsResponse
			currentFindingsDisplayRead(t, f, route, &value)
			got = value.Items[0]
		default:
			var value RunDetailResponse
			currentFindingsDisplayRead(t, f, route, &value)
			got = value.Run
		}
		assertCurrentFindingCounts(t, got, 2, 0)
		if got.Found != 3 || got.Accepted != 3 || got.Routed != 0 || got.Fixed != 2 || got.StartedAt != run.StartedAt || got.FinishedAt != run.FinishedAt {
			t.Fatalf("%s changed historical counts/time or current proof: %+v", route, got)
		}
	}
	// A new current acceptance is a real pending obligation despite finalization.
	decideNativeFinding(&input.Findings[2], "accepted")
	if _, changed, err := applyNativeAdjudication(f, input); err != nil || !changed {
		t.Fatal("acceptance failed", changed, err)
	}
	var current RunDetailResponse
	currentFindingsDisplayRead(t, f, "/runs/"+id, &current)
	assertCurrentFindingCounts(t, current.Run, 3, 1)
	for route, before := range pinned {
		var value any
		if after := currentFindingsDisplayRead(t, f, route, &value); !bytes.Equal(before, after) {
			t.Fatalf("pinned response changed: %s", route)
		}
	}
	if nativeSnapshotBytes(t, &other, otherReceipt.ID) != otherDigest {
		t.Fatal("other project's retained source changed")
	}
	var ordinary RunDetailResponse
	body := nativeRead(t, f, "/runs/"+id, &ordinary)
	if bytes.Contains(body, []byte("current_accepted")) || bytes.Contains(body, []byte("current_pending_fixes")) {
		t.Fatal("display projection leaked into ordinary read", string(body))
	}
}

func TestCurrentFindingsDisplayExternalAndUnknownInventory(t *testing.T) {
	f := newAPIFixture(t)
	complete := nativeRun("external-complete")
	complete.Findings[0].FixSHA, complete.Findings[0].ProofNote, complete.Findings[0].ResolvedAt = "", "", ""
	incomplete := nativeRun("external-missing")
	incomplete.Complete = false
	incomplete.Findings = nil
	zero := nativeUndecidedRun("external-zero", 0)
	zero.Finalized = true
	p := nativePull(1)
	p.Runs = []RunInput{complete, incomplete, zero}
	f.observe(t, reviewRequest(0, []PullInput{p}), "external-inventory")
	for _, route := range []string{"/pulls/1/runs", "/pulls/1/runs?view=timeline"} {
		var value RunsResponse
		currentFindingsDisplayRead(t, f, route, &value)
		seen := map[string]bool{}
		for _, run := range value.Items {
			if seen[run.SourceRunID] {
				t.Fatal("duplicate fixture run", route, run.SourceRunID)
			}
			seen[run.SourceRunID] = true
			switch run.SourceRunID {
			case complete.SourceRunID:
				assertCurrentFindingCounts(t, run, 1, 1)
			case zero.SourceRunID:
				assertCurrentFindingCounts(t, run, 0, 0)
			case incomplete.SourceRunID:
				if run.CurrentAccepted != nil || run.CurrentPendingFixes != nil {
					t.Fatal("missing external inventory invented obligations", run)
				}
			default:
				t.Fatal("unexpected run", run)
			}
		}
		for _, id := range []string{complete.SourceRunID, incomplete.SourceRunID, zero.SourceRunID} {
			if !seen[id] {
				t.Fatal("missing fixture run", route, id)
			}
		}
	}
}

func TestCurrentFindingsDisplayPartialRetainedInventory(t *testing.T) {
	f := newAPIFixture(t)
	run := nativeUndecidedRun("partial-retained", 1)
	run.Outcome, run.Complete, run.Attributable = "failed", false, false
	run.Found = 2 // Provider total exceeds the one retained finding.
	run.Findings[0].Disposition = "accepted"
	run.Findings[0].DecisionReason = "Retained decision"
	run.Findings[0].Actor = "adjudicator"
	run.Findings[0].DecidedAt = "2026-01-01T00:04:00Z"
	run.Accepted = 1
	mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &run})
	var pull PullResponse
	currentFindingsDisplayRead(t, f, "/pulls/1", &pull)
	compact := pull.Pull.RecentRuns[0]
	assertCurrentFindingCounts(t, compact, 1, 1)
	if compact.RetainedUndecided == nil || *compact.RetainedUndecided != 0 {
		t.Fatal("opted-in compact display must expose the retained undecided count")
	}
	var timeline RunsResponse
	currentFindingsDisplayRead(t, f, "/pulls/1/runs?view=timeline", &timeline)
	assertCurrentFindingCounts(t, timeline.Items[0], 1, 1)
	if timeline.Items[0].RetainedUndecided == nil || *timeline.Items[0].RetainedUndecided != 0 || timeline.Items[0].Complete {
		t.Fatal("partial evidence acquired complete credit", timeline.Items[0])
	}
}

func TestCurrentFindingsDisplayPartialFinalizedTimelineUsesSelectedInventory(t *testing.T) {
	f := newAPIFixture(t)
	run := nativeUndecidedRun("partial-finalized-retained", 1)
	run.Outcome, run.Complete, run.Attributable, run.Finalized = "failed", false, false, true
	pinned := mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &run})

	input := nativeAdjudicationInput(run)
	decideNativeFinding(&input.Findings[0], "rejected")
	if _, changed, err := applyNativeAdjudication(f, input); err != nil || !changed {
		t.Fatal("retained adjudication correction failed", changed, err)
	}
	for _, tc := range []struct {
		query string
		want  int64
	}{
		{"", 0},
		{"&snapshot=" + pinned.ID, 1},
	} {
		var ordinary, optedIn RunsResponse
		var detail RunDetailResponse
		timeline := "/pulls/1/runs?view=timeline" + tc.query
		nativeRead(t, f, timeline, &ordinary)
		currentFindingsDisplayRead(t, f, timeline, &optedIn)
		currentFindingsDisplayRead(t, f, "/runs/"+ordinary.Items[0].ID+"?view=display"+tc.query, &detail)
		for _, got := range []RunSummary{ordinary.Items[0], optedIn.Items[0], detail.Run} {
			if got.RetainedUndecided == nil || *got.RetainedUndecided != tc.want || got.Accepted != 0 || got.Complete || !got.Finalized {
				t.Fatalf("selected inventory %q = %+v, want undecided=%d and unchanged frozen outcome", tc.query, got, tc.want)
			}
		}
	}
}

func TestCurrentFindingsDisplayOperationalReceiptNotPending(t *testing.T) {
	f := newAPIFixture(t)
	run := nativeUndecidedRun("operational-proof-and-real-pending", 2)
	mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &run})
	input := nativeAdjudicationInput(run)
	for i := range input.Findings {
		decideNativeFinding(&input.Findings[i], "accepted")
	}
	note := "Verified non-code remediation."
	digest := sha256.Sum256([]byte(note))
	input.Findings[0].OperationalProof = &OperationalProof{Digest: hex.EncodeToString(digest[:]), Note: note, ActorID: "operator-one", RecordedAt: "2026-01-01T00:05:00Z"}
	input.Finalized, input.FrozenCounts = true, &NativeCounts{Found: 2, Accepted: 2}
	if _, changed, err := applyNativeAdjudication(f, input); err != nil || !changed {
		t.Fatal(changed, err)
	}
	id := runOpaqueID(f.project, nativeSource, run.SourceRunID)
	var detail RunDetailResponse
	currentFindingsDisplayRead(t, f, "/runs/"+id, &detail)
	assertCurrentFindingCounts(t, detail.Run, 2, 1)
	if !detail.Run.Finalized || detail.Run.Fixed != 1 || len(detail.Findings) != 2 || detail.Findings[0].OperationalProof == nil || detail.Findings[1].OperationalProof != nil {
		t.Fatalf("incorrect detailed receipt projection: %+v", detail)
	}
	var timeline RunsResponse
	currentFindingsDisplayRead(t, f, "/pulls/1/runs?view=timeline", &timeline)
	if len(timeline.Items) != 1 {
		t.Fatal(timeline)
	}
	assertCurrentFindingCounts(t, timeline.Items[0], 2, 1)
}
