package reviews

import (
	"encoding/json"
	"errors"
	"github.com/benhook1013/FireController/internal/core"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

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
		pulls[i].State = "open" // execution order applies to active entries
	}
	f.observe(t, reviewRequest(0, pulls), "sorting-pages")
	_, err := f.store.DB().Exec(`CREATE TABLE review_execution_config(project_id TEXT,revision INTEGER,body_json TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.store.DB().Exec(`INSERT INTO review_execution_config VALUES(?,1,?)`, f.project, `{"queue":[3,1,2],"queue_sort_mode":"manual"}`)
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
	if first.Code != 200 || json.Unmarshal(first.Body.Bytes(), &page) != nil || !page.HasMore {
		t.Fatal(first.Code, first.Body.String())
	}
	continuation := "&cursor=" + url.QueryEscape(page.Cursor)
	second := get(continuation)
	var next QueueResponse
	if second.Code != http.StatusOK || json.Unmarshal(second.Body.Bytes(), &next) != nil || len(next.Items) != 1 || next.Items[0].Number != 1 {
		t.Fatalf("valid continuation before sorting revision change: %d %s", second.Code, second.Body.String())
	}
	_, err = f.store.DB().Exec(`INSERT INTO review_execution_config VALUES(?,2,?)`, f.project, `{"queue":[3,1,2],"queue_sort_mode":"auto"}`)
	if err != nil {
		t.Fatal(err)
	}
	stale := get(continuation)
	if stale.Code != http.StatusBadRequest || !strings.Contains(stale.Body.String(), "Queue sorting changed; reload the queue.") {
		t.Fatalf("old cursor did not report changed sorting: %d %s", stale.Code, stale.Body.String())
	}
	fresh := get("")
	if fresh.Code != 200 {
		t.Fatal(fresh.Code, fresh.Body.String())
	}
}

func TestQueueSortingInvalidStoredConfigurationIsStorageError(t *testing.T) {
	f := newAPIFixture(t)
	f.observe(t, reviewRequest(0, []PullInput{samplePull(1, "one")}), "sorting-malformed")
	if _, err := f.store.DB().Exec(`CREATE TABLE review_execution_config(project_id TEXT,revision INTEGER,body_json TEXT)`); err != nil {
		t.Fatal(err)
	}
	for i, raw := range []string{`{`, `{"queue":[1],"queue_sort_mode":"unsupported"}`, `{"queue":[1,1],"queue_sort_mode":"manual"}`, `{"queue":null,"queue_sort_mode":"auto"}`} {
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
		INSERT INTO review_execution_config VALUES(?,1,?)`, f.project, `{"queue":[3,1,2,4],"queue_sort_mode":"manual"}`); err != nil {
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
	var legacy queueWindowCursor
	if err := json.Unmarshal([]byte(raw), &legacy); err != nil {
		t.Fatal(err)
	}
	legacy.RetainedMergeOrder = false // wire shape previously issued after PR #3
	payload, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	resume := read(f.store.Cursor(scope, filter, string(payload)), 1)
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
