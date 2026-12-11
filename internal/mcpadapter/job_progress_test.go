package mcpadapter_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/jobtest"
	"github.com/benhook1013/FireController/internal/mcpadapter"
	"github.com/benhook1013/FireController/internal/profile"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestJobProgressToolsRoundTripAndRecoverUncertainWrites(t *testing.T) {
	f := mutationFixture(t)
	var corrupt atomic.Bool
	var writes atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/updates") {
			writes.Add(1)
			if corrupt.CompareAndSwap(true, false) {
				recorder := httptest.NewRecorder()
				f.handler.ServeHTTP(recorder, r)
				if recorder.Code != http.StatusCreated {
					t.Error("retained update replay failed before response damage")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id":"incomplete"}`))
				return
			}
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer service.Close()
	session := connect(t, f.adapter(t, service.URL, f.sender), "")
	var job client.JobReceipt
	decodeResult(t, call(t, session, "jobs_create", map[string]any{"idempotency_key": "progress-setup", "title": "Progress", "brief": "Standing instructions"}), &job)
	var empty client.Checklist
	decodeResult(t, call(t, session, "job_checklist_read", map[string]any{"job_id": job.ID}), &empty)
	if empty.Revision != 0 || empty.Items == nil || empty.JobRevision != 1 {
		t.Fatal("initial checklist not explicit")
	}
	update := map[string]any{"job_id": job.ID, "idempotency_key": "progress-once", "expected_job_revision": 1, "body": "  PRIVATE_UPDATE\n", "evidence": []string{"proof:one", "proof:two"}}
	corrupt.Store(true)
	jobtest.SeedArchive(t, f.store, token, f.project, f.sender, job.ID, jobtest.LegacyArchive{Key: "progress-once", Body: "  PRIVATE_UPDATE\n", Evidence: []string{"proof:one", "proof:two"}, Revision: 1})
	diagnosticResult(t, call(t, session, "job_update_append", update), "invalid_response", true)
	var receipt, replay client.UpdateReceipt
	decodeResult(t, call(t, session, "job_update_append", update), &receipt)
	decodeResult(t, call(t, session, "job_update_append", update), &replay)
	if receipt != replay || receipt.JobRevision != 1 || receipt.Sequence < 1 || writes.Load() != 3 {
		t.Fatal("uncertain update was automatically retried or duplicate replay changed")
	}
	update["idempotency_key"] = "not-retained"
	diagnosticResult(t, call(t, session, "job_update_append", update), "job_append_retired", false)
	var updates client.Page[client.Update]
	decodeResult(t, call(t, session, "job_update_history", map[string]any{"job_id": job.ID}), &updates)
	if len(updates.Items) != 1 || updates.Items[0].Body != "  PRIVATE_UPDATE\n" || updates.Items[0].WorkerID != f.sender || updates.HasMore {
		t.Fatal("update archive lost text/attribution or fetched unexpected history")
	}
	items := []map[string]any{{"id": "prove", "text": "Check behavior", "done": false}}
	set := map[string]any{"job_id": job.ID, "idempotency_key": "checklist-once", "expected_job_revision": 1, "expected_revision": 0, "items": items}
	var setReceipt client.ChecklistReceipt
	decodeResult(t, call(t, session, "job_checklist_replace", set), &setReceipt)
	if setReceipt.Revision != 1 || setReceipt.Outcome != "updated" {
		t.Fatal("checklist replacement receipt changed")
	}
	var state client.Checklist
	decodeResult(t, call(t, session, "job_checklist_read", map[string]any{"job_id": job.ID}), &state)
	if state.Revision != 1 || state.JobRevision != 1 || len(state.Items) != 1 || state.Items[0].Done {
		t.Fatal("read changed checklist completion")
	}
	set["idempotency_key"], set["expected_revision"] = "checklist-done", 1
	items[0]["done"] = true
	decodeResult(t, call(t, session, "job_checklist_replace", set), &setReceipt)
	var history client.Page[client.ChecklistHistoryEntry]
	decodeResult(t, call(t, session, "job_checklist_history", map[string]any{"job_id": job.ID, "limit": 1}), &history)
	if len(history.Items) != 1 || history.Items[0].Revision != 2 || !history.Items[0].Items[0].Done || !history.HasMore {
		t.Fatal("checklist current history lost completion")
	}
	decodeResult(t, call(t, session, "job_checklist_history", map[string]any{"job_id": job.ID, "limit": 1, "cursor": history.Cursor}), &history)
	if len(history.Items) != 1 || history.Items[0].Revision != 1 || history.Items[0].Items[0].Done || history.HasMore {
		t.Fatal("checklist older history was rewritten")
	}
	var current client.Job
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &current)
	if current.Revision != 1 || current.Brief != "Standing instructions" || f.providers.Load() != 1 {
		t.Fatal("progress changed brief/revision or performed provider calls")
	}
	progress := map[string]any{"job_id": job.ID, "idempotency_key": "write-current-progress", "expected_revision": 1, "progress": map[string]any{"summary": "Completed", "next": "continue", "blocker": "review", "evidence": []string{"proof:kept"}}}
	var edited client.JobReceipt
	decodeResult(t, call(t, session, "job_edit", progress), &edited)
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &current)
	if edited.Revision != 2 || current.Progress == nil || current.Progress.Summary != "Completed" || current.Progress.Next != "continue" || current.Progress.Blocker != "review" || len(current.Progress.Evidence) != 1 {
		t.Fatal("MCP normal edit did not write current progress")
	}
	progress["expected_revision"] = 2
	progress["idempotency_key"] = "clear-selected-progress"
	progress["progress"] = map[string]any{"next": "", "evidence": []string{}}
	decodeResult(t, call(t, session, "job_edit", progress), &edited)
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &current)
	if edited.Revision != 3 || current.Revision != 3 || current.Progress == nil ||
		current.Progress.Next != "" || current.Progress.Evidence == nil || len(current.Progress.Evidence) != 0 ||
		current.Progress.Summary != "Completed" || current.Progress.Blocker != "review" {
		t.Fatal("MCP normal edit lost explicit clears or overwrote omitted fields")
	}
	progress["expected_revision"] = 3
	progress["idempotency_key"] = "bad-current-progress"
	progress["progress"] = map[string]any{"summary": "Must not write", "evidence": nil}
	diagnosticResult(t, call(t, session, "job_edit", progress), "invalid_arguments", false)

}

