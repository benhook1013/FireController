package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

func TestUnifiedJobClientNilBlockerSliceClearsAndOmissionPreserves(t *testing.T) {
	f := newMutationFixture(t)
	s := httptest.NewServer(f.handler)
	defer s.Close()
	c := f.newClient(t, f.admin, f.sender, s.URL)
	job, err := c.CreateJob(t.Context(), "subject", client.CreateJobRequest{Title: "Subject"})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := c.Job(t.Context(), job.ID)
	if err != nil || empty.Progress.Evidence == nil || empty.Checklist.Remaining == nil || empty.Notes.Items == nil || empty.BlockedBy == nil {
		t.Fatal("fresh native job omitted an empty context collection", empty, err)
	}
	blocker, err := c.CreateJob(t.Context(), "blocker", client.CreateJobRequest{Title: "Blocker"})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{blocker.ID}
	bound, err := c.UpdateJob(t.Context(), "set", job.ID, client.UpdateJobRequest{ExpectedRevision: 1, BlockedBy: &ids})
	if err != nil {
		t.Fatal(err)
	}
	title := "Changed subject"
	renamed, err := c.UpdateJob(t.Context(), "rename", job.ID, client.UpdateJobRequest{ExpectedRevision: bound.Revision, Title: &title})
	if err != nil {
		t.Fatal(err)
	}
	current, err := c.Job(t.Context(), job.ID)
	if err != nil || current.Title != title || !reflect.DeepEqual(current.BlockedBy, ids) {
		t.Fatal("omission did not preserve blocker", current.BlockedBy, err)
	}
	var clear []string
	done, err := c.UpdateJob(t.Context(), "clear", job.ID, client.UpdateJobRequest{ExpectedRevision: renamed.Revision, BlockedBy: &clear})
	if err != nil || done.Revision != renamed.Revision+1 || clear != nil {
		t.Fatal("nil slice did not clear without modifying caller", done, err)
	}
	current, err = c.Job(t.Context(), job.ID)
	if err != nil || current.BlockedBy == nil || len(current.BlockedBy) != 0 {
		t.Fatal("expected empty blocker array", current.BlockedBy, err)
	}
}

