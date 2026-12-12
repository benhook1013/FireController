package client_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
	before, start := f.eventCount(t), calls.Load()
	empty, err := c.Job(t.Context(), job.ID)
	if err != nil || empty.WorkerID != f.recipient || empty.Progress.Evidence == nil || empty.Checklist.Remaining == nil ||
		empty.Notes.Items == nil || len(empty.Notes.Items) != 0 || calls.Load() != start+1 || f.eventCount(t) != before {
		t.Fatal("empty current-job read", empty, err, calls.Load()-start)
	}
	brief := strings.Repeat("<", 32<<10)
	if _, err = c.UpdateJob(t.Context(), "context-brief", job.ID, client.UpdateJobRequest{ExpectedRevision: 1, Brief: &brief}); err != nil {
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
	if err != nil || got.Brief != brief || got.Revision != 2 || got.WorkerID != f.recipient || got.Checklist.Revision != 1 ||
		got.Checklist.Completed != 1 || len(got.Checklist.Remaining) != 1 || got.Checklist.Remaining[0].ID != "step" ||
		len(got.Notes.Items) != 5 || !got.Notes.HasMore || calls.Load() != start+1 || f.eventCount(t) != before {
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
	job := client.Job{ID: jobID, ProjectID: "project-one", Title: "retained owner", Status: "active", Revision: 1,
		CreatedAt: "2026-10-15T12:00:00Z", UpdatedAt: "2026-10-15T12:00:00Z",
		Progress: client.Progress{Evidence: []string{}}, Checklist: client.JobChecklistSummary{Remaining: []client.ChecklistItem{}},
		Notes: client.Page[client.NoteSummary]{Items: []client.NoteSummary{}}}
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
			value := client.JobState{ID: job.ID, ProjectID: job.ProjectID, Title: job.Title, WorkerID: *owner.Load(), Status: job.Status, Revision: job.Revision, CreatedAt: job.CreatedAt, UpdatedAt: job.UpdatedAt}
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

func TestStandaloneInboxRetainsImportedTimestamp(t *testing.T) {
	const retained = "0001-01-01T00:00:00.0000000001Z"
	f := newMutationFixture(t)
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		item := inbox.PreparedMessage{SourceKey: "historical", SenderWorkerID: f.sender, RecipientWorkerID: f.recipient, Body: "Original pending message", CreatedAt: retained}
		return inbox.InsertPreparedMessage(ctx, tx, f.project, "historical-message", "historical-conversation", "", item)
	}); err != nil {
		t.Fatal(err)
	}
	service := httptest.NewServer(f.handler)
	defer service.Close()
	c := f.newClient(t, f.admin, f.recipient, service.URL)
	snapshot, err := c.InboxSnapshot(t.Context(), client.PageOptions{Limit: 1}, client.InboxFilter{Unacknowledged: true})
	if err != nil || len(snapshot.Inbox.Items) != 1 || snapshot.Inbox.Items[0].CreatedAt != retained {
		t.Fatal("native standalone inbox lost retained precision", snapshot, err)
	}
}

func TestJobReadAcceptsRestoredNoteOffsetTimestamps(t *testing.T) {
	job := client.Job{ID: "job-one", ProjectID: "project-one", Title: "retained note", Status: "active", Revision: 1,
		CreatedAt: "2026-10-15T12:00:00Z", UpdatedAt: "2026-10-15T12:00:00Z",
		Progress: client.Progress{Evidence: []string{}}, Checklist: client.JobChecklistSummary{Remaining: []client.ChecklistItem{}}, BlockedBy: []string{}}
	const restored = "2026-12-01T12:00:00+01:00"
	job.Notes = client.Page[client.NoteSummary]{Items: []client.NoteSummary{{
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
	if err != nil || len(actual.Notes.Items) != 1 || actual.Notes.Items[0].CreatedAt != restored {
		t.Fatal("retained notes could not be read through Job", actual.Notes, err)
	}
}
