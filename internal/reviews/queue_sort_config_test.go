package reviews

import (
	"encoding/json"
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
	f.observe(t, reviewRequest(0, []PullInput{samplePull(1, "one"), samplePull(2, "two"), samplePull(3, "three")}), "sorting-pages")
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
