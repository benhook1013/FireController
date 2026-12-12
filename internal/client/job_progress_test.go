package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/jobtest"
)

func progressUpdate() client.Update {
	return client.Update{ID: "update-one", ProjectID: "project-one", JobID: "job-one", JobRevision: 2,
		Sequence: 8, ActorID: "principal-one", WorkerID: "", Body: "  completed <literal>\n", Evidence: []string{"proof-one"}, CreatedAt: "2026-10-15T00:00:00Z"}
}

func progressChecklist() client.Checklist {
	return client.Checklist{JobID: "job-one", JobRevision: 2, Revision: 3, Items: []client.ChecklistItem{{ID: "plan_1", Text: "  preserve text\t", Done: false}}}
}

func progressJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func progressResponseClient(t *testing.T, body string) (*client.Client, *atomic.Int64) {
	t.Helper()
	calls := &atomic.Int64{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return newClient(t, s), calls
}

func TestJobProgressClientNoOpEditReturnsCurrentRevisionAndReplays(t *testing.T) {
	f := newMutationFixture(t)
	server := httptest.NewServer(f.handler)
	defer server.Close()
	c := f.newClient(t, f.admin, f.sender, server.URL)

	title := "Keep this title"
	job, err := c.CreateJob(t.Context(), "no-op-create", client.CreateJobRequest{Title: title})
	if err != nil {
		t.Fatal(err)
	}
	events := f.eventCount(t)
	request := client.UpdateJobRequest{ExpectedRevision: job.Revision, Title: &title}
	want := client.JobReceipt{ID: job.ID, Revision: job.Revision, Outcome: "unchanged"}
	for range 2 {
		got, err := c.UpdateJob(t.Context(), "no-op-edit", job.ID, request)
		if err != nil || got != want {
			t.Fatalf("got %+v, %v; want %+v", got, err, want)
		}
	}
	if got := f.eventCount(t); got != events {
		t.Fatalf("unchanged edit appended events: got %d, want %d", got, events)
	}
	newTitle := "Changed by another key"
	updated, err := c.UpdateJob(t.Context(), "advance-revision", job.ID, client.UpdateJobRequest{ExpectedRevision: job.Revision, Title: &newTitle})
	if err != nil || updated.Revision != job.Revision+1 || updated.Outcome != "updated" {
		t.Fatalf("could not advance the job revision: %+v, %v", updated, err)
	}
	eventsAfterUpdate := f.eventCount(t)
	replayed, err := c.UpdateJob(t.Context(), "no-op-edit", job.ID, request)
	if err != nil || replayed != want {
		t.Fatalf("replay got %+v, %v; want original receipt %+v", replayed, err, want)
	}
	if got := f.eventCount(t); got != eventsAfterUpdate {
		t.Fatalf("unchanged replay appended events: got %d, want %d", got, eventsAfterUpdate)
	}
}

func TestJobProgressClientEditReceiptPairsOutcomeAndRevision(t *testing.T) {
	for _, receipt := range []client.JobReceipt{
		{ID: "job-one", Revision: 2, Outcome: "updated"},
		{ID: "job-one", Revision: 3, Outcome: "unchanged"},
		{ID: "job-one", Revision: 2, Outcome: "created"},
		{ID: "job-other", Revision: 2, Outcome: "unchanged"},
	} {
		t.Run(receipt.Outcome+"/"+receipt.ID, func(t *testing.T) {
			c, calls := progressResponseClient(t, progressJSON(t, receipt))
			_, err := c.UpdateJob(t.Context(), "edit-once", "job-one", client.UpdateJobRequest{ExpectedRevision: 2, Title: ptr("Update title")})
			var failure *client.Error
			if !errors.As(err, &failure) || failure.Code != "invalid_response" || !failure.OutcomeUnknown || calls.Load() != 1 {
				t.Fatalf("expected invalid uncertain receipt without retry, got %v (%d calls)", err, calls.Load())
			}
		})
	}
}

func TestJobProgressClientPublicAPIReplayHistoryAndLostCommittedResponse(t *testing.T) {
	f := newMutationFixture(t)
	var lost atomic.Bool
	lost.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/updates") && lost.CompareAndSwap(true, false) {
			recorded := httptest.NewRecorder()
			f.handler.ServeHTTP(recorded, r)
			if recorded.Code != 201 {
				t.Errorf("retained update replay failed before response loss: %d %s", recorded.Code, recorded.Body.String())
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(recorded.Code)
			_, _ = io.WriteString(w, "{")
			return
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	c := f.newClient(t, f.admin, f.sender, server.URL)
	job, err := c.CreateJob(t.Context(), "progress-job", client.CreateJobRequest{Title: "Progress without brief edits", Brief: "Standing instructions", WorkerID: f.sender})
	if err != nil {
		t.Fatal(err)
	}
	// The retired append has no typed writer. Prove its underlying protected
	// HTTP route still recovers only a retained receipt with exact old inputs.
	narrative := "  exact narrative <text>\n"
	jobtest.SeedArchive(t, f.store, f.admin, f.project, f.sender, job.ID, jobtest.LegacyArchive{Key: "lost-progress", Body: narrative, Revision: 1})
	replayAppend := func(key string) (int, []byte) {
		t.Helper()
		body := progressJSON(t, map[string]any{"expected_job_revision": 1, "body": narrative, "evidence": []string{}})
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			server.URL+"/api/v1/projects/"+f.project+"/jobs/"+job.ID+"/updates", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+f.admin)
		request.Header.Set("X-FC-Instance", f.store.InstanceID())
		request.Header.Set("X-FC-Worker", f.sender)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", key)
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, raw
	}
	code, raw := replayAppend("lost-progress")
	if code != http.StatusCreated || json.Valid(raw) {
		t.Fatal("fixture did not lose the original successful append response", code)
	}
	code, raw = replayAppend("lost-progress")
	type legacyAppendReceipt struct {
		ID          string `json:"id"`
		Sequence    int64  `json:"sequence"`
		JobRevision int64  `json:"job_revision"`
		Outcome     string `json:"outcome"`
	}
	var first legacyAppendReceipt
	if code != http.StatusCreated || json.Unmarshal(raw, &first) != nil || first.JobRevision != 1 || first.Outcome != "created" {
		t.Fatal("retained append receipt unavailable", code, first)
	}
	updates, err := c.JobUpdates(t.Context(), job.ID, client.PageOptions{})
	if err != nil || len(updates.Items) != 1 || updates.Items[0].ID != first.ID || updates.Items[0].Body != narrative || updates.Items[0].Evidence == nil || updates.Items[0].ProjectID != f.project || updates.Items[0].WorkerID != f.sender {
		t.Fatal(updates, err)
	}
	empty, err := c.JobChecklist(t.Context(), job.ID)
	if err != nil || empty.Revision != 0 || empty.Items == nil || len(empty.Items) != 0 {
		t.Fatal(empty, err)
	}
	items := []client.ChecklistItem{{ID: "inspect", Text: "  inspect exact inputs\n"}, {ID: "verify_2", Text: "Verify result", Done: true}}
	set := client.ReplaceChecklistRequest{ExpectedJobRevision: 1, ExpectedRevision: 0, Items: items}
	changed, err := c.ReplaceJobChecklist(t.Context(), "first-plan", job.ID, set)
	if err != nil || changed.Revision != 1 || changed.Outcome != "updated" {
		t.Fatal(changed, err)
	}
	beforeNoop := f.eventCount(t)
	set.ExpectedRevision = 1
	unchanged, err := c.ReplaceJobChecklist(t.Context(), "same-plan", job.ID, set)
	if err != nil || unchanged.Revision != 1 || unchanged.Outcome != "unchanged" || f.eventCount(t) != beforeNoop {
		t.Fatal("identical plan appended an event", unchanged, err)
	}
	title := "New standing brief revision"
	_, err = c.UpdateJob(t.Context(), "progress-edit", job.ID, client.UpdateJobRequest{ExpectedRevision: 1, Title: &title})
	if err != nil {
		t.Fatal(err)
	}
	code, raw = replayAppend("lost-progress")
	var replay legacyAppendReceipt
	if code != http.StatusCreated || json.Unmarshal(raw, &replay) != nil || replay != first {
		t.Fatal("original append changed after job edit", code, replay)
	}
	code, raw = replayAppend("stale-update")
	var refusal struct{ Error client.Error }
	if code != http.StatusGone || json.Unmarshal(raw, &refusal) != nil || refusal.Error.Code != "job_append_retired" {
		t.Fatal("new legacy append did not fail closed", code, refusal.Error.Code)
	}
	set.ExpectedJobRevision = 2
	set.Items = []client.ChecklistItem{items[1], items[0]}
	second, err := c.ReplaceJobChecklist(t.Context(), "reorder-plan", job.ID, set)
	if err != nil || second.Revision != 2 || second.JobRevision != 2 {
		t.Fatal(second, err)
	}
	beforeRead := f.eventCount(t)
	current, err := c.JobChecklist(t.Context(), job.ID)
	if err != nil || current.JobRevision != 2 || current.Revision != 2 || !reflect.DeepEqual(current.Items, set.Items) {
		t.Fatal(current, err)
	}
	history, err := c.JobChecklistHistory(t.Context(), job.ID, client.PageOptions{Limit: 1})
	if err != nil || len(history.Items) != 1 || history.Items[0].Revision != 2 || history.Items[0].JobRevision != 2 || !history.HasMore {
		t.Fatal(history, err)
	}
	older, err := c.JobChecklistHistory(t.Context(), job.ID, client.PageOptions{Limit: 1, Cursor: history.Cursor})
	if err != nil || len(older.Items) != 1 || older.Items[0].Revision != 1 || older.Items[0].JobRevision != 1 || !reflect.DeepEqual(older.Items[0].Items, items) || older.HasMore {
		t.Fatal(older, err)
	}
	jobHistory, err := c.JobHistory(t.Context(), job.ID, client.PageOptions{})
	if err != nil || len(jobHistory.Items) != 2 || f.eventCount(t) != beforeRead || f.providerCalls.Load() != 1 {
		t.Fatal("progress changed brief history/provider/read effects", jobHistory, err)
	}
	var receipts int
	// Refusal and exact replay leave the one retained receipt intact.
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM receipts WHERE key='lost-progress'`).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatal(receipts, err)
	}
}

func TestJobProgressClientBoundRoutesAndExplicitSinglePages(t *testing.T) {
	var calls atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		calls.Add(1)
		if r.Header.Get("X-FC-Instance") != "instance-one" || r.Header.Get("X-FC-Worker") != "worker-one" || r.Header.Get("Authorization") != "Bearer "+testToken {
			t.Error("binding lost")
		}
		switch r.Method + " " + r.URL.Path {
		case "PATCH /api/v1/projects/project-one/jobs/job-one":
			var in client.UpdateJobRequest
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.ExpectedRevision != 2 || in.Progress == nil ||
				in.Progress.Evidence == nil || *in.Progress.Evidence == nil || len(*in.Progress.Evidence) != 0 ||
				in.Progress.Summary == nil || *in.Progress.Summary != "  body\n" || r.Header.Get("Idempotency-Key") != "update-key" {
				t.Error("update normalized text/key incorrectly")
			}
			write(w, http.StatusOK, client.JobReceipt{ID: "job-one", Revision: 3, Outcome: "updated"})
		case "GET /api/v1/projects/project-one/jobs/job-one/updates":
			if r.URL.Query().Get("limit") != "20" || len(r.URL.Query()) != 1 {
				t.Error("default page is not bounded20")
			}
			write(w, 200, client.Page[client.Update]{Items: []client.Update{progressUpdate()}, HasMore: true, Cursor: "explicit-next"})
		case "GET /api/v1/projects/project-one/jobs/job-one/checklist":
			write(w, 200, progressChecklist())
		case "PUT /api/v1/projects/project-one/jobs/job-one/checklist":
			var in client.ReplaceChecklistRequest
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.ExpectedRevision != 0 || in.Items == nil || len(in.Items) != 0 || r.Header.Get("Idempotency-Key") != "empty-plan" {
				t.Error("explicit zero/empty plan lost")
			}
			write(w, 200, client.ChecklistReceipt{ID: "job-one", Revision: 0, JobRevision: 2, Outcome: "unchanged"})
		case "GET /api/v1/projects/project-one/jobs/job-one/checklist/history":
			if r.URL.Query().Get("limit") != "1" || r.URL.Query().Get("cursor") != "chosen-cursor" {
				t.Error("history query changed")
			}
			write(w, 200, client.Page[client.ChecklistHistoryEntry]{Items: []client.ChecklistHistoryEntry{{Revision: 3, JobRevision: 2, ActorID: "actor-one", WorkerID: "legacy/worker", Items: progressChecklist().Items, CreatedAt: "2026-10-15T00:00:00Z"}}, Cursor: "next", HasMore: true})
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
		}
	}))
	defer s.Close()
	c := newClient(t, s)
	summary := "  body\n"
	evidence := []string{}
	if _, err := c.UpdateJob(t.Context(), "update-key", "job-one", client.UpdateJobRequest{ExpectedRevision: 2, Progress: &client.ProgressPatch{Summary: &summary, Evidence: &evidence}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.JobUpdates(t.Context(), "job-one", client.PageOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.JobChecklist(t.Context(), "job-one"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReplaceJobChecklist(t.Context(), "empty-plan", "job-one", client.ReplaceChecklistRequest{ExpectedJobRevision: 2, Items: []client.ChecklistItem{}}); err != nil {
		t.Fatal(err)
	}
	if history, err := c.JobChecklistHistory(t.Context(), "job-one", client.PageOptions{Limit: 1, Cursor: "chosen-cursor"}); err != nil || len(history.Items) != 1 || history.Items[0].WorkerID != "legacy/worker" {
		t.Fatalf("retained checklist worker lost: %+v, %v", history, err)
	}
	if calls.Load() != 5 {
		t.Fatal("automatic retry/fanout", calls.Load())
	}
}

func TestJobProgressClientStrictResponsesScopeOrderAndBudgets(t *testing.T) {
	update := progressJSON(t, client.Page[client.Update]{Items: []client.Update{progressUpdate()}})
	checklist := progressJSON(t, progressChecklist())
	history := progressJSON(t, client.Page[client.ChecklistHistoryEntry]{Items: []client.ChecklistHistoryEntry{{Revision: 3, JobRevision: 2, ActorID: "principal-one", WorkerID: "", Items: progressChecklist().Items, CreatedAt: "2026-10-15T00:00:00Z"}}})
	for _, test := range []struct{ name, route, body string }{
		{"update-project", "updates", strings.Replace(update, "project-one", "project-two", 1)},
		{"update-job", "updates", strings.Replace(update, "job-one", "job-two", 1)},
		{"update-null-evidence", "updates", strings.Replace(update, `["proof-one"]`, "null", 1)},
		{"update-missing-worker", "updates", strings.Replace(update, `"worker_id":"",`, "", 1)},
		{"update-null-body", "updates", strings.Replace(update, `"body":"  completed \u003cliteral\u003e\n"`, `"body":null`, 1)},
		{"update-unknown", "updates", strings.Replace(update, `"sequence":8`, `"sequence":8,"extra":1`, 1)},
		{"update-null-items", "updates", `{"items":null,"has_more":false}`},
		{"update-zero-time", "updates", strings.Replace(update, `2026-10-15T00:00:00Z`, `0001-01-01T00:00:00Z`, 1)},
		{"checklist-wrong-job", "checklist", strings.Replace(checklist, "job-one", "job-two", 1)},
		{"checklist-zero-with-items", "checklist", strings.Replace(checklist, `"revision":3`, `"revision":0`, 1)},
		{"checklist-null-items", "checklist", `{"job_id":"job-one","job_revision":2,"revision":0,"items":null}`},
		{"checklist-unknown", "checklist", strings.Replace(checklist, `"done":false`, `"done":false,"extra":1`, 1)},
		{"checklist-missing-false", "checklist", strings.Replace(checklist, `,"done":false`, "", 1)},
		{"checklist-null-false", "checklist", strings.Replace(checklist, `"done":false`, `"done":null`, 1)},
		{"checklist-alias", "checklist", strings.Replace(checklist, `"done":false`, `"Done":false`, 1)},
		{"checklist-duplicate", "checklist", strings.Replace(checklist, `"revision":3`, `"revision":3,"revision":3`, 1)},
		{"checklist-budget", "checklist", strings.Repeat(" ", 128<<10) + checklist},
		{"archive-budget", "updates", strings.Repeat(" ", 4<<20) + update},
		{"history-budget", "history", strings.Repeat(" ", 4<<20) + history},
		{"history-zero", "history", strings.Replace(history, `"revision":3`, `"revision":0`, 1)},
		{"history-unknown", "history", strings.Replace(history, `"actor_id":"principal-one"`, `"actor_id":"principal-one","project_id":"other"`, 1)},
		{"history-missing-false", "history", strings.Replace(history, `,"done":false`, "", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, calls := progressResponseClient(t, test.body)
			var err error
			switch test.route {
			case "updates":
				_, err = c.JobUpdates(t.Context(), "job-one", client.PageOptions{})
			case "checklist":
				_, err = c.JobChecklist(t.Context(), "job-one")
			case "history":
				_, err = c.JobChecklistHistory(t.Context(), "job-one", client.PageOptions{})
			}
			checkError(t, err, "invalid_response")
			if calls.Load() != 1 {
				t.Fatal("invalid response caused automatic followup")
			}
		})
	}
	for _, duplicateID := range []bool{false, true} {
		one, two := progressUpdate(), progressUpdate()
		two.Sequence = 7
		if !duplicateID {
			two.ID = "update-two"
			two.Sequence = 9
		}
		c, _ := progressResponseClient(t, progressJSON(t, client.Page[client.Update]{Items: []client.Update{one, two}}))
		_, err := c.JobUpdates(t.Context(), "job-one", client.PageOptions{})
		checkError(t, err, "invalid_response")
	}
	entry := client.ChecklistHistoryEntry{Revision: 2, JobRevision: 1, ActorID: "actor", Items: []client.ChecklistItem{}, CreatedAt: "2026-10-15T00:00:00Z"}
	c, _ := progressResponseClient(t, progressJSON(t, client.Page[client.ChecklistHistoryEntry]{Items: []client.ChecklistHistoryEntry{entry, entry}}))
	_, err := c.JobChecklistHistory(t.Context(), "job-one", client.PageOptions{})
	checkError(t, err, "invalid_response")
}

func TestJobProgressClientLocalValidationAndExplicitChecklistDecode(t *testing.T) {
	for _, raw := range []string{"null", "{}", `[{"id":"one","text":"task"}]`, `[{"id":"one","text":"task","done":null}]`, `[{"id":"one","text":"task","Done":false}]`, `[{"id":"one","text":"task","done":false,"done":false}]`, `[{"id":"one","text":"task","done":false,"other":1}]`, `[{"id":"one","text":"\ud800","done":false}]`, `[{"id":"é","text":"task","done":false}]`, `[{"id":"one","text":"task","done":false},{"id":"one","text":"again","done":true}]`, strings.Repeat(" ", 256<<10) + "[]"} {
		if _, err := client.DecodeJobChecklistItems([]byte(raw)); err == nil {
			t.Fatalf("malformed checklist accepted: %.80s", raw)
		}
	}
	for _, raw := range []string{"[]", `[{"id":"item_One-2","text":"  task\n","done":false}]`} {
		items, err := client.DecodeJobChecklistItems([]byte(raw))
		if err != nil || items == nil {
			t.Fatal("valid explicit array refused", err)
		}
	}
}

func TestJobProgressClientChecklistAggregateAndEscapedReadBoundaries(t *testing.T) {
	items := make([]client.ChecklistItem, 16)
	for i := range items {
		items[i] = client.ChecklistItem{ID: string(rune('a' + i)), Text: strings.Repeat("&", 1023)}
	}
	request := client.ReplaceChecklistRequest{ExpectedJobRevision: 1, Items: items}
	if err := client.ValidateJobChecklistRequest(request); err != nil {
		t.Fatal("exact16KiB plan refused", err)
	}
	body := progressJSON(t, client.Checklist{JobID: "job-one", JobRevision: 1, Revision: math.MaxInt64, Items: items})
	if len(body) < 90<<10 || len(body) >= 128<<10 {
		t.Fatal("escaped fixture does not exercise the current response bound")
	}
	c, _ := progressResponseClient(t, body)
	got, err := c.JobChecklist(t.Context(), "job-one")
	if err != nil || got.Revision != math.MaxInt64 || !reflect.DeepEqual(got.Items, items) {
		t.Fatal("bounded escaped plan was truncated or writable guard applied to read", err)
	}
	items[0].Text += "&"
	if client.ValidateJobChecklistRequest(request) == nil {
		t.Fatal("one-byte aggregate overflow accepted")
	}
	many := make([]client.ChecklistItem, 101)
	for i := range many {
		many[i] = client.ChecklistItem{ID: string(rune('a'+i/26)) + string(rune('a'+i%26)), Text: "task"}
	}
	request.Items = many[:100]
	if err := client.ValidateJobChecklistRequest(request); err != nil {
		t.Fatal("100 distinct items refused", err)
	}
	request.Items = many
	if client.ValidateJobChecklistRequest(request) == nil {
		t.Fatal("101 item plan accepted")
	}
}

func TestJobReadOpenFilterStillRejectsCompletedRows(t *testing.T) {
	for _, status := range []string{"blocked", "completed"} {
		t.Run(status, func(t *testing.T) {
			body := progressJSON(t, client.Page[client.JobSummary]{Items: []client.JobSummary{{ID: "job-one", Title: "Job", Status: status, Revision: 1}}})
			c, calls := progressResponseClient(t, body)
			result, err := c.Jobs(t.Context(), client.PageOptions{}, client.JobFilter{Status: "open"})
			if calls.Load() != 1 {
				t.Fatalf("open filter did not reach service once: %d", calls.Load())
			}
			if status == "completed" {
				checkError(t, err, "invalid_response")
				result, err = c.Jobs(t.Context(), client.PageOptions{}, client.JobFilter{Status: "completed"})
				if calls.Load() != 2 {
					t.Fatalf("completed control did not reach service: %d", calls.Load())
				}
			}
			if err != nil || len(result.Items) != 1 || result.Items[0].Status != status {
				t.Fatalf("valid row rejected for matching filter: status=%s rows=%d err=%v", status, len(result.Items), err)
			}
		})
	}
}

func TestJobProgressClientInvalidUpdateReceiptRetainsUncertainty(t *testing.T) {
	for _, body := range []string{
		`{"id":"job-one","revision":0,"outcome":"updated"}`,
		`{"id":"job-two","revision":3,"outcome":"updated"}`,
		`{"id":"job-one","revision":2,"outcome":"updated"}`,
		`{"id":"job-one","revision":3,"outcome":"updated","body":"unrequested"}`,
	} {
		var writes atomic.Int64
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/instance" {
				handshake(w)
				return
			}
			writes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, body)
		}))
		c := newClient(t, s)
		summary := "literal update"
		_, err := c.UpdateJob(t.Context(), "retain-key", "job-one", client.UpdateJobRequest{ExpectedRevision: 2, Progress: &client.ProgressPatch{Summary: &summary}})
		var unknown *client.Error
		if !errors.As(err, &unknown) || !unknown.OutcomeUnknown || writes.Load() != 1 {
			t.Fatal("invalid successful job update receipt was treated as known refusal or retried", err)
		}
		c.Close()
		s.Close()
	}
}

func TestJobProgressClientDispatchedReceiptAndCancellationAreUnknown(t *testing.T) {
	for _, body := range []string{`{"id":"job-two","revision":1,"job_revision":2,"outcome":"updated"}`, `{"id":"job-one","revision":0,"job_revision":2,"outcome":"updated"}`, `{"id":"job-one","revision":1,"job_revision":2,"outcome":"created"}`, `{"id":"job-one","revision":1,"job_revision":2,"outcome":"updated","extra":1}`} {
		c, calls := progressResponseClient(t, body)
		_, err := c.ReplaceJobChecklist(t.Context(), "explicit-key", "job-one", client.ReplaceChecklistRequest{ExpectedJobRevision: 2, Items: []client.ChecklistItem{}})
		var failure *client.Error
		if !errors.As(err, &failure) || !failure.OutcomeUnknown || calls.Load() != 1 {
			t.Fatal("dispatched invalid receipt not unknown", err)
		}
	}
	started, release := make(chan struct{}), make(chan struct{})
	var writes atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		writes.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-release
	}))
	defer s.Close()
	defer close(release)
	c := newClient(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		summary := "current observation"
		_, err := c.UpdateJob(ctx, "cancel-key", "job-one", client.UpdateJobRequest{ExpectedRevision: 1, Progress: &client.ProgressPatch{Summary: &summary}})
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("update did not dispatch")
	}
	cancel()
	select {
	case err := <-done:
		var failure *client.Error
		if !errors.As(err, &failure) || failure.Code != "canceled" || !failure.OutcomeUnknown || writes.Load() != 1 {
			t.Fatal(err, writes.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation was not prompt")
	}
}