func TestJobEditMaximumEscapedProgressOverStdio(t *testing.T) {
	f := mutationFixture(t)
	service := httptest.NewServer(f.handler)
	defer service.Close()
	binding := profile.Context{Profile: "chosen", ServerURL: service.URL, InstanceID: f.store.InstanceID(), ProjectID: f.project, WorkerID: f.sender}
	path := profiles(t, map[string]profile.Context{"chosen": binding}, f.credential)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()
	defer outR.Close()
	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		defer outW.Close()
		done <- mcpadapter.Run(ctx, []string{"--profile", "chosen", "--profiles-file", path}, nil, inR, outW, &stderr)
	}()
	sdk := mcp.NewClient(&mcp.Implementation{Name: "stdio-job-edit", Version: "1"}, nil)
	session, err := sdk.Connect(ctx, &mcp.IOTransport{Reader: outR, Writer: inW, MaxLineLength: 1 << 20}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	var created, updated, replay client.JobReceipt
	decodeResult(t, call(t, session, "jobs_create", map[string]any{"title": "Maximum edit", "idempotency_key": "create"}), &created)
	brief, progress := strings.Repeat("<", 32<<10), strings.Repeat("<", 8<<10)
	edit := map[string]any{
		"job_id": created.ID, "expected_revision": 1, "idempotency_key": "max-edit",
		"brief": brief, "progress": map[string]string{"summary": progress, "next": progress},
	}
	encoded, err := json.Marshal(edit)
	if err != nil || len(encoded) <= 256<<10 {
		t.Fatalf("fixture did not exceed former transport limit: bytes=%d err=%v", len(encoded), err)
	}
	decodeResult(t, call(t, session, "job_edit", json.RawMessage(encoded)), &updated)
	decodeResult(t, call(t, session, "job_edit", json.RawMessage(encoded)), &replay)
	if updated.ID != created.ID || updated.Revision != 2 || updated.Outcome != "updated" || updated != replay {
		t.Fatalf("combined edit did not apply or replay: %+v %+v", updated, replay)
	}
	var current client.Job
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": created.ID}), &current)
	if current.Brief != brief || current.Progress == nil || current.Progress.Summary != progress || current.Progress.Next != progress {
		t.Fatal("large combined edit lost data")
	}
	edit["expected_revision"], edit["idempotency_key"] = 2, "too-large"
	edit["brief"] = strings.Repeat("<", (32<<10)+1536)
	diagnosticResult(t, call(t, session, "job_edit", edit), "invalid_arguments", false)
	edit["brief"] = "must not write"
	edit["progress"] = map[string]string{"unexpected": "field"}
	diagnosticResult(t, call(t, session, "job_edit", edit), "invalid_arguments", false)
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": created.ID}), &current)
	if current.Revision != 2 {
		t.Fatal("invalid edit reached storage")
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("stdio shutdown code=%d stderr=%s", code, stderr.String())
		}
	case <-ctx.Done():
		t.Fatal("stdio did not stop")
	}
}

