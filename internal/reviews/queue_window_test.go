package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

func windowRead(t *testing.T, f *apiFixture, query string) QueueResponse {
	t.Helper()
	w := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/queue"+query, f.readToken, "", nil)
	var page QueueResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
		t.Fatalf("queue window: %d %s", w.Code, w.Body.String())
	}
	return page
}

func windowNumbers(page QueueResponse) []int64 {
	result := make([]int64, len(page.Items))
	for i, item := range page.Items {
		result[i] = item.Number
	}
	return result
}

func windowToken(t *testing.T, f *apiFixture, cursor queueWindowCursor) string {
	t.Helper()
	r := httptest.NewRequest("GET", "/", nil)
	r.SetPathValue("project_id", f.project)
	r.Header.Set("Authorization", "Bearer "+f.readToken)
	scope, err := f.store.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cursor)
	if err != nil {
		t.Fatal(err)
	}
	return f.store.Cursor(scope, "reviews.queue:"+cursor.View+":v1", string(raw))
}

func TestQueueWindowExactInstantsOrderingPositionsAndConservation(t *testing.T) {
	f := newAPIFixture(t)
	cutoff := time.Date(2026, 10, 18, 3, 0, 0, 123456789, time.UTC)
	merge := func(n int64, at time.Time) PullInput {
		p := samplePull(n, "window")
		p.MergedAt = at.Format(time.RFC3339Nano)
		return p
	}
	queue := []PullInput{
		merge(1, cutoff.Add(-10*24*time.Hour)),
		merge(2, cutoff.Add(-time.Nanosecond)),
		merge(3, cutoff.In(time.FixedZone("offset", 13*3600))),
		merge(4, cutoff.Add(24*time.Hour)),
		merge(5, cutoff.Add(-3*24*time.Hour)),
		samplePull(6, "unknown merge time"),
		merge(7, cutoff.Add(72*time.Hour)),
		samplePull(8, "closed"), samplePull(9, "open"), samplePull(10, "unknown"),
	}
	queue[7].State, queue[8].State, queue[9].State = "closed", "open", "unknown"
	f.observe(t, reviewRequest(0, queue), "window-fixture")
	all := windowRead(t, f, "")
	before := importDatabaseState(t, f)
	// A signed fixture cursor pins an exact nanosecond cutoff. Position zero
	// is an excluded old merge, so this observes the complete eligible slice.
	cursor := windowToken(t, f, queueWindowCursor{View: "recent", Snapshot: all.SnapshotID, Position: 0, Cutoff: cutoff.Format(time.RFC3339Nano)})
	page := windowRead(t, f, "?view=recent&limit=100&cursor="+url.QueryEscape(cursor))
	if got, want := windowNumbers(page), []int64{3, 4, 6, 7, 8, 9, 10}; !reflect.DeepEqual(got, want) {
		t.Fatalf("exact cutoff/offset/unknown/future filter: got%v want%v", got, want)
	}
	if page.HeadPosition == nil || *page.HeadPosition != 8 {
		t.Fatal("closed predecessors must not move conservative open head", page.HeadPosition)
	}
	for _, item := range page.Items {
		if item.QueuePosition == nil || *item.QueuePosition != int(item.Number)-1 {
			t.Fatal("filtered row lost original position", item.Number, item.QueuePosition)
		}
	}
	merged := windowRead(t, f, "?view=merged&limit=100")
	if got, want := windowNumbers(merged), []int64{7, 4, 3, 2, 5, 1, 6}; !reflect.DeepEqual(got, want) {
		t.Fatalf("merged history must follow exact merge times: %v", got)
	}
	if merged.HeadPosition != nil {
		t.Fatal("chronological history must not claim queue head distances")
	}
	for index, item := range merged.Items {
		if item.QueuePosition == nil || *item.QueuePosition != len(merged.Items)-1-index {
			t.Fatal("history position does not match chronological display", item)
		}
	}
	ordinary := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/queue?limit=100", f.readToken, "", nil)
	if strings.Contains(ordinary.Body.String(), "queue_position") || strings.Contains(ordinary.Body.String(), "head_position") || len(windowRead(t, f, "?limit=100").Items) != len(queue) {
		t.Fatal("ordinary all-queue shape or membership changed")
	}
	if !reflect.DeepEqual(before, importDatabaseState(t, f)) {
		t.Fatal("queue reads wrote retained rows, receipts or events")
	}
}

func requireQueueContinuation(t *testing.T, seen map[string]bool, cursor string) string {
	t.Helper()
	if cursor == "" || seen[cursor] {
		t.Fatalf("queue pagination did not advance: %q", cursor)
	}
	seen[cursor] = true
	return url.QueryEscape(cursor)
}

func TestQueueWindowNewestTwoStableTiesAndNoStarvation(t *testing.T) {
	f := newAPIFixture(t)
	old := time.Now().UTC().Add(-10 * 24 * time.Hour)
	queue := make([]PullInput, 30)
	for i := range queue {
		queue[i] = samplePull(int64(i+1), "old merge")
		queue[i].MergedAt = old.Format(time.RFC3339Nano)
	}
	queue[29].State, queue[29].MergedAt = "open", ""
	f.observe(t, reviewRequest(0, queue), "old-merged-prefix")
	page := windowRead(t, f, "?view=recent&limit=1")
	var got []int64
	seen := make(map[string]bool)
	for {
		got = append(got, windowNumbers(page)...)
		if !page.HasMore {
			break
		}
		page = windowRead(t, f, "?view=recent&limit=1&cursor="+requireQueueContinuation(t, seen, page.Cursor))
	}
	if !reflect.DeepEqual(got, []int64{1, 2, 30}) {
		t.Fatal("stable top-two known ties / hidden prefix starved open work", got)
	}
	page = windowRead(t, f, "?view=merged&limit=1")
	if !reflect.DeepEqual(windowNumbers(page), []int64{1}) || !page.HasMore {
		t.Fatal("merged descending first page", page)
	}
	page = windowRead(t, f, "?view=merged&limit=1&cursor="+url.QueryEscape(page.Cursor))
	if !reflect.DeepEqual(windowNumbers(page), []int64{2}) {
		t.Fatal("merged descending continuation", page)
	}
}

