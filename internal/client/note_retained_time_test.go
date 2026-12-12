package client_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/benhook1013/FireController/internal/client"
)

func TestRetainedNoteOffsetDetailAndCursorMatchStoredOrder(t *testing.T) {
	f := newMutationFixture(t)
	server := httptest.NewServer(f.handler)
	t.Cleanup(server.Close)
	c := f.newClient(t, f.admin, f.sender, server.URL)
	ctx := t.Context()
	job, err := c.CreateJob(ctx, "retained-note-job", client.CreateJobRequest{Title: "Notes at retained offsets"})
	if err != nil {
		t.Fatal(err)
	}
	timestamps := []string{"2026-10-15T14:00:00+02:00", "2026-10-15T13:00:00Z"}
	notes := make([]string, len(timestamps))
	for i, stamp := range timestamps {
		created, err := c.CreateNote(ctx, "retained-note-"+stamp, client.CreateNoteRequest{
			WorkerID: f.sender, JobID: job.ID, Kind: "reminder", Body: "Retained text",
		})
		if err != nil {
			t.Fatal(err)
		}
		notes[i] = created.ID
		tx, err := f.store.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "UPDATE notes SET created_at=?,updated_at=? WHERE id=?", stamp, stamp, created.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE note_revisions SET created_at=?,updated_at=?,recorded_at=? WHERE note_id=?", stamp, stamp, stamp, created.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	full, err := c.Note(ctx, notes[0])
	if err != nil || full.CreatedAt != timestamps[0] || full.UpdatedAt != timestamps[0] {
		t.Fatal("full note lost retained timestamp", err)
	}
	revision, err := c.NoteRevision(ctx, notes[0], 1)
	if err != nil || revision.RecordedAt != timestamps[0] {
		t.Fatal("exact revision lost retained timestamp", err)
	}
	// This same fixture runs against both the pre-unified and enriched job-read servers.
	var unified bool
	if err := f.store.DB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='job_progress')").Scan(&unified); err != nil {
		t.Fatal(err)
	}
	currentJob, err := c.Job(ctx, job.ID)
	if err != nil {
		t.Fatal("could not read job linked to retained notes", err)
	}
	if unified {
		if currentJob.Notes.Items == nil || len(currentJob.Notes.Items) != 2 || currentJob.Notes.Items[0].CreatedAt != timestamps[0] || currentJob.Notes.Items[1].ID != notes[1] {
			t.Fatal("enriched job did not preserve retained timestamp and ordering")
		}
	} else if currentJob.Notes.Items != nil {
		t.Fatal("legacy job read unexpectedly included enriched sections")
	}
	filter := client.NoteFilter{JobID: job.ID}
	all, err := c.Notes(ctx, client.PageOptions{}, filter)
	if err != nil || len(all.Items) != 2 || all.Items[0].ID != notes[0] || all.Items[1].ID != notes[1] {
		t.Fatal("list did not preserve raw timestamp ordering", err)
	}
	page, err := c.Notes(ctx, client.PageOptions{Limit: 1}, filter)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != notes[0] || !page.HasMore || page.Cursor == "" {
		t.Fatal("initial page did not retain the raw ordering cursor", err)
	}
	next, err := c.Notes(ctx, client.PageOptions{Limit: 1, Cursor: page.Cursor}, filter)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID != notes[1] || next.HasMore || next.Cursor != "" {
		t.Fatal("continuation did not use the server cursor", err)
	}
}

func TestRetainedNoteDetailStillRejectsMalformedTimestamp(t *testing.T) {
	bad := client.Note{
		ID: "note-one", ProjectID: "project-one", WorkerID: "worker-one", Kind: "reminder", Body: "text", Status: "pending", Revision: 1,
		CreatedAt: "2026-02-30T14:00:00+02:00", UpdatedAt: "2026-02-28T14:00:00+02:00",
	}
	raw, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := progressResponseClient(t, string(raw))
	_, err = c.Note(t.Context(), bad.ID)
	checkError(t, err, "invalid_response")
}