func TestJobProgressToolsRejectBeforeCredentialAndNetwork(t *testing.T) {
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer service.Close()
	c := localContext()
	c.ServerURL = service.URL
	path := profiles(t, map[string]profile.Context{"alpha": c}, "missing-private-credential")
	session := connect(t, adapter(t, path, "alpha"), "")
	base := `{"job_id":"job-one","idempotency_key":"explicit","expected_job_revision":1,"expected_revision":0,"items":[{"id":"prove","text":"Proof","done":false}]}`
	cases := []struct{ name, raw string }{
		{"job_checklist_replace", strings.Replace(base, `,"done":false`, "", 1)},
		{"job_checklist_replace", strings.Replace(base, `"done":false`, `"done":null`, 1)},
		{"job_checklist_replace", strings.Replace(base, `"done":false`, `"done":false,"done":true`, 1)},
		{"job_checklist_replace", strings.Replace(base, `"done":false`, `"Done":false`, 1)},
		{"job_checklist_replace", strings.Replace(base, `"id":"prove"`, `"id":"bad/id"`, 1)},
		{"job_checklist_replace", strings.Replace(base, `"expected_revision":0`, `"expected_revision":null`, 1)},
		{"job_checklist_replace", strings.Replace(base, `"expected_revision":0,`, "", 1)},
		{"job_checklist_replace", strings.Replace(base, `"expected_revision":0`, `"expected_revision":9223372036854775807`, 1)},
		{"job_checklist_replace", strings.Replace(base, `"items":[{"id":"prove","text":"Proof","done":false}]`, `"items":null`, 1)},
		{"job_update_append", `{"job_id":"job-one","idempotency_key":"explicit","expected_job_revision":1,"body":"Update","evidence":null}`},
		{"job_update_append", `{"job_id":"job-one","idempotency_key":"explicit","expected_job_revision":1,"body":"Update","evidence":[null]}`},
		{"job_update_append", `{"job_id":"job-one","idempotency_key":"explicit","expected_job_revision":1,"body":"bad\ud800"}`},
		{"job_update_append", `{"job_id":"job-one","idempotency_key":"explicit","expected_job_revision":1,"body":"Update","actor_id":"override"}`},
		{"job_checklist_read", `{"job_id":"job-one","limit":1}`},
		{"job_checklist_history", `{"job_id":"job-one","limit":0}`},
		{"job_checklist_history", `{"job_id":"job-one","cursor":""}`},
		{"job_update_history", `{"job_id":"job-one","cursor":""}`},
		{"job_update_history", `{"job_id":"../other"}`},
	}
	for _, test := range cases {
		diagnosticResult(t, call(t, session, test.name, json.RawMessage(test.raw)), "invalid_arguments", false)
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid tools made %d HTTP requests", requests.Load())
	}
}