func TestUnifiedJobClientSnapshotPartialProgressNoopAndReplay(t *testing.T) {
	f := newMutationFixture(t)
	s := httptest.NewServer(f.handler)
	defer s.Close()
	c := f.newClient(t, f.admin, f.sender, s.URL)
	job, err := c.CreateJob(t.Context(), "state-job", client.CreateJobRequest{Title: "Standing job", Brief: "Private instructions", WorkerID: f.sender})
	if err != nil {
		t.Fatal(err)
	}
	other, err := c.CreateJob(t.Context(), "other-job", client.CreateJobRequest{Title: "Other", WorkerID: f.sender})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		_, err = c.CreateNote(t.Context(), "note-key-"+string(rune('a'+i)), client.CreateNoteRequest{WorkerID: f.recipient, JobID: job.ID, Kind: "reminder", Body: "Exact job pending"})
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = c.CreateNote(t.Context(), "unrelated-note", client.CreateNoteRequest{WorkerID: f.sender, JobID: other.ID, Kind: "reminder", Body: "Must stay out"})
	if err != nil {
		t.Fatal(err)
	}
	plan := []client.ChecklistItem{{ID: "one", Text: "Remaining"}, {ID: "two", Text: "Finished", Done: true}}
	if _, err = c.ReplaceJobChecklist(t.Context(), "checklist", job.ID, client.ReplaceChecklistRequest{ExpectedJobRevision: 1, Items: plan}); err != nil {
		t.Fatal(err)
	}
	summary, next, blocker := "<literal>\n"+strings.Repeat("雪", 100), "Next", "Blocked"
	evidence := []string{"proof:one"}
	patch := client.UpdateJobRequest{ExpectedRevision: 1, Progress: &client.ProgressPatch{Summary: &summary, Next: &next, Blocker: &blocker, Evidence: &evidence}}
	first, err := c.UpdateJob(t.Context(), "once", job.ID, patch)
	if err != nil || first.Revision != 2 {
		t.Fatal(first, err)
	}
	if replay, err := c.UpdateJob(t.Context(), "once", job.ID, patch); err != nil || replay != first {
		t.Fatal("exact replay changed", err)
	}
	before := f.eventCount(t)
	current, err := c.Job(t.Context(), job.ID)
	if err != nil || current.Revision != 2 || current.Progress.Summary != summary || current.Brief != "Private instructions" || len(current.Notes.Items) != 5 || !current.Notes.HasMore || len(current.Checklist.Remaining) != 1 || current.Checklist.Completed != 1 || current.Checklist.Total != 2 {
		t.Fatal("snapshot incomplete", err)
	}
	if f.eventCount(t) != before {
		t.Fatal("read mutated events")
	}
	notes, err := c.Notes(t.Context(), client.PageOptions{Limit: 5, Cursor: current.Notes.Cursor}, client.NoteFilter{JobID: job.ID, Status: "pending"})
	if err != nil || len(notes.Items) != 1 || notes.HasMore {
		t.Fatal("exact-job cursor incompatible", err)
	}
	empty := ""
	clear := []string{}
	second, err := c.UpdateJob(t.Context(), "clear", job.ID, client.UpdateJobRequest{ExpectedRevision: 2, Progress: &client.ProgressPatch{Summary: &empty, Evidence: &clear}})
	if err != nil || second.Revision != 3 {
		t.Fatal(second, err)
	}
	current, err = c.Job(t.Context(), job.ID)
	if err != nil || current.Progress.Summary != "" || current.Progress.Next != "Next" || current.Progress.Blocker != "Blocked" || len(current.Progress.Evidence) != 0 {
		t.Fatal("partial replacement changed omitted fields", err)
	}
	before = f.eventCount(t)
	noop, err := c.UpdateJob(t.Context(), "noop", job.ID, client.UpdateJobRequest{ExpectedRevision: 3, Progress: &client.ProgressPatch{Summary: &empty}})
	if err != nil || noop.Revision != 3 || noop.Outcome != "unchanged" || f.eventCount(t) != before {
		t.Fatal("noop effects", err)
	}
	replay, err := c.UpdateJob(t.Context(), "once", job.ID, patch)
	if err != nil || replay != first {
		t.Fatal("original receipt rewritten", err)
	}
	page, err := c.JobProgressHistory(t.Context(), job.ID, client.PageOptions{Limit: 1})
	if err != nil || len(page.Items) != 1 || !page.HasMore || page.Items[0].JobRevision != 3 {
		t.Fatal("one archive page", err)
	}
	page, err = c.JobProgressHistory(t.Context(), job.ID, client.PageOptions{Limit: 1, Cursor: page.Cursor})
	if err != nil || len(page.Items) != 1 || page.Items[0].Progress.Summary != summary {
		t.Fatal("history overwritten", err)
	}
	list, err := c.Jobs(t.Context(), client.PageOptions{}, client.JobFilter{})
	if err != nil || len(list.Items) != 2 {
		t.Fatal("compact list", err)
	}
	_, err = c.UpdateJob(t.Context(), "stale", job.ID, patch)
	checkError(t, err, "revision_conflict")
	if f.providerCalls.Load() != 1 {
		t.Fatal("job calls used provider")
	}
}
func validCurrentJob() client.Job {
	return client.Job{ID: "job-one", ProjectID: "project-one", Title: "Job", Brief: "Full brief", Status: "active", Revision: 1, CreatedAt: "2026-10-21T00:00:00Z", UpdatedAt: "2026-10-20T00:00:00Z", Progress: client.Progress{Evidence: []string{}}, Checklist: client.JobChecklistSummary{Remaining: []client.ChecklistItem{}}, Notes: client.Page[client.NoteSummary]{Items: []client.NoteSummary{}}}
}
func TestUnifiedJobClientStrictResponsesAndReadOnlyArchive(t *testing.T) {
	good := validCurrentJob()
	encoded := progressJSON(t, good)
	cases := []string{strings.Replace(encoded, `"summary":""`, `"summary":null`, 1), strings.Replace(encoded, `"evidence":[]`, `"evidence":null`, 1), strings.Replace(encoded, `"completed":0,`, "", 1), strings.Replace(encoded, `"has_more":false`, `"has_more":null`, 1), strings.Replace(encoded, `"has_more":false`, `"has_more":false,"inbox":[]`, 1), strings.Replace(encoded, `"project_id":"project-one"`, `"project_id":"other"`, 1), strings.Replace(encoded, `"updated_at":"2026-10-20T00:00:00Z"`, `"updated_at":"malformed"`, 1), strings.Replace(encoded, `"total":0`, `"total":1`, 1), strings.Replace(encoded, `"notes":`, `"notes":null,"notes":`, 1)}
	for i, body := range cases {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			c, n := progressResponseClient(t, body)
			_, err := c.Job(t.Context(), "job-one")
			checkError(t, err, "invalid_response")
			if n.Load() != 1 {
				t.Fatal("read fanout")
			}
		})
	}
	c, n := progressResponseClient(t, encoded)
	got, err := c.Job(t.Context(), "job-one")
	if err != nil || !reflect.DeepEqual(got, good) || n.Load() != 1 {
		t.Fatal("valid literal/current backward clock refused", err)
	}
	// Legacy history may omit progress, but current reads cannot.
	legacy := client.JobState{ID: good.ID, ProjectID: good.ProjectID, Title: good.Title, Brief: good.Brief, Status: good.Status, Revision: 1, CreatedAt: good.CreatedAt, UpdatedAt: good.UpdatedAt}
	c, _ = progressResponseClient(t, progressJSON(t, client.Page[client.JobHistoryEntry]{Items: []client.JobHistoryEntry{{Revision: 1, ActorID: "actor-one", State: legacy, CreatedAt: good.UpdatedAt}}}))
	if _, err = c.JobHistory(t.Context(), "job-one", client.PageOptions{}); err != nil {
		t.Fatal("legacy archive absence refused", err)
	}
	missing := strings.Replace(encoded, `"progress":{"summary":"","next":"","blocker":"","evidence":[]},`, "", 1)
	c, _ = progressResponseClient(t, missing)
	_, err = c.Job(t.Context(), "job-one")
	checkError(t, err, "invalid_response")
}
func TestUnifiedJobClientChecklistCountBounds(t *testing.T) {
	good := validCurrentJob()
	good.Checklist.Revision = 1
	good.Checklist.Completed = 100
	good.Checklist.Total = 100
	c, _ := progressResponseClient(t, progressJSON(t, good))
	if got, err := c.Job(t.Context(), good.ID); err != nil || !reflect.DeepEqual(got, good) {
		t.Fatal("maximum valid checklist refused", err)
	}

	for _, check := range []client.JobChecklistSummary{
		{Revision: 1, Completed: 101, Total: 100, Remaining: []client.ChecklistItem{}},
		{Revision: 1, Completed: 0, Total: -1, Remaining: []client.ChecklistItem{}},
	} {
		bad := good
		bad.Checklist = check
		c, _ := progressResponseClient(t, progressJSON(t, bad))
		_, err := c.Job(t.Context(), bad.ID)
		checkError(t, err, "invalid_response")
	}
}

