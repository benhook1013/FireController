package client_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/inbox"
)

func TestJobReadClientOneSnapshotAndExplicitContinuation(t *testing.T) {
	f := newMutationFixture(t)
	var calls atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/instance" {
			calls.Add(1)
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer service.Close()
	c := f.newClient(t, f.admin, f.sender, service.URL)
	job, err := c.CreateJob(t.Context(), "context-job", client.CreateJobRequest{Title: "Selected other worker job", Brief: "Original brief", WorkerID: f.recipient})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.JobContext(t.Context(), job.ID, 0)
	checkError(t, err, "not_found")
	before, start := f.eventCount(t), calls.Load()
	empty, err := c.Job(t.Context(), job.ID)
	if err != nil || empty.WorkerID != f.recipient || empty.Progress == nil || empty.Checklist == nil || empty.Checklist.Remaining == nil ||
		empty.Notes == nil || empty.Notes.Items == nil || len(empty.Notes.Items) != 0 || calls.Load() != start+1 || f.eventCount(t) != before {
		t.Fatal("empty current-job read", empty, err, calls.Load()-start)
	}
	brief := strings.Repeat("<", 32<<10)
	if _, err = c.EditJob(t.Context(), "context-brief", job.ID, client.EditJobRequest{ExpectedRevision: 1, Brief: &brief}); err != nil {
		t.Fatal(err)
	}
	if _, err = c.ReplaceJobChecklist(t.Context(), "context-checklist", job.ID, client.ReplaceChecklistRequest{ExpectedJobRevision: 2, Items: []client.ChecklistItem{{ID: "step", Text: "Current checklist"}, {ID: "done", Text: "Finished", Done: true}}}); err != nil {
		t.Fatal(err)
	}
	remainingNotes := make(map[string]bool, 6)
	for i := 0; i < 6; i++ {
		receipt, err := c.CreateNote(t.Context(), fmt.Sprint("context-note-", i), client.CreateNoteRequest{JobID: job.ID, Kind: "source", Body: strings.Repeat("\u754c", 100)})
		if err != nil {
			t.Fatal(err)
		}
		if remainingNotes[receipt.ID] {
			t.Fatal("note creation returned a duplicate ID", receipt.ID)
		}
		remainingNotes[receipt.ID] = true
	}
	if _, err = c.CreateNote(t.Context(), "context-unrelated", client.CreateNoteRequest{WorkerID: f.sender, Kind: "reminder", Body: "not an exact-job preview"}); err != nil {
		t.Fatal(err)
	}

	before, start = f.eventCount(t), calls.Load()
	got, err := c.Job(t.Context(), job.ID)
	if err != nil || got.Brief != brief || got.Revision != 2 || got.WorkerID != f.recipient || got.Checklist == nil || got.Checklist.Revision != 1 ||
		got.Checklist.Completed != 1 || len(got.Checklist.Remaining) != 1 || got.Checklist.Remaining[0].ID != "step" ||
		got.Notes == nil || len(got.Notes.Items) != 5 || !got.Notes.HasMore || calls.Load() != start+1 || f.eventCount(t) != before {
		t.Fatal("current-job read lost exact scope/bounds or fanned out", err, calls.Load()-start)
	}
	for _, n := range got.Notes.Items {
		if n.JobID != job.ID || !n.BodyTruncated || !remainingNotes[n.ID] {
			t.Fatal("preview crossed job, exposed full note or repeated a note", n)
		}
		delete(remainingNotes, n.ID)
	}
	notes, err := c.Notes(t.Context(), client.PageOptions{Limit: 1, Cursor: got.Notes.Cursor}, client.NoteFilter{JobID: job.ID, Status: "pending"})
	if err != nil || len(notes.Items) != 1 || notes.HasMore || len(remainingNotes) != 1 || !remainingNotes[notes.Items[0].ID] {
		t.Fatal("explicit notes continuation did not return exactly the remaining created note", notes, remainingNotes, err)
	}

	other := f.newClient(t, f.admin, f.recipient, service.URL)
	first, err := other.SendMessage(t.Context(), "context-message1", client.SendMessageRequest{RecipientWorkerID: f.sender, Body: "Seen but still unhandled"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.MarkSeen(t.Context(), "context-seen", first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = other.SendMessage(t.Context(), "context-message2", client.SendMessageRequest{RecipientWorkerID: f.sender, Body: "second pending"}); err != nil {
		t.Fatal(err)
	}
	inbox, err := c.InboxSnapshot(t.Context(), client.PageOptions{Limit: 1}, client.InboxFilter{Unacknowledged: true})
	if err != nil || len(inbox.Inbox.Items) != 1 || !inbox.Inbox.HasMore {
		t.Fatal("independent inbox snapshot", inbox, err)
	}
	older, err := c.Inbox(t.Context(), client.PageOptions{Limit: 1, Cursor: inbox.Inbox.Cursor}, client.InboxFilter{Unacknowledged: true})
	if err != nil || len(older.Items) != 1 || older.HasMore || older.Items[0].ID == inbox.Inbox.Items[0].ID {
		t.Fatal("independent inbox continuation", older, err)
	}
	for _, message := range []client.InboxItem{inbox.Inbox.Items[0], older.Items[0]} {
		if message.Seen != (message.ID == first.ID) || message.Acknowledged {
			t.Fatal("independent inbox changed seen/acknowledged state", message)
		}
	}
	sent, err := other.SendMessage(t.Context(), "context-after-watermark", client.SendMessageRequest{RecipientWorkerID: f.sender, Body: "after snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := c.MessageEvents(t.Context(), inbox.EventCursor, 20, 0)
	if err != nil || len(events.Items) != 1 || events.Items[0].ResourceID != sent.ID {
		t.Fatal("inbox event handoff", events, err)
	}
	if f.providerCalls.Load() != 1 {
		t.Fatal("reads used provider")
	}
}

func TestJobReadsPreserveRetainedWorkerOwnersWithoutBroadeningSelectors(t *testing.T) {
	const jobID = "job-one"
	job := emptyJobContextResponse().Job
	job.ID = jobID
	var owner atomic.Pointer[string]
	var expectOpen atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/instance":
			write(w, 200, map[string]any{"instance_id": "instance-one"})
		case "/api/v1/projects/project-one/jobs":
			wantStatus, wantWorker := "", ""
			if expectOpen.Load() {
				wantStatus, wantWorker = "open", *owner.Load()
			}
			query := r.URL.Query()
			if query.Get("status") != wantStatus || query.Get("worker_id") != wantWorker {
				t.Error("open owner filter was not transmitted exactly")
			}
			write(w, 200, client.Page[client.JobSummary]{Items: []client.JobSummary{{ID: job.ID, Title: job.Title, Status: job.Status, Revision: job.Revision, WorkerID: *owner.Load()}}})
		case "/api/v1/projects/project-one/jobs/" + jobID:
			value := job
			value.WorkerID = *owner.Load()
			write(w, 200, value)
		case "/api/v1/projects/project-one/jobs/" + jobID + "/history":
			value := job
			value.WorkerID = *owner.Load()
			write(w, 200, client.Page[client.JobHistoryEntry]{Items: []client.JobHistoryEntry{{Revision: job.Revision, ActorID: "principal-one", CreatedAt: job.CreatedAt, State: value}}})
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	c := newClient(t, server)
	for _, retained := range []string{" owner ", "ops %/ west", strings.Repeat("b", 129), strings.Repeat("c", 3400)} {
		owner.Store(&retained)
		expectOpen.Store(false)
		items, err := c.Jobs(t.Context(), client.PageOptions{}, client.JobFilter{})
		if err != nil || len(items.Items) != 1 || items.Items[0].WorkerID != retained {
			t.Fatal(items, err)
		}
		got, err := c.Job(t.Context(), jobID)
		if err != nil || got.WorkerID != retained {
			t.Fatal(got, err)
		}
		history, err := c.JobHistory(t.Context(), jobID, client.PageOptions{})
		if err != nil || len(history.Items) != 1 || history.Items[0].State.WorkerID != retained {
			t.Fatal(history, err)
		}
		expectOpen.Store(true)
		matching, err := c.Jobs(t.Context(), client.PageOptions{}, client.JobFilter{WorkerID: retained, Status: "open"})
		if err != nil || len(matching.Items) != 1 || matching.Items[0].WorkerID != retained {
			t.Fatal("exact open owner filter", matching, err)
		}
		_, err = c.Jobs(t.Context(), client.PageOptions{}, client.JobFilter{WorkerID: retained})
		checkError(t, err, "validation_failed")
	}
	// JSON escaping makes this short ID too large for a retained assignment event.
	owner.Store(ptr(strings.Repeat("<", 700)))
	_, err := c.Job(t.Context(), jobID)
	checkError(t, err, "invalid_response")
}

func TestJobContextClientRetainedInboxTimestamp(t *testing.T) {
	const retained = "0001-01-01T00:00:00.0000000001Z"
	f := newMutationFixture(t)
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		item := inbox.PreparedMessage{SourceKey: "historical", SenderWorkerID: f.sender, RecipientWorkerID: f.recipient, Body: "Original pending message", CreatedAt: retained}
		return inbox.InsertPreparedMessage(ctx, tx, f.project, "historical-message", "historical-conversation", "", item)
	}); err != nil {
		t.Fatal(err)
	}
	var corrupt atomic.Int32
	var legacy atomic.Pointer[client.JobContextResult]
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/context") {
			f.handler.ServeHTTP(w, r)
			return
		}
		reply := *legacy.Load()
		reply.Inbox.Items = append([]client.InboxItem{}, reply.Inbox.Items...)
		checkpoint := *reply.Checkpoint
		reply.Checkpoint = &checkpoint
		switch corrupt.Load() {
		case 1:
			reply.Inbox.Items[0].CreatedAt = "0001-01-01T00:00:00.0000000000Z"
		case 2:
			reply.Inbox.Items[0].CreatedAt = "not-a-timestamp"
		case 3:
			reply.Job.CreatedAt = retained
		case 4:
			reply.Checkpoint.CreatedAt = retained
		}
		write(w, 200, reply)
	}))
	defer service.Close()
	c := f.newClient(t, f.admin, f.recipient, service.URL)
	snapshot, err := c.InboxSnapshot(t.Context(), client.PageOptions{Limit: 1}, client.InboxFilter{Unacknowledged: true})
	if err != nil || len(snapshot.Inbox.Items) != 1 || snapshot.Inbox.Items[0].CreatedAt != retained {
		t.Fatal("native standalone inbox lost retained precision", snapshot, err)
	}
	old := emptyJobContextResponse()
	old.ProjectID, old.WorkerID = f.project, f.recipient
	old.Job.ProjectID, old.Job.WorkerID = f.project, f.sender
	old.Primary.WorkerID, old.Pause.WorkerID = f.recipient, f.recipient
	old.Checkpoint = &client.Checkpoint{ID: "archived-checkpoint", ProjectID: f.project, JobID: old.Job.ID, JobRevision: 1, Sequence: 1, ActorID: "legacy-principal", WorkerID: f.sender, Done: "Original", Next: "Continue", Evidence: []string{}, CreatedAt: old.Job.CreatedAt}
	old.Inbox, old.EventCursor = snapshot.Inbox, snapshot.EventCursor
	old.Complete, old.Omitted = false, []string{"message_bodies"}
	legacy.Store(&old)
	got, err := c.JobContext(t.Context(), old.Job.ID, 1)
	if err != nil || len(got.Inbox.Items) != 1 || got.Inbox.Items[0].CreatedAt != retained {
		t.Fatal("legacy client lost retained precision", got, err)
	}
	for i, name := range []string{"actual zero inbox", "malformed inbox", "zero job instant", "zero checkpoint instant"} {
		t.Run(name, func(t *testing.T) {
			corrupt.Store(int32(i + 1))
			_, err := c.JobContext(t.Context(), old.Job.ID, 1)
			checkError(t, err, "invalid_response")
		})
	}
}