func TestQueueWindowMergedChronologyAcrossPinnedPages(t *testing.T) {
	f := newAPIFixture(t)
	now := time.Now().UTC()
	merge := func(number int64, at time.Time) PullInput {
		p := samplePull(number, "out-of-order merge")
		p.MergedAt = at.Format(time.RFC3339Nano)
		return p
	}
	queue := []PullInput{
		merge(90, now), merge(99, now.Add(-2*time.Hour)),
		merge(10, now.Add(-time.Hour)), merge(15, now.Add(-3*time.Hour)),
	}
	f.observe(t, reviewRequest(0, queue), "interleaved-merges")
	first := windowRead(t, f, "?view=merged&limit=2")
	queue = append(queue, merge(77, now.Add(time.Minute)))
	f.observe(t, reviewRequest(1, queue), "new-merge")
	next := windowRead(t, f, "?view=merged&limit=2&cursor="+url.QueryEscape(first.Cursor))
	current := windowRead(t, f, "?view=merged&limit=2")
	if !reflect.DeepEqual(windowNumbers(first), []int64{90, 10}) || !first.HasMore ||
		!reflect.DeepEqual(windowNumbers(next), []int64{99, 15}) || next.HasMore || next.SnapshotID != first.SnapshotID ||
		!reflect.DeepEqual(windowNumbers(current), []int64{77, 90}) {
		t.Fatal("chronology or pinned pagination changed", first, next, current)
	}
}