func TestUnifiedJobClientLocalPatchAndCancellation(t *testing.T) {
	cases := []string{`{"expected_revision":1}`, `{"expected_revision":0,"brief":"x"}`, `{"expected_revision":1,"progress":{}}`, `{"expected_revision":1,"progress":null}`, `{"expected_revision":1,"progress":{"summary":null}}`, `{"expected_revision":1,"progress":{"evidence":[null]}}`, `{"expected_revision":1,"progress":{"summary":"one","summary":"two"}}`, `{"expected_revision":1,"progress":{"summary":"bad\ud800"}}`, `{"expected_revision":1,"progress":{"unexpected":"x"}}`, `{"expected_revision":1,"worker_id":null}`}
	for _, raw := range cases {
		if _, err := client.DecodeJobPatch([]byte(raw)); err == nil {
			t.Fatal("invalid patch accepted")
		}
	}
	max := strings.Repeat("&", 8<<10)
	next := strings.Repeat("x", 8<<10)
	valid := client.UpdateJobRequest{ExpectedRevision: 1, Progress: &client.ProgressPatch{Summary: &max, Next: &next}}
	if client.ValidateJobPatch(valid) != nil {
		t.Fatal("exact aggregate refused")
	}
	blocker := "x"
	valid.Progress.Blocker = &blocker
	if client.ValidateJobPatch(valid) == nil {
		t.Fatal("aggregate overflow accepted")
	}
	valid.Progress.Blocker = nil
	valid.Progress.Next = nil
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (&client.Client{}).UpdateJob(canceled, "key", "job-one", client.UpdateJobRequest{ExpectedRevision: 0, Progress: valid.Progress})
	checkError(t, err, "invalid_revision")
	// Prove cancellation after the request enters the real HTTP handler.
	dispatched := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		close(dispatched)
		<-r.Context().Done()
	}))
	defer s.Close()
	c := newClient(t, s)
	guard, guardCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer guardCancel()
	ctx, stop := context.WithCancel(guard)
	defer stop()
	done := make(chan error, 1)
	go func() { _, err := c.Job(ctx, "job-one"); done <- err }()
	select {
	case <-dispatched:
		stop()
	case err := <-done:
		t.Fatal("read ended before dispatch", err)
	case <-guard.Done():
		t.Fatal("handler did not receive the read")
	}
	select {
	case err = <-done:
	case <-guard.Done():
		t.Fatal("in-flight read did not stop")
	}
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Code != "canceled" || ce.OutcomeUnknown {
		t.Fatal("read cancellation became uncertain", err)
	}
}
func TestUnifiedJobClientInvalidReceiptIsUnknown(t *testing.T) {
	c, n := progressResponseClient(t, `{"id":"job-one","revision":9,"outcome":"updated"}`)
	text := "progress"
	_, err := c.UpdateJob(t.Context(), "key", "job-one", client.UpdateJobRequest{ExpectedRevision: 1, Progress: &client.ProgressPatch{Summary: &text}})
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Code != "invalid_response" || !ce.OutcomeUnknown || n.Load() != 1 {
		t.Fatal("invalid dispatched receipt not unknown", err)
	}
}

