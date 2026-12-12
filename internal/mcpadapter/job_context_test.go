package mcpadapter_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/profile"
)

func TestJobReadToolsSDKOneSnapshotAndExplicitDisclosure(t *testing.T) {
	f := mutationFixture(t)
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); f.handler.ServeHTTP(w, r) }))
	defer service.Close()
	identity := profile.Context{Profile: "chosen", ServerURL: service.URL, InstanceID: f.store.InstanceID(), ProjectID: f.project, WorkerID: f.sender}
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": identity}, f.credential), "chosen")
	tools, err := allDiscoveredTools(t, session)
	if err != nil || len(tools.Tools) == 0 || tools.NextCursor != "" {
		t.Fatal("discovery", err)
	}
	found := false
	reads, writes := 0, 0
	for _, tool := range tools.Tools {
		if tool.Name != "job_read" {
			continue
		}
		found = true
		if tool.Annotations.ReadOnlyHint {
			reads++
		} else {
			writes++
		}

		var schema struct {
			Properties map[string]any
			Required   []string
			Additional bool `json:"additionalProperties"`
		}
		raw, _ := json.Marshal(tool.InputSchema)
		if json.Unmarshal(raw, &schema) != nil || len(schema.Properties) != 1 || len(schema.Required) != 1 || schema.Required[0] != "job_id" || schema.Additional || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint || tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Fatal("schema/annotations")
		}
	}
	if !found || reads != 1 || writes != 0 {
		t.Fatal("tool census", found, reads, writes)
	}
	var job client.JobReceipt
	decodeResult(t, call(t, session, "jobs_create", map[string]any{"idempotency_key": "context-job", "title": "Other worker job", "brief": "Full authoritative brief", "worker_id": f.recipient}), &job)
	start := requests.Load()
	var got client.Job
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &got)
	if got.Progress.Evidence == nil || got.Checklist.Remaining == nil || got.Notes.Items == nil || len(got.Notes.Items) != 0 || got.WorkerID != f.recipient || requests.Load() != start+2 {
		t.Fatal("single endpoint/defaults", got, requests.Load()-start)
	}
	var note client.NoteReceipt
	decodeResult(t, call(t, session, "note_create", map[string]any{"idempotency_key": "context-note", "job_id": job.ID, "body": "Short pending preview"}), &note)
	var effects int
	if err = f.store.DB().QueryRow("SELECT count(*) FROM events").Scan(&effects); err != nil {
		t.Fatal(err)
	}
	start = requests.Load()
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &got)
	if got.Notes.Items == nil || len(got.Notes.Items) != 1 || got.Notes.Items[0].JobID != job.ID || got.Notes.Items[0].BodyTruncated || got.Notes.Items[0].ID != note.ID || requests.Load() != start+2 {
		t.Fatal("preview/completeness/fanout", got, requests.Load()-start)
	}
	var after int
	if err = f.store.DB().QueryRow("SELECT count(*) FROM events").Scan(&after); err != nil || after != effects || f.providers.Load() != 1 {
		t.Fatal("context wrote/provider", err)
	}
}