func emptyJobContextResponse() client.JobContextResult {
	return client.JobContextResult{ProjectID: "project-one", WorkerID: "worker-one", Job: client.Job{ID: "job-one", ProjectID: "project-one", Title: "Selected work", Brief: "Untruncated brief", WorkerID: "worker-other", Status: "active", Revision: 1, CreatedAt: "2026-10-16T00:00:00Z", UpdatedAt: "2026-10-15T00:00:00Z"}, Checklist: client.Checklist{JobID: "job-one", JobRevision: 1, Items: []client.ChecklistItem{}}, Primary: client.PrimaryJob{WorkerID: "worker-one"}, Pause: client.WorkerPause{WorkerID: "worker-one"}, Notes: client.Page[client.NoteSummary]{Items: []client.NoteSummary{}}, Inbox: client.Page[client.InboxItem]{Items: []client.InboxItem{}}, EventCursor: "opaque-context-events", Complete: true, Omitted: []string{}}
}
func TestJobContextClientStrictRequiredAndNullableFields(t *testing.T) {
	good := emptyJobContextResponse()
	raw, _ := json.Marshal(good)
	c, _ := progressResponseClient(t, string(raw))
	if _, err := c.JobContext(t.Context(), "job-one", 0); err != nil {
		t.Fatal("explicit null checkpoint rejected", err)
	}
	var full map[string]json.RawMessage
	json.Unmarshal(raw, &full)
	for field := range full {
		for _, null := range []bool{false, true} {
			if field == "checkpoint" && null {
				continue
			}
			t.Run(field+map[bool]string{true: "/null", false: "/missing"}[null], func(t *testing.T) {
				var altered map[string]json.RawMessage
				json.Unmarshal(raw, &altered)
				if null {
					altered[field] = json.RawMessage("null")
				} else {
					delete(altered, field)
				}
				body, _ := json.Marshal(altered)
				c, _ := progressResponseClient(t, string(body))
				_, err := c.JobContext(t.Context(), "job-one", 20)
				checkError(t, err, "invalid_response")
			})
		}
	}
	for _, change := range []func(*client.JobContextResult){
		func(v *client.JobContextResult) { v.ProjectID = "foreign" }, func(v *client.JobContextResult) { v.WorkerID = "worker-other" }, func(v *client.JobContextResult) { v.Job.ID = "job-other" }, func(v *client.JobContextResult) { v.Job.CreatedAt = "not-time" }, func(v *client.JobContextResult) { v.Checklist.JobRevision = 2 }, func(v *client.JobContextResult) { v.Primary.WorkerID = "other" }, func(v *client.JobContextResult) { v.Primary.JobID = "job-one" }, func(v *client.JobContextResult) { v.Pause.Paused = true }, func(v *client.JobContextResult) { v.EventCursor = "" }, func(v *client.JobContextResult) { v.Complete = false }, func(v *client.JobContextResult) { v.Omitted = []string{"note_bodies"} }, func(v *client.JobContextResult) { v.Notes.HasMore = true; v.Notes.Cursor = "next" },
	} {
		v := emptyJobContextResponse()
		change(&v)
		body, _ := json.Marshal(v)
		c, _ := progressResponseClient(t, string(body))
		_, err := c.JobContext(t.Context(), "job-one", 20)
		checkError(t, err, "invalid_response")
	}
	checkpoint := client.Checkpoint{ID: "checkpoint-one", ProjectID: "project-one", JobID: "job-one", JobRevision: 1, Sequence: 1, ActorID: "actor-one", Done: "Retained", Next: "Continue", Evidence: []string{}, CreatedAt: "2026-10-16T00:00:00Z"}
	withCheckpoint := emptyJobContextResponse()
	withCheckpoint.Checkpoint = &checkpoint
	valid, _ := json.Marshal(withCheckpoint)
	c, _ = progressResponseClient(t, string(valid))
	if _, err := c.JobContext(t.Context(), "job-one", 20); err != nil {
		t.Fatal("valid checkpoint", err)
	}
	for _, mutate := range []func(*client.Checkpoint){func(cp *client.Checkpoint) { cp.JobRevision = 2 }, func(cp *client.Checkpoint) { cp.JobID = "other-job" }, func(cp *client.Checkpoint) { cp.CreatedAt = "0001-01-01T00:00:00Z" }} {
		altered := checkpoint
		mutate(&altered)
		in := emptyJobContextResponse()
		in.Checkpoint = &altered
		body, _ := json.Marshal(in)
		c, _ := progressResponseClient(t, string(body))
		_, err := c.JobContext(t.Context(), "job-one", 20)
		checkError(t, err, "invalid_response")
	}
	for _, body := range []string{strings.Replace(string(raw), `"complete":true`, `"complete":true,"complete":false`, 1), strings.Replace(string(raw), `"paused":false`, `"paused":null`, 1), strings.Replace(string(raw), `"has_more":false`, `"has_more":null`, 1), strings.Replace(string(raw), `"revision":1`, `"revision":1.0`, 1), strings.Replace(string(raw), `"checkpoint":null`, `"checkpoint":{}`, 1), strings.TrimSuffix(string(raw), "}") + `,"unexpected":true}`} {
		c, _ := progressResponseClient(t, body)
		_, err := c.JobContext(t.Context(), "job-one", 20)
		checkError(t, err, "invalid_response")
	}
}
func TestJobContextClientPendingPreviewDisclosureAndByteBound(t *testing.T) {
	v := emptyJobContextResponse()
	v.Notes.Items = []client.NoteSummary{{ID: "note-one", ProjectID: v.ProjectID, WorkerID: v.WorkerID, Kind: "reminder", Status: "pending", Revision: 1, CreatedAt: v.Job.CreatedAt, UpdatedAt: v.Job.CreatedAt, BodyPreview: "short whole preview"}}
	v.Inbox.Items = []client.InboxItem{{ID: "message-one", ConversationID: "conversation-one", SenderWorkerID: "sender-one", RecipientWorkerID: v.WorkerID, Preview: "short whole preview", Seen: true, CreatedAt: v.Job.CreatedAt}}
	v.Complete = false
	v.Omitted = []string{"note_bodies", "message_bodies"}
	raw, _ := json.Marshal(v)
	c, _ := progressResponseClient(t, string(raw))
	if _, err := c.JobContext(t.Context(), "job-one", 1); err != nil {
		t.Fatal("short previews not disclosed", err)
	}
	for _, change := range []func(*client.JobContextResult){func(v *client.JobContextResult) { v.Omitted = []string{"message_bodies", "note_bodies"} }, func(v *client.JobContextResult) { v.Complete = true }, func(v *client.JobContextResult) { v.Notes.Items[0].Status = "consumed" }, func(v *client.JobContextResult) { v.Notes.Items[0].BodyTruncated = true }, func(v *client.JobContextResult) { v.Inbox.Items[0].Acknowledged = true }, func(v *client.JobContextResult) { v.Inbox.Items[0].RecipientWorkerID = "other" }, func(v *client.JobContextResult) { v.Inbox.Items[0].PreviewTruncated = true }} {
		copy := v
		copy.Notes.Items = append([]client.NoteSummary{}, v.Notes.Items...)
		copy.Inbox.Items = append([]client.InboxItem{}, v.Inbox.Items...)
		change(&copy)
		body, _ := json.Marshal(copy)
		c, _ := progressResponseClient(t, string(body))
		_, err := c.JobContext(t.Context(), "job-one", 1)
		checkError(t, err, "invalid_response")
	}
	for _, body := range []string{
		strings.Replace(string(raw), `,"body_truncated":false`, "", 1),
		strings.Replace(string(raw), `"body_truncated":false`, `"body_truncated":null`, 1),
		strings.Replace(string(raw), `"preview_truncated":false,`, "", 1),
		strings.Replace(string(raw), `"preview_truncated":false`, `"preview_truncated":null`, 1),
	} {
		if body == string(raw) {
			t.Fatal("negative fixture did not alter the response")
		}
		c, _ := progressResponseClient(t, body)
		_, err := c.JobContext(t.Context(), "job-one", 1)
		checkError(t, err, "invalid_response")
	}
	checklist := emptyJobContextResponse()
	checklist.Checklist.Revision = 1
	checklist.Checklist.Items = []client.ChecklistItem{{ID: "step", Text: "Explicit false"}}
	checked, _ := json.Marshal(checklist)
	for _, body := range []string{strings.Replace(string(checked), `,"done":false`, "", 1), strings.Replace(string(checked), `"done":false`, `"done":null`, 1)} {
		c, _ := progressResponseClient(t, body)
		_, err := c.JobContext(t.Context(), "job-one", 1)
		checkError(t, err, "invalid_response")
	}
	empty, _ := json.Marshal(emptyJobContextResponse())
	c, _ = progressResponseClient(t, string(empty)+strings.Repeat(" ", (1<<20)-len(empty)))
	if _, err := c.JobContext(t.Context(), "job-one", 20); err != nil {
		t.Fatal("legal1MiB", err)
	}
	c, _ = progressResponseClient(t, string(empty)+strings.Repeat(" ", (1<<20)+1-len(empty)))
	_, err := c.JobContext(t.Context(), "job-one", 20)
	checkError(t, err, "invalid_response")
}
func TestJobContextClientLocalValidationAndCancellation(t *testing.T) {
	for _, v := range []struct {
		id    string
		limit int
	}{{"../job", 20}, {"job-one", -1}, {"job-one", 101}} {
		_, err := (&client.Client{}).JobContext(t.Context(), v.id, v.limit)
		checkError(t, err, "validation_failed")
	}
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		requests.Add(1)
		<-r.Context().Done()
	}))
	defer service.Close()
	c := newClient(t, service)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	_, err := c.JobContext(ctx, "job-one", 0)
	var failure *client.Error
	if !errors.As(err, &failure) || failure.Code != "deadline_exceeded" || failure.OutcomeUnknown || requests.Load() != 1 {
		t.Fatal("read cancellation/retry", err, requests.Load())
	}
}

func TestJobReadAcceptsRestoredNoteOffsetTimestamps(t *testing.T) {
	job := emptyJobContextResponse().Job
	job.Progress = &client.JobProgress{Evidence: []string{}}
	job.Checklist = &client.JobReadChecklist{Remaining: []client.ChecklistItem{}}
	blockers := []string{}
	job.BlockedBy = &blockers
	const restored = "2026-12-01T12:00:00+01:00"
	job.Notes = &client.Page[client.NoteSummary]{Items: []client.NoteSummary{{
		ID: "note-one", ProjectID: job.ProjectID, JobID: job.ID, Kind: "reminder", Status: "pending",
		Revision: 1, CreatedAt: restored, UpdatedAt: restored, BodyPreview: "Retained note",
	}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			write(w, 200, map[string]any{"instance_id": "instance-one"})
			return
		}
		write(w, 200, job)
	}))
	defer server.Close()
	c := newClient(t, server)
	actual, err := c.Job(t.Context(), job.ID)
	if err != nil || actual.Notes == nil || len(actual.Notes.Items) != 1 || actual.Notes.Items[0].CreatedAt != restored {
		t.Fatal("retained notes could not be read through Job", actual.Notes, err)
	}
}