func TestJobPartialProgressChecksMergedBudgetAtomically(t *testing.T) {
	f := newMutationFixture(t)
	s := httptest.NewServer(f.handler)
	defer s.Close()
	c := f.newClient(t, f.admin, f.sender, s.URL)
	job, err := c.CreateJob(t.Context(), "budget-job", client.CreateJobRequest{Title: "Progress budget"})
	if err != nil {
		t.Fatal(err)
	}
	summary, blocker, next := strings.Repeat("s", 8<<10), strings.Repeat("b", 4<<10), strings.Repeat("n", 8<<10)
	_, err = c.UpdateJob(t.Context(), "budget-base", job.ID, client.UpdateJobRequest{ExpectedRevision: 1, Progress: &client.ProgressPatch{Summary: &summary, Blocker: &blocker}})
	if err != nil {
		t.Fatal(err)
	}
	beforeEvents := f.eventCount(t)
	beforeHistory, err := c.JobProgressHistory(t.Context(), job.ID, client.PageOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.UpdateJob(t.Context(), "budget-over", job.ID, client.UpdateJobRequest{ExpectedRevision: 2, Progress: &client.ProgressPatch{Next: &next}})
	checkError(t, err, "validation_failed")
	current, err := c.Job(t.Context(), job.ID)
	if err != nil || current.Revision != 2 || current.Progress.Summary != summary || current.Progress.Blocker != blocker || current.Progress.Next != "" {
		t.Fatal("rejected update changed current job", err)
	}
	history, err := c.JobProgressHistory(t.Context(), job.ID, client.PageOptions{})
	if err != nil || !reflect.DeepEqual(history, beforeHistory) || f.eventCount(t) != beforeEvents {
		t.Fatal("rejected update changed history or events", err)
	}
	clear := ""
	good, err := c.UpdateJob(t.Context(), "budget-corrected", job.ID, client.UpdateJobRequest{ExpectedRevision: 2, Progress: &client.ProgressPatch{Next: &next, Blocker: &clear}})
	if err != nil || good.Revision != 3 {
		t.Fatal("corrected boundary update refused", good, err)
	}
	current, err = c.Job(t.Context(), job.ID)
	if err != nil || current.Progress.Summary != summary || current.Progress.Next != next || current.Progress.Blocker != "" {
		t.Fatal("corrected update changed omitted progress", err)
	}
}

func TestUnifiedJobClientUpdateRecoversLostCommittedResponse(t *testing.T) {
	f := newMutationFixture(t)
	var requests atomic.Int64
	committed := make(chan client.JobReceipt, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			f.handler.ServeHTTP(w, r)
			return
		}
		if requests.Add(1) != 1 {
			f.handler.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, r)
		var original client.JobReceipt
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &original) != nil {
			t.Error("first mutation did not commit with a receipt")
		}
		committed <- original
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error("could not discard the committed response")
			return
		}
		_ = conn.Close()
	}))
	defer s.Close()
	c := f.newClient(t, f.admin, f.sender, s.URL)
	job, err := c.CreateJob(t.Context(), "job-for-lost-response", client.CreateJobRequest{Title: "Job"})
	if err != nil {
		t.Fatal(err)
	}
	before := f.eventCount(t)
	brief, summary := "new brief", "new summary"
	patch := client.UpdateJobRequest{ExpectedRevision: job.Revision, Brief: &brief, Progress: &client.ProgressPatch{Summary: &summary}}
	_, err = c.UpdateJob(t.Context(), "same-update-key", job.ID, patch)
	var failure *client.Error
	if !errors.As(err, &failure) || failure.Code != "connection_failed" || !failure.OutcomeUnknown || requests.Load() != 1 {
		t.Fatal("lost response must be uncertain and must not retry", err, requests.Load())
	}
	first := <-committed
	if first.ID != job.ID || first.Revision != job.Revision+1 || first.Outcome != "updated" || f.eventCount(t) != before+1 {
		t.Fatal("expected one committed change", first)
	}
	recovered, err := c.UpdateJob(t.Context(), "same-update-key", job.ID, patch)
	if err != nil || recovered != first || requests.Load() != 2 || f.eventCount(t) != before+1 {
		t.Fatal("original-key retry did not recover the unchanged receipt", recovered, err)
	}
	got, err := c.Job(t.Context(), job.ID)
	history, historyErr := c.JobProgressHistory(t.Context(), job.ID, client.PageOptions{})
	if err != nil || historyErr != nil || got.Revision != first.Revision || got.Brief != brief || got.Progress.Summary != summary ||
		len(history.Items) != 1 || history.Items[0].JobRevision != first.Revision {
		t.Fatal("job progress was not applied exactly once", got.Revision, len(history.Items), err, historyErr)
	}
}

