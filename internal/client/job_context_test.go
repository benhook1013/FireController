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
	for i := 0; i < 6; i++ {
		if _, err = c.CreateNote(t.Context(), fmt.Sprint("context-note-", i), client.CreateNoteRequest{JobID: job.ID, Kind: "source", Body: strings.Repeat("界", 100)}); err != nil {
			t.Fatal(err)
		}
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
		if n.JobID != job.ID || !n.BodyTruncated {
			t.Fatal("preview crossed job or exposed full note", n)
		}
	}
	notes, err := c.Notes(t.Context(), client.PageOptions{Limit: 1, Cursor: got.Notes.Cursor}, client.NoteFilter{JobID: job.ID, Status: "pending"})
	if err != nil || len(notes.Items) != 1 || notes.HasMore || notes.Items[0].ID == got.Notes.Items[4].ID {
		t.Fatal("explicit notes continuation", notes, err)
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