func TestQueueWindowCursorBindingCutoffAndRestart(t *testing.T) {
	f := newAPIFixture(t)
	first := samplePull(1, "old first")
	first.MergedAt = time.Now().UTC().Add(-72 * time.Hour).Format(time.RFC3339Nano)
	second := first
	second.Number = 2
	open := samplePull(3, "original open")
	open.State = "open"
	f.observe(t, reviewRequest(0, []PullInput{first, second, open}), "pinned-window")
	page := windowRead(t, f, "?view=recent&limit=1")
	if page.Cursor == "" {
		t.Fatal("fixture requires continuation")
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.SetPathValue("project_id", f.project)
	r.Header.Set("Authorization", "Bearer "+f.readToken)
	scope, err := f.store.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	after, err := f.store.ParseCursor(scope, "reviews.queue:recent:v1", page.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := queueWindowAfter("recent", after, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	later, err := queueWindowAfter("recent", after, time.Now().Add(20*24*time.Hour))
	if err != nil || later != initial {
		t.Fatal("cursor cutoff moved with wall clock", later, err)
	}
	base := "/api/v1/projects/" + f.project + "/reviews/queue"
	all := windowRead(t, f, "?limit=1")
	for _, query := range []string{
		"?view=all", "?view=", "?view=unknown", "?view=recent&view=recent",
		"?view=merged&cursor=" + url.QueryEscape(page.Cursor),
		"?cursor=" + url.QueryEscape(page.Cursor),
		"?view=recent&cursor=" + url.QueryEscape(all.Cursor),
		"?view=recent&cursor=x" + url.QueryEscape(page.Cursor),
	} {
		if w := f.call("GET", base+query, f.readToken, "", nil); w.Code != 400 {
			t.Errorf("invalid view/cursor accepted: %s status%d", query, w.Code)
		}
	}
	merged := windowRead(t, f, "?view=merged&limit=1")
	if w := f.call("GET", base+"?view=recent&cursor="+url.QueryEscape(merged.Cursor), f.readToken, "", nil); w.Code != 400 {
		t.Fatal("merged cursor accepted by recent view", w.Code)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('window-foreign','Foreign',702,'owner/foreign');
	 INSERT INTO project_handles VALUES('window-foreign','window-foreign')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('review-read-credential','window-foreign',1,0)`); err != nil {
		t.Fatal(err)
	}
	if w := f.call("GET", "/api/v1/projects/window-foreign/reviews/queue?view=recent&cursor="+url.QueryEscape(page.Cursor), f.readToken, "", nil); w.Code != 400 {
		t.Fatal("foreign project cursor accepted", w.Code)
	}
	if w := f.call("GET", base+"?view=recent&cursor="+url.QueryEscape(page.Cursor), f.admin, "", nil); w.Code != 400 {
		t.Fatal("another principal's cursor accepted", w.Code)
	}
	open.Title = "new workspace"
	f.observe(t, reviewRequest(1, []PullInput{first, second, open}), "advanced-workspace")
	var seq int
	var name, dbPath string
	if err := f.store.DB().QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &dbPath); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), filepath.Dir(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f.store = store
	mux := http.NewServeMux()
	Register(mux, store)
	f.mux = mux
	continued := windowRead(t, f, "?view=recent&limit=100&cursor="+url.QueryEscape(page.Cursor))
	if continued.SnapshotID != page.SnapshotID || !reflect.DeepEqual(windowNumbers(continued), []int64{2, 3}) || continued.Items[1].Title != "original open" {
		t.Fatal("restart/new observation changed pinned selection", continued)
	}
}

func TestQueueWindowUnknownHeadAndHiddenCorruption(t *testing.T) {
	f := newAPIFixture(t)
	unknown, open := samplePull(1, "unknown"), samplePull(2, "open")
	unknown.State, open.State = "unknown", "open"
	merged := samplePull(3, "hidden malformed old history")
	merged.MergedAt = time.Now().UTC().Add(-100 * 24 * time.Hour).Format(time.RFC3339Nano)
	newer := samplePull(4, "valid newer merge")
	newer.MergedAt = time.Now().UTC().Add(-90 * 24 * time.Hour).Format(time.RFC3339Nano)
	newest := samplePull(5, "valid newest merge")
	newest.MergedAt = time.Now().UTC().Add(-80 * 24 * time.Hour).Format(time.RFC3339Nano)
	f.observe(t, reviewRequest(0, []PullInput{unknown, open, merged, newer, newest}), "unknown-head")
	t.Run("ordinary placement", func(t *testing.T) {
		// The separate refusal check uses limit=1, so only the first two
		// ordinary rows could be the page and its lookahead in either view.
		for _, tc := range []struct {
			view   string
			prefix []int64
		}{
			{"recent", []int64{1, 2}},
			{"merged", []int64{5, 4}},
		} {
			page := windowRead(t, f, "?view="+tc.view+"&limit=2")
			if !reflect.DeepEqual(windowNumbers(page), tc.prefix) || (tc.view == "merged" && !page.HasMore) {
				t.Fatalf("%s: PR 3 must be beyond the first row and lookahead: %+v", tc.view, page)
			}
		}
		if page := windowRead(t, f, "?view=recent"); page.HeadPosition != nil {
			t.Fatal("unknown predecessor invented open head")
		}
	})
	t.Run("refuses hidden metadata beyond lookahead", func(t *testing.T) {
		if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET metadata_json='{"merged_at":false}' WHERE project_id=? AND number=3`, f.project); err != nil {
			t.Fatal(err)
		}
		before := importDatabaseState(t, f)
		for _, view := range []string{"recent", "merged"} {
			w := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/queue?view="+view+"&limit=1", f.readToken, "", nil)
			if w.Code != 500 || !strings.Contains(w.Body.String(), `"code":"storage_unavailable"`) || strings.Contains(w.Body.String(), "merged_at") {
				t.Fatal("filtered hidden corruption failed open or leaked storage", w.Code, w.Body.String())
			}
		}
		req := httptest.NewRequest(http.MethodGet, importBase(f)+"/queue?view=merged&limit=1", nil)
		req.SetPathValue("project_id", f.project)
		req.Header.Set("Authorization", "Bearer "+f.readToken)
		scope, err := f.store.Scope(req, "read")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := readQueueWindow(t.Context(), f.store, newQueueWindowCache(), scope, "merged", "", 1, false, false, false); err == nil {
			t.Fatal("cold merged read accepted invalid stored merge metadata")
		}
		if !reflect.DeepEqual(before, importDatabaseState(t, f)) {
			t.Fatal("failed queue filtering mutated storage")
		}
	})
}

func TestQueueWindowNewestKnownUsesExactTimeRatherThanTimestampText(t *testing.T) {
	f := newAPIFixture(t)
	old := time.Now().UTC().Add(-10 * 24 * time.Hour)
	queue := make([]PullInput, 5)
	for index := range queue {
		queue[index] = samplePull(int64(index+1), "exact newest known")
	}
	queue[0].MergedAt = old.Format(time.RFC3339Nano)
	queue[1].MergedAt = old.Add(time.Nanosecond).In(time.FixedZone("positive", 13*3600)).Format(time.RFC3339Nano)
	queue[2].MergedAt = old.In(time.FixedZone("negative", -8*3600)).Format(time.RFC3339Nano)
	queue[3].MergedAt = old.Add(2 * time.Nanosecond).In(time.FixedZone("other", -3*3600)).Format(time.RFC3339Nano)
	f.observe(t, reviewRequest(0, queue), "exact-newest")
	page := windowRead(t, f, "?view=recent")
	if got, want := windowNumbers(page), []int64{2, 4, 5}; !reflect.DeepEqual(got, want) || page.HasMore || page.HeadPosition != nil {
		t.Fatal("newest known instants must compare exact chronology, leaving unknown merged visible", page)
	}
}

func TestQueueWindowEmptyAndZeroHead(t *testing.T) {
	f := newAPIFixture(t)
	for _, view := range []string{"recent", "merged"} {
		page := windowRead(t, f, "?view="+view)
		if page.Configured || page.Items == nil || len(page.Items) != 0 || page.HasMore || page.Cursor != "" || page.HeadPosition != nil {
			t.Fatal("unconfigured filtered queue changed empty semantics", page)
		}
	}
	open := samplePull(1, "open head at zero")
	open.State = "open"
	f.observe(t, reviewRequest(0, []PullInput{open}), "zero-head")
	page := windowRead(t, f, "?view=recent")
	if len(page.Items) != 1 || page.HeadPosition == nil || *page.HeadPosition != 0 || page.Items[0].QueuePosition == nil || *page.Items[0].QueuePosition != 0 {
		t.Fatal("zero is known placement, not missing", page)
	}
	page = windowRead(t, f, "?view=merged")
	if !page.Configured || len(page.Items) != 0 || page.HasMore || page.HeadPosition != nil {
		t.Fatal("empty merged history claimed a head position", page)
	}
}

func TestQueueWindowCutoffUsesFirstPageClock(t *testing.T) {
	now := time.Date(2026, 10, 20, 3, 0, 0, 123456789, time.FixedZone("offset", 13*3600))
	first, err := queueWindowAfter("recent", "", now)
	if err != nil || first.Position != -1 || first.Cutoff != now.UTC().Add(-48*time.Hour).Format(time.RFC3339Nano) {
		t.Fatal("first-page cutoff must be exactly 48 hours before its clock", first, err)
	}
	first.Snapshot, first.Position = "retained-snapshot", 0
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	continued, err := queueWindowAfter("recent", string(raw), now.Add(30*24*time.Hour))
	if err != nil || continued != first {
		t.Fatal("continuation must retain first-page cutoff despite clock advance", continued, err)
	}
}

func TestQueueWindowLargeRetainedQueueAndPageOnlyDetails(t *testing.T) {
	f := newAPIFixture(t)
	old := time.Now().UTC().Add(-10 * 24 * time.Hour).Format(time.RFC3339Nano)
	// Ordinary bounded edits grow beyond a single request's 100-entry cap.
	// Unknown time precedes the known-time ties and cannot consume their slots.
	for batch := 0; batch < 3; batch++ {
		var pulls []QueuePullInput
		for number := batch*100 + 1; number <= (batch+1)*100 && number <= 203; number++ {
			pull := QueuePullInput{Number: int64(number), Title: "retained history", State: "merged", BaseRef: "main", CIState: "success", Mergeability: "mergeable", MergedAt: old}
			if number == 1 {
				pull.MergedAt = ""
			}
			if number == 203 {
				pull.State, pull.MergedAt = "open", ""
			}
			pulls = append(pulls, pull)
		}
		if result := queueEditHTTP(f, queueEditRequest(int64(batch), pulls, nil), fmt.Sprintf("window-growth-%d", batch)); result.Code != 201 {
			t.Fatal("bounded queue growth failed", result.Code, result.Body.String())
		}
	}
	// Poison a detail summary outside the eligible recent slice. Reading that
	// row explicitly still fails, while compact eligibility never decodes it.
	if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET recent_runs_json='invalid detailed summary' WHERE project_id=? AND number=100`, f.project); err != nil {
		t.Fatal(err)
	}
	before := importDatabaseState(t, f)
	page := windowRead(t, f, "?view=recent&limit=1")
	var got []int64
	seen := make(map[string]bool)
	for {
		if page.HeadPosition == nil || *page.HeadPosition != 202 || len(page.Items) != 1 {
			t.Fatal("large queue head or bounded page lost", page)
		}
		got = append(got, windowNumbers(page)...)
		if !page.HasMore {
			break
		}
		page = windowRead(t, f, "?view=recent&limit=1&cursor="+requireQueueContinuation(t, seen, page.Cursor))
	}
	if !reflect.DeepEqual(got, []int64{1, 2, 3, 203}) || page.Items[0].QueuePosition == nil || *page.Items[0].QueuePosition != 202 {
		t.Fatal("large retained queue was capped, ties shifted, or positions compressed", got, page)
	}
	merged := windowRead(t, f, "?view=merged&limit=1")
	if !reflect.DeepEqual(windowNumbers(merged), []int64{2}) || !merged.HasMore {
		t.Fatal("large merged history was capped or reordered", merged)
	}
	if w := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/pulls/100", f.readToken, "", nil); w.Code != 500 {
		t.Fatal("poisoned detailed summary must fail when deliberately selected", w.Code)
	}
	if !reflect.DeepEqual(before, importDatabaseState(t, f)) {
		t.Fatal("large filtered reads changed retained storage")
	}
}

func TestQueueWindowDefaultAllMatchesFrozenReader(t *testing.T) {
	f := newAPIFixture(t)
	queue := []PullInput{samplePull(4, "retained merge"), samplePull(9, "open"), samplePull(2, "closed")}
	queue[1].State, queue[2].State = "open", "closed"
	f.observe(t, reviewRequest(0, queue), "all-compatibility")
	var cursor string
	for _, limit := range []int{1, 2} {
		query := fmt.Sprintf("?limit=%d", limit)
		if cursor != "" {
			query += "&cursor=" + url.QueryEscape(cursor)
		}
		path := "/api/v1/projects/" + f.project + "/reviews/queue" + query
		request := httptest.NewRequest("GET", path, nil)
		request.SetPathValue("project_id", f.project)
		request.Header.Set("Authorization", "Bearer "+f.readToken)
		frozen := httptest.NewRecorder()
		// This predecessor reader is a separate frozen implementation of the
		// original all-queue ordering, signed cursor and response field set.
		metadataPre7Queue(f.store).ServeHTTP(frozen, request)
		current := f.call("GET", path, f.readToken, "", nil)
		if frozen.Code != 200 || current.Code != 200 || frozen.Body.String() != current.Body.String() {
			t.Fatalf("omitted view changed old wire bytes or cursor namespace: frozen=%d %s current=%d %s", frozen.Code, frozen.Body.String(), current.Code, current.Body.String())
		}
		var wire struct {
			Cursor string                       `json:"cursor"`
			Items  []map[string]json.RawMessage `json:"items"`
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(current.Body.Bytes(), &wire); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(current.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		assertKeys := func(value map[string]json.RawMessage, keys string) {
			t.Helper()
			want := strings.Fields(keys)
			if len(value) != len(want) {
				t.Fatalf("legacy keys: got %v; want %v", value, want)
			}
			for _, key := range want {
				if _, found := value[key]; !found {
					t.Fatalf("legacy response is missing %q: %v", key, value)
				}
			}
		}
		keys := "project_id configured revision snapshot_id source observed_at recorded_at items has_more"
		if limit == 1 {
			keys += " cursor"
			if wire.Cursor == "" {
				t.Fatal("first page must issue a legacy cursor")
			}
		}
		assertKeys(envelope, keys)
		for _, item := range wire.Items {
			assertKeys(item, "number title state head_sha base_ref base_sha ci_state mergeability complete run_count run_counts attempt_count recent_runs latest_attempts")
		}
		cursor = wire.Cursor
	}
}

func TestQueueWindowRetirementAndPinnedPlacement(t *testing.T) {
	f := newAPIFixture(t)
	old := time.Now().UTC().Add(-10 * 24 * time.Hour)
	queue := make([]PullInput, 4)
	for index := range queue {
		queue[index] = samplePull(int64(index+1), "retained placement")
		queue[index].MergedAt = old.Add(-time.Duration(index) * time.Hour).Format(time.RFC3339Nano)
	}
	queue[3].State, queue[3].MergedAt = "open", ""
	f.observe(t, reviewRequest(0, queue), "before-retirement")
	pinned := windowRead(t, f, "?view=recent&limit=1")
	if result := queueEditHTTP(f, queueEditRequest(1, nil, []RetiredPull{{Number: 1, Reason: "defunct"}}), "window-retirement"); result.Code != 201 {
		t.Fatal("explicit retirement failed", result.Code, result.Body.String())
	}
	current := windowRead(t, f, "?view=recent")
	if !reflect.DeepEqual(windowNumbers(current), []int64{2, 3, 4}) || current.HeadPosition == nil || *current.HeadPosition != 3 || current.Items[0].QueuePosition == nil || *current.Items[0].QueuePosition != 1 {
		t.Fatal("retired row consumed newest-two slot or compressed placement", current)
	}
	continued := windowRead(t, f, "?view=recent&cursor="+url.QueryEscape(pinned.Cursor))
	if continued.SnapshotID != pinned.SnapshotID || !reflect.DeepEqual(windowNumbers(continued), []int64{2, 4}) || continued.HeadPosition == nil || *continued.HeadPosition != 3 {
		t.Fatal("retirement changed pinned recent membership or placement", continued)
	}
	if got := windowNumbers(windowRead(t, f, "?view=merged")); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Fatal("retired row reappeared in current merged history", got)
	}
	if w := f.call("GET", "/api/v1/projects/"+f.project+"/reviews/pulls/1?snapshot="+pinned.SnapshotID, f.readToken, "", nil); w.Code != 200 {
		t.Fatal("display retirement removed retained detail", w.Code)
	}
}

func TestManualQueueKeepsSavedOrderWithParentLabels(t *testing.T) {
	nodes := []queueNode{componentNode(2, "child", "root"), componentNode(1, "root", "develop"), componentNode(3, "independent", "develop")}
	got, parents := orderedRecentNodesMode(nodes, 701, time.Now(), "manual")
	if !slices.Equal(componentNumbers(got), []int64{2, 1, 3}) || parents[2] != 1 {
		t.Fatal(got, parents)
	}
	auto, _ := orderedRecentNodesMode(nodes, 701, time.Now(), "auto")
	if !slices.Equal(componentNumbers(auto), []int64{3, 1, 2}) {
		t.Fatal(auto)
	}
}
func TestQueueSortingRevisionInvalidatesPagination(t *testing.T) {
	f := newAPIFixture(t)
	pulls := []PullInput{samplePull(1, "one"), samplePull(2, "two"), samplePull(3, "three")}
	for i := range pulls {
		pulls[i].State, pulls[i].BaseRef = "open", "develop" // execution order applies to active entries
	}
	pulls[2].BaseRef = "one" // automatic topology must put the parent ahead of its child
	f.observe(t, reviewRequest(0, pulls), "sorting-pages")
	setTopologyBranches(t, f, map[int64]PullBranches{
		1: {HeadRepositoryID: 701, HeadRef: "one", DeliveryRef: "develop"},
		2: {HeadRepositoryID: 701, HeadRef: "two", DeliveryRef: "develop"},
		3: {HeadRepositoryID: 701, HeadRef: "three", DeliveryRef: "develop"},
	})
	_, err := f.store.DB().Exec(`CREATE TABLE review_execution_config(project_id TEXT,revision INTEGER,body_json TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.store.DB().Exec(`INSERT INTO review_execution_config VALUES(?,1,?)`, f.project, `{"queue":[3,1,2],"mode":"manual"}`)
	if err != nil {
		t.Fatal(err)
	}
	get := func(cursor string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/queue?view=recent&limit=1"+cursor, nil)
		r.Header.Set("Authorization", "Bearer "+f.readToken)
		r.Header.Set("X-FC-Queue-Topology", "v1")
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		return w
	}
	first := get("")
	var page QueueResponse
	if first.Code != 200 || json.Unmarshal(first.Body.Bytes(), &page) != nil || !page.HasMore || len(page.Items) != 1 || page.Items[0].Number != 3 {
		t.Fatal(first.Code, first.Body.String())
	}
	continuation := "&cursor=" + url.QueryEscape(page.Cursor)
	second := get(continuation)
	var next QueueResponse
	if second.Code != http.StatusOK || json.Unmarshal(second.Body.Bytes(), &next) != nil || len(next.Items) != 1 || next.Items[0].Number != 1 {
		t.Fatalf("valid continuation before sorting revision change: %d %s", second.Code, second.Body.String())
	}
	_, err = f.store.DB().Exec(`INSERT INTO review_execution_config VALUES(?,2,?)`, f.project, `{"queue":[3,1,2],"mode":"auto"}`)
	if err != nil {
		t.Fatal(err)
	}
	stale := get(continuation)
	if stale.Code != http.StatusBadRequest || !strings.Contains(stale.Body.String(), "Queue sorting changed; reload the queue.") {
		t.Fatalf("old cursor did not report changed sorting: %d %s", stale.Code, stale.Body.String())
	}
	fresh := get("")
	var automatic QueueResponse
	if fresh.Code != 200 || json.Unmarshal(fresh.Body.Bytes(), &automatic) != nil || len(automatic.Items) != 1 || automatic.Items[0].Number != 2 {
		t.Fatalf("automatic order did not differ from manual: %d %s", fresh.Code, fresh.Body.String())
	}
}

func TestQueueSortingInvalidStoredConfigurationIsStorageError(t *testing.T) {
	f := newAPIFixture(t)
	f.observe(t, reviewRequest(0, []PullInput{samplePull(1, "one")}), "sorting-malformed")
	if _, err := f.store.DB().Exec(`CREATE TABLE review_execution_config(project_id TEXT,revision INTEGER,body_json TEXT)`); err != nil {
		t.Fatal(err)
	}
	for i, raw := range []string{`{`, `{"queue":[1],"mode":"unsupported"}`, `{"queue":[1,1],"mode":"manual"}`, `{"queue":null,"mode":"auto"}`} {
		if _, err := f.store.DB().Exec(`DELETE FROM review_execution_config WHERE project_id=?`, f.project); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.DB().Exec(`INSERT INTO review_execution_config VALUES(?,?,?)`, f.project, i+1, raw); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+f.project+"/reviews/queue?view=recent&limit=1", nil)
		req.Header.Set("Authorization", "Bearer "+f.readToken)
		req.Header.Set("X-FC-Queue-Topology", "v1")
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"code":"storage_unavailable"`) {
			t.Fatalf("case %d: got %d %s", i, w.Code, w.Body.String())
		}
	}
}

func TestRecentMergeTiesRetainSnapshotOrderAcrossPages(t *testing.T) {
	f := newAPIFixture(t)
	old := time.Now().UTC().Add(-72 * time.Hour).Format(time.RFC3339Nano)
	var pulls []PullInput
	for _, n := range []int64{1, 2, 3} {
		p := samplePull(n, "merged")
		p.MergedAt = old
		pulls = append(pulls, p)
	}
	open := samplePull(4, "open")
	open.State = "open"
	pulls = append(pulls, open)
	f.observe(t, reviewRequest(0, pulls), "retained-order")
	if _, err := f.store.DB().Exec(`CREATE TABLE review_execution_config(project_id TEXT,revision INTEGER,body_json TEXT);
		INSERT INTO review_execution_config VALUES(?,1,?)`, f.project, `{"queue":[3,1,2,4],"mode":"manual"}`); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, importBase(f)+"/queue?view=recent&limit=1", nil)
	req.SetPathValue("project_id", f.project)
	req.Header.Set("Authorization", "Bearer "+f.readToken)
	scope, err := f.store.Scope(req, "read")
	if err != nil {
		t.Fatal(err)
	}
	read := func(token string, want int64) QueueResponse {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, req.URL.Path+"?view=recent&limit=1&cursor="+url.QueryEscape(token), nil)
		if token == "" {
			r = req.Clone(t.Context())
		}
		r.Header.Set("Authorization", "Bearer "+f.readToken)
		r.Header.Set("X-FC-Queue-Topology", "v1")
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		var page QueueResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].Number != want {
			t.Fatalf("want PR %d: %d %s", want, w.Code, w.Body.String())
		}
		return page
	}
	first := read("", 1)
	second := read(first.Cursor, 2)
	if last := read(second.Cursor, 4); last.HasMore {
		t.Fatal("another old merged row entered recent pagination")
	}
	filter := "reviews.queue:recent:v1:topology"
	raw, err := f.store.ParseCursor(scope, filter, first.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	var current queueWindowCursor
	if err := json.Unmarshal([]byte(raw), &current); err != nil {
		t.Fatal(err)
	}
	// Positions are ordinal ranks in this result vector, not pull numbers
	// or catalog positions. Verify the legacy first rank really was PR 3.
	if err := f.store.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		nodes, repo, err := readQueueNodes(ctx, tx, f.project, current.Snapshot)
		if err != nil {
			return err
		}
		cutoff, err := time.Parse(time.RFC3339Nano, current.Cutoff)
		if err != nil {
			return err
		}
		nodes = savedQueueNodes(nodes, []int64{3, 1, 2, 4})
		ordered, _ := orderedRecentNodesWithTie(nodes, repo, cutoff, "manual", false)
		if len(ordered) != 3 || ordered[0].number != 3 || ordered[1].number != 1 || ordered[2].number != 4 {
			return fmt.Errorf("unexpected legacy projection: %+v", ordered)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if current.Position != 0 || !current.RetainedMergeOrder {
		t.Fatalf("first fresh page didn't issue a retained-order rank zero: %+v", current)
	}
	payload := fmt.Sprintf(`{"view":"recent","snapshot":%q,"position":0,"cutoff":%q,"sorting_revision":1}`, current.Snapshot, current.Cutoff)
	resume := read(f.store.Cursor(scope, filter, payload), 1)
	if last := read(resume.Cursor, 4); last.HasMore {
		t.Fatal("legacy continuation repeated or skipped its remaining pages")
	}
}

func TestOversizedStoredQueuePriorityReturnsDomainError(t *testing.T) {
	f := newAPIFixture(t)
	if _, err := f.store.DB().Exec(`CREATE TABLE IF NOT EXISTS review_queue_priority (project_id TEXT PRIMARY KEY,revision INTEGER,pulls_json TEXT);
		INSERT INTO review_queue_priority VALUES(?,1,?)`, f.project, "["+strings.Repeat(" ", 1200)+"]"); err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, readErr := ReadQueuePriority(t.Context(), tx, f.project)
	for _, err := range []error{readErr, ValidateQueuePrioritySnapshot(t.Context(), tx)} {
		var typed *core.Error
		if !errors.As(err, &typed) || typed.Code != "storage_unavailable" || typed.Status != 503 {
			t.Fatalf("untyped retained-priority failure: %v", err)
		}
	}
}

func TestNonIntegerStoredQueuePriorityReturnsDomainError(t *testing.T) {
	f := newAPIFixture(t)
	if _, err := f.store.DB().Exec(`CREATE TABLE IF NOT EXISTS review_queue_priority(project_id TEXT PRIMARY KEY,revision INTEGER,pulls_json TEXT);
        INSERT INTO review_queue_priority VALUES(?,1.5,'[1]')`, f.project); err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, readErr := ReadQueuePriority(t.Context(), tx, f.project)
	for _, err := range []error{readErr, ValidateQueuePrioritySnapshot(t.Context(), tx)} {
		var typed *core.Error
		if !errors.As(err, &typed) || typed.Code != "storage_unavailable" || typed.Status != 503 {
			t.Fatalf("untyped revision corruption: %v", err)
		}
	}
}

func TestReviewSizeWitnessTracksPinnedMembershipAndKnownZero(t *testing.T) {
	f := newAPIFixture(t)
	padding, target := nativePull(1), completedChannelPull()
	padding.State, target.State = "open", "open"
	target.Number = 2
	target.Runs[0].Attributable = false
	target.Runs[1].Complete = false
	target.Runs[2].Outcome = "failed"
	target.Diff = &PullDiff{Files: 7}
	if target.Runs[3].Finalized {
		t.Fatal("an eligible run must be unfinalized in this fixture")
	}
	historyPhysicalExec(t, f, `CREATE TABLE project_presentations(project_id TEXT PRIMARY KEY,state_json TEXT NOT NULL);
 INSERT INTO project_presentations VALUES(?, '{"suggested_max_pr_files":10}')`, f.project)
	post := func(revision int64, queue []PullInput, retired bool) Receipt {
		t.Helper()
		req := reviewRequest(revision-1, queue)
		if retired {
			req.Retired = []RetiredPull{{Number: 2, Reason: "defunct"}}
		}
		return historyObservationPost(t, f, req, fmt.Sprintf("exact-size-%d", revision))
	}
	first := post(1, []PullInput{padding, target}, false)
	firstRecent := windowRead(t, f, "?view=recent&limit=1").Cursor
	activePage := func(query string) ActiveQueueResponse {
		t.Helper()
		w := f.call("GET", importBase(f)+"/queue/active"+query, f.readToken, "", nil)
		var page ActiveQueueResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		return page
	}
	firstActive := activePage("?limit=1").Cursor
	if firstRecent == "" || firstActive == "" {
		t.Fatal("both routes must page")
	}
	target.Runs[0].Attributable = true
	historyPhysicalExec(t, f, `CREATE TRIGGER refuse_size_witness BEFORE INSERT ON review_size_completions
 BEGIN SELECT RAISE(ABORT,'fixture witness write failure'); END`)
	before := historyMigrationDatabaseDigest(t, f)
	rejected := f.call("POST", importBase(f)+"/observations", f.admin, "exact-size-rollback", reviewRequest(1, []PullInput{padding, target}))
	if rejected.Code < 500 || historyMigrationDatabaseDigest(t, f) != before {
		t.Fatal("a failed witness write leaked other changes from the snapshot publication", rejected.Code)
	}
	historyPhysicalExec(t, f, `DROP TRIGGER refuse_size_witness`)
	second := post(2, []PullInput{padding, target}, false)
	padding.Title = "unrelated active title"
	third := post(3, []PullInput{padding, target}, false)
	var firstBody, secondBody int64
	for i, want := range []*int64{&firstBody, &secondBody} {
		if err := f.store.DB().QueryRow(`SELECT version_revision FROM review_pull_memberships
 WHERE project_id=? AND number=2 AND start_revision<=? AND (end_revision IS NULL OR end_revision>?)`, f.project, i+1, i+1).Scan(want); err != nil {
			t.Fatal(err)
		}
	}
	if firstBody != secondBody {
		t.Fatalf("an older attribution change unexpectedly changed pull body %d -> %d", firstBody, secondBody)
	}
	if a := windowRead(t, f, "?view=recent&limit=1&cursor="+url.QueryEscape(firstRecent)).Items[0].ReviewSize; a == nil || a.Unavailable || a.CompletedReviews == nil || *a.CompletedReviews != 21 {
		t.Fatalf("pinned recent size %+v", a)
	}
	if a := activePage("?limit=1&cursor=" + url.QueryEscape(firstActive)).Items[0].ReviewSize; a == nil || a.Unavailable || a.CompletedReviews == nil || *a.CompletedReviews != 21 {
		t.Fatalf("pinned active size %+v", a)
	}
	if a := activePage("").Items[1].ReviewSize; a == nil || a.Unavailable || a.CompletedReviews == nil || *a.CompletedReviews != 22 {
		t.Fatalf("latest active size %+v", a)
	}
	post(4, []PullInput{padding}, true)
	target.Runs = append([]RunInput(nil), target.Runs[1])
	target.Runs[0].Attributable = false
	fifth := post(5, []PullInput{padding, target}, false)
	target.Runs = nil
	post(6, []PullInput{padding, target}, false)
	for _, tc := range []struct{ revision, start, count int64 }{
		{1, 1, 21}, {2, 2, 22}, {3, 2, 22}, {4, 0, 0}, {5, 5, 0}, {6, 5, 0},
	} {
		got, err := readReviewSizeCompletion(t.Context(), f.store.DB(), f.project, 2, tc.revision)
		if tc.start == 0 {
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("retired revision %d returned %+v, %v; want sql.ErrNoRows", tc.revision, got, err)
			}
			continue
		}
		if err != nil || got.start != tc.start || got.count != tc.count {
			t.Fatalf("review-size interval at %d: %+v, %v; want %+v", tc.revision, got, err, tc)
		}
	}
	if err := ValidateReviewSizeCompletion(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
	historyPhysicalExec(t, f, `INSERT INTO metadata(key,value) VALUES(?, '3')`, core.ReviewHistoryFloorPrefix+f.project)
	// Simulate only the already-eligible slice of future retention: the
	// interval crossing the floor must keep its original anchor and value.
	historyPhysicalExec(t, f, `DELETE FROM review_size_completions WHERE project_id=? AND end_revision<=3`, f.project)
	if err := ValidateReviewSizeCompletion(t.Context(), f.store.DB()); err != nil {
		t.Fatal("valid crossing interval at floor", err)
	}
	plan, err := f.store.DB().Query(`EXPLAIN QUERY PLAN `+selectReviewSizeCompletion, f.project, 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	if !plan.Next() {
		t.Fatal("missing lookup plan", plan.Err())
	}
	var a, b, unused int
	var detail string
	if err := plan.Scan(&a, &b, &unused, &detail); err != nil || !strings.Contains(detail, "SEARCH review_size_completions") ||
		!strings.Contains(detail, "project_id=? AND pull_number=? AND start_revision<?") || plan.Next() {
		t.Fatalf("lookup is not one primary-key range seek: %s (%v)", detail, err)
	}
	plan.Close()
	if pull := activePage("").Items[1]; pull.Number != 2 || pull.ReviewSize == nil || pull.ReviewSize.Unavailable ||
		pull.ReviewSize.CompletedReviews == nil || *pull.ReviewSize.CompletedReviews != 0 {
		t.Fatalf("visible owner did not report its known zero: %+v", pull.ReviewSize)
	}
	// A missing row for a visible owner must fail closed, even though the
	// expected count is zero and an earlier expired witness survives.
	historyPhysicalExec(t, f, `DELETE FROM review_size_completions WHERE project_id=? AND pull_number=2 AND start_revision=5`, f.project)
	if a := activePage("").Items[1].ReviewSize; a == nil || !a.Unavailable {
		t.Fatalf("missing known-zero witness became a guess: %+v", a)
	}
	if ValidateReviewSizeCompletion(t.Context(), f.store.DB()) == nil {
		t.Fatal("validation accepted a missing zero interval")
	}
	historyPhysicalExec(t, f, `INSERT INTO review_size_completions VALUES(?,2,5,NULL,0)`, f.project)
	historyPhysicalExec(t, f, `UPDATE review_size_completions SET completed_count=21 WHERE project_id=? AND pull_number=2 AND start_revision=2`, f.project)
	if ValidateReviewSizeCompletion(t.Context(), f.store.DB()) == nil {
		t.Fatal("validation accepted an in-range but false historical count")
	}
	if first.ID == second.ID || second.ID == third.ID || third.ID == fifth.ID {
		t.Fatal("independent exact snapshots were not published")
	}
}

func TestQueueSizingUsesDiffForExactEditedComparison(t *testing.T) {
	f := newAPIFixture(t)
	p := completedChannelPull()
	p.State, p.BaseRef, p.BaseSHA = "open", "main", strings.Repeat("b", 40)
	p.Diff = &PullDiff{Files: 7}
	draft := false
	p.IsDraft = &draft
	historyPhysicalExec(t, f, `CREATE TABLE project_presentations(project_id TEXT PRIMARY KEY,state_json TEXT NOT NULL);
 INSERT INTO project_presentations VALUES(?, '{"suggested_max_pr_files":10}')`, f.project)
	f.observe(t, reviewRequest(0, []PullInput{p}), "sized-comparison")
	read := func() PullSummary {
		t.Helper()
		page := windowRead(t, f, "?view=recent")
		if len(page.Items) != 1 || page.Items[0].Number != p.Number {
			t.Fatal(page)
		}
		item := page.Items[0]
		if item.ReviewSize == nil || item.ReviewSize.Unavailable || item.ReviewSize.CompletedReviews == nil ||
			item.IsDraft == nil || *item.IsDraft != draft {
			t.Fatalf("missing sizing history or retained non-diff metadata: %+v", item)
		}
		return item
	}
	initial := read()
	completed, retained := *initial.ReviewSize.CompletedReviews, initial.ReviewSize.RetainedReviews
	if retained == 0 || completed == 0 {
		t.Fatalf("fixture must have real review history: %+v", initial.ReviewSize)
	}
	edit := QueuePullInput{Number: p.Number, Title: "new title", State: p.State, HeadSHA: p.HeadSHA,
		BaseRef: p.BaseRef, BaseSHA: p.BaseSHA, CIState: p.CIState, Mergeability: p.Mergeability}
	for i, tc := range []struct {
		key     string
		baseRef string
		baseSHA string
		diff    *PullDiff
		want    *PullDiff
	}{
		{"title-only", p.BaseRef, p.BaseSHA, nil, p.Diff},
		{"retarget", "release", p.BaseSHA, nil, nil},
		{"fresh-comparison", "release", strings.Repeat("c", 40), &PullDiff{Files: 12}, &PullDiff{Files: 12}},
		{"base-sha-only", "release", strings.Repeat("d", 40), nil, nil},
	} {
		edit.BaseRef, edit.BaseSHA, edit.Diff = tc.baseRef, tc.baseSHA, tc.diff
		if w := queueEditHTTP(f, queueEditRequest(int64(i+1), []QueuePullInput{edit}, nil), tc.key); w.Code != http.StatusCreated {
			t.Fatal(w.Code, w.Body.String())
		}
		item := read()
		a := item.ReviewSize
		if !reflect.DeepEqual(item.Diff, tc.want) || (a.Files == nil) != (tc.want == nil) ||
			(tc.want != nil && *a.Files != tc.want.Files) || *a.CompletedReviews != completed || a.RetainedReviews != retained {
			t.Fatalf("%s: got diff %+v, assessment %+v; want diff %+v, %d completed / %d retained", tc.key, item.Diff, a, tc.want, completed, retained)
		}
	}
}
