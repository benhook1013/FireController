package jobs_test

import (
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func itemPatch(revision int64, done bool) map[string]any {
	return map[string]any{"expected_revision": revision, "done": done}
}

func TestChecklistItemPreservesPlanAndIgnoresUnrelatedJobRevision(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	items := []progressItem{{ID: "done", Text: "  Completed 雪\n", Done: true}, {ID: "target", Text: "Remaining <literal>", Done: false}, {ID: "last", Text: "Keep me", Done: false}}
	progressOK(t, a.call("PUT", base+"/checklist", token, "plan", progressReplace(1, 0, items)), 200)
	progressOK(t, a.call("PATCH", base, token, "progress", map[string]any{"expected_revision": 1, "progress": map[string]any{"summary": "Separate progress", "next": "Next"}}), 200)
	before := progressState(t, a)
	path := base + "/checklist/items/target"
	first := a.call("PATCH", path, token, "complete", itemPatch(1, true))
	progressOK(t, first, 200)
	if !strings.Contains(first.Body.String(), `"revision":2`) || !strings.Contains(first.Body.String(), `"job_revision":2`) || !strings.Contains(first.Body.String(), `"outcome":"updated"`) || strings.Contains(first.Body.String(), "literal") {
		t.Fatal("receipt was not compact or revisions incorrect", first.Body.String())
	}
	var notifications int
	if err := a.store.DB().QueryRow("SELECT count(*) FROM events WHERE event_type='job.checklist_replaced'").Scan(&notifications); err != nil || notifications != 2 {
		t.Fatal("item edit omitted existing live checklist-state notification", err, notifications)
	}
	wantJobID := base[strings.LastIndexByte(base, '/')+1:]
	var notifiedJobID string
	var notifiedRevision int64
	err := a.store.DB().QueryRow("SELECT resource_id, revision FROM events WHERE event_type='job.checklist_replaced' ORDER BY sequence DESC LIMIT 1").Scan(&notifiedJobID, &notifiedRevision)
	if err != nil || notifiedJobID != wantJobID || notifiedRevision != 2 {
		t.Fatalf("item edit event targeted job %q at revision %d, want %q at revision 2: %v", notifiedJobID, notifiedRevision, wantJobID, err)
	}
	after := progressState(t, a)
	if after["job_history"] != before["job_history"] || after["job_checklist_history"] != before["job_checklist_history"]+1 || after["events"] != before["events"]+1 {
		t.Fatal("checklist edit duplicated job history or omitted checklist event/history", before, after)
	}
	if got := a.call("PATCH", path, token, "complete", itemPatch(1, true)); got.Code != 200 || got.Body.String() != first.Body.String() || !reflect.DeepEqual(after, progressState(t, a)) {
		t.Fatal("exact replay repeated effects", got.Body.String())
	}
	progressOK(t, a.call("PATCH", path, token, "stale-noop", itemPatch(1, true)), 409)
	// Reuse the exact first body with a different item path. The specific
	// conflict code below distinguishes receipt identity from the stale CAS.
	conflict := a.call("PATCH", base+"/checklist/items/last", token, "complete", itemPatch(1, true))
	progressOK(t, conflict, 409)
	if !strings.Contains(conflict.Body.String(), `"code":"idempotency_conflict"`) {
		t.Fatal("different item did not report key reuse", conflict.Body.String())
	}
	if !reflect.DeepEqual(after, progressState(t, a)) {
		t.Fatal("stale or key conflict wrote state")
	}
	beforeNoop := contextState(t, a)
	noop := a.call("PATCH", path, token, "noop", itemPatch(2, true))
	progressOK(t, noop, 200)
	if !strings.Contains(noop.Body.String(), `"outcome":"unchanged"`) {
		t.Fatal("same completion state changed checklist")
	}
	noopState := contextState(t, a)
	delete(beforeNoop, "receipts")
	delete(noopState, "receipts")
	if !reflect.DeepEqual(beforeNoop, noopState) {
		t.Fatal("no-op changed rows other than its receipt")
	}
	var current progressChecklist
	decodeResponse(t, a.call("GET", base+"/checklist", token, "", nil), &current)
	items[1].Done = true
	if current.Revision != 2 || current.JobRevision != 2 || !reflect.DeepEqual(items, current.Items) {
		t.Fatal("selected update changed another item/text/order", current)
	}
	job := readWorking(t, a, base, token)
	if job.Revision != 2 || job.Progress.Summary != "Separate progress" || job.Progress.Next != "Next" || job.Checklist.Completed != 2 {
		t.Fatal("checklist edit changed unrelated job progress", job)
	}
	progressOK(t, a.call("PATCH", path, token, "reopen", itemPatch(2, false)), 200)
	var reopened progressChecklist
	response := a.call("GET", base+"/checklist", token, "", nil)
	progressOK(t, response, 200)
	decodeResponse(t, response, &reopened)
	items[1].Done = false
	if reopened.Revision != 3 || reopened.JobRevision != current.JobRevision || !reflect.DeepEqual(items, reopened.Items) {
		t.Fatal("reopening did not change only the requested item", reopened)
	}
	archive := a.call("GET", base+"/checklist/history?limit=2", token, "", nil)
	progressOK(t, archive, 200)
	var history struct {
		Items []progressChecklist `json:"items"`
	}
	decodeResponse(t, archive, &history)
	if len(history.Items) != 2 {
		t.Fatalf("expected completion and reopen history, got %#v", history.Items)
	}
	for i, want := range []progressChecklist{reopened, current} {
		got := history.Items[i]
		if got.Revision != want.Revision || got.JobRevision != want.JobRevision || !reflect.DeepEqual(got.Items, want.Items) {
			t.Fatalf("archived checklist revision %d = %#v, want %#v", want.Revision, got, want)
		}
	}
	if err := progressSnapshot(t, a); err != nil {
		t.Fatal(err)
	}
}

func TestChecklistItemStrictAuthorizationAndAtomicRollback(t *testing.T) {
	a, project, token, _, base := progressFixture(t)
	path := base + "/checklist/items/one"
	progressOK(t, a.call("PUT", base+"/checklist", token, "plan", progressReplace(1, 0, []progressItem{{ID: "one", Text: "Task"}})), 200)
	before := progressState(t, a)
	for i, body := range []string{`{}`, `{"expected_revision":1}`, `{"expected_revision":1,"done":null}`, `{"expected_revision":0,"done":true}`, `{"expected_revision":9223372036854775807,"done":true}`, `{"expected_revision":1,"done":true,"expected_job_revision":1}`, `{"expected_revision":1,"done":true,"done":false}`, `{"expected_revision":1,"done":"true"}`, `{"expected_revision":1,"Done":true}`} {
		r := httptest.NewRequest("PATCH", path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Idempotency-Key", fmt.Sprint("invalid", i))
		w := httptest.NewRecorder()
		a.mux.ServeHTTP(w, r)
		progressOK(t, w, 400)
	}
	progressOK(t, a.call("PATCH", path, token, "", itemPatch(1, true)), 400)
	progressOK(t, a.call("PATCH", path+"?unexpected=true", token, "query", itemPatch(1, true)), 400)
	progressOK(t, a.call("PATCH", base+"/checklist/items/missing", token, "missing", itemPatch(1, true)), 404)
	readonly := a.grant(project, "item-reader", "read")
	progressOK(t, a.call("PATCH", path, readonly, "readonly", itemPatch(1, true)), 403)
	other := a.createProject("foreign-item", "example/foreign-item")
	otherToken := a.grant(other, "other-item-client", "read", "write")
	progressOK(t, a.call("PATCH", strings.Replace(path, project, other, 1), otherToken, "foreign", itemPatch(1, true)), 404)
	progressOK(t, a.call("PATCH", path, otherToken, "foreign-token", itemPatch(1, true)), 403)
	// Project/grant setup creates its own state; failed item writes never do.
	state := progressState(t, a)
	if state["job_checklist_history"] != before["job_checklist_history"] || state["job_history"] != before["job_history"] {
		t.Fatal("rejected item operation changed history")
	}
	if _, err := a.store.DB().Exec(`CREATE TRIGGER fail_item_history BEFORE INSERT ON job_checklist_history BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`); err != nil {
		t.Fatal(err)
	}
	var unchanged progressChecklist
	initial := a.call("GET", base+"/checklist", token, "", nil)
	progressOK(t, initial, 200)
	decodeResponse(t, initial, &unchanged)
	progressOK(t, a.call("PATCH", path, token, "rollback", itemPatch(1, true)), 500)
	var afterFailure progressChecklist
	current := a.call("GET", base+"/checklist", token, "", nil)
	progressOK(t, current, 200)
	decodeResponse(t, current, &afterFailure)
	if !reflect.DeepEqual(afterFailure, unchanged) || unchanged.Revision != 1 || !reflect.DeepEqual(unchanged.Items, []progressItem{{ID: "one", Text: "Task"}}) {
		t.Fatal("history failure changed existing checklist", afterFailure)
	}
	if !reflect.DeepEqual(state, progressState(t, a)) {
		t.Fatal("history failure left partial checklist/event/receipt")
	}
	if _, err := a.store.DB().Exec(`DROP TRIGGER fail_item_history`); err != nil {
		t.Fatal(err)
	}
	retry := a.call("PATCH", path, token, "rollback", itemPatch(1, true))
	progressOK(t, retry, 200)
	if !strings.Contains(retry.Body.String(), `"outcome":"updated"`) {
		t.Fatal("same-key retry did not update the rolled-back item", retry.Body.String())
	}
	progressOK(t, a.call("PATCH", path, readonly, "rollback", itemPatch(1, true)), 403)
}

func TestChecklistItemConcurrentCompletionHasOneWinner(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	progressOK(t, a.call("PUT", base+"/checklist", token, "plan", progressReplace(1, 0, []progressItem{{ID: "one", Text: "Task"}, {ID: "two", Text: "Other"}})), 200)
	var wg sync.WaitGroup
	type result struct {
		id     string
		status int
	}
	results := make(chan result, 2)
	for _, id := range []string{"one", "two"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- result{id, a.call("PATCH", base+"/checklist/items/"+id, token, "complete-"+id, itemPatch(1, true)).Code}
		}()
	}
	wg.Wait()
	close(results)
	counts := map[int]int{}
	winner := ""
	for result := range results {
		counts[result.status]++
		if result.status == 200 {
			winner = result.id
		}
	}
	if counts[200] != 1 || counts[409] != 1 {
		t.Fatal("concurrent updates lost guard", counts)
	}
	var current progressChecklist
	response := a.call("GET", base+"/checklist", token, "", nil)
	progressOK(t, response, 200)
	decodeResponse(t, response, &current)
	want := []progressItem{{ID: "one", Text: "Task", Done: winner == "one"}, {ID: "two", Text: "Other", Done: winner == "two"}}
	if current.Revision != 2 || !reflect.DeepEqual(current.Items, want) {
		t.Fatal("concurrent completion changed more than the winning item", winner, current)
	}
}