func TestUnifiedJobClientDispatchedMutationCancellationIsUnknown(t *testing.T) {
	text := "more progress"
	for _, tc := range []struct {
		name, method, path string
		mutate             func(context.Context, *client.Client) error
	}{
		{"update", http.MethodPatch, "/api/v1/projects/project-one/jobs/job-one", func(ctx context.Context, c *client.Client) error {
			_, err := c.UpdateJob(ctx, "original-key", "job-one", client.UpdateJobRequest{ExpectedRevision: 1, Progress: &client.ProgressPatch{Summary: &text}})
			return err
		}},
		{"replace checklist", http.MethodPut, "/api/v1/projects/project-one/jobs/job-one/checklist", func(ctx context.Context, c *client.Client) error {
			_, err := c.ReplaceJobChecklist(ctx, "original-key", "job-one", client.ReplaceChecklistRequest{ExpectedJobRevision: 1, Items: []client.ChecklistItem{{ID: "item", Text: text}}})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int64
			dispatched := make(chan struct{}, 1)
			handlerDone := make(chan struct{})
			release := make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/instance" {
					handshake(w)
					return
				}
				if writes.Add(1) != 1 {
					t.Error("client retried an uncertain write")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer close(handlerDone)
				if r.Method != tc.method || r.URL.Path != tc.path || r.Header.Get("Idempotency-Key") != "original-key" {
					t.Error("mutation lost its exact request identity")
				}
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error("mutation body was not dispatched")
				}
				dispatched <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer s.Close()
			defer close(release)
			c := newClient(t, s)
			guard, cancelGuard := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancelGuard()
			ctx, cancel := context.WithCancel(guard)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- tc.mutate(ctx, c) }()
			select {
			case <-dispatched:
				cancel()
			case err := <-result:
				t.Fatal("operation ended before dispatch", err)
			case <-guard.Done():
				t.Fatal("operation did not reach the handler")
			}
			select {
			case err := <-result:
				var failure *client.Error
				if !errors.As(err, &failure) || failure.Code != "canceled" || !failure.OutcomeUnknown || writes.Load() != 1 {
					t.Fatal("canceled dispatched write must be uncertain", err, writes.Load())
				}
			case <-guard.Done():
				t.Fatal("canceled mutation did not return")
			}
			select {
			case <-handlerDone:
			case <-guard.Done():
				t.Fatal("canceled handler did not terminate")
			}
		})
	}
}

func TestUnifiedJobClientMalformedChecklistReceiptIsUnknown(t *testing.T) {
	c, calls := progressResponseClient(t, `{"id":"job-one","revision":1,"job_revision":1,"outcome":"unexpected"}`)
	_, err := c.ReplaceJobChecklist(t.Context(), "key", "job-one", client.ReplaceChecklistRequest{ExpectedJobRevision: 1, Items: []client.ChecklistItem{}})
	var failure *client.Error
	if !errors.As(err, &failure) || failure.Code != "invalid_response" || !failure.OutcomeUnknown || calls.Load() != 1 {
		t.Fatal("malformed dispatched checklist receipt must be uncertain", err, calls.Load())
	}
}
