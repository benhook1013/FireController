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

	"github.com/benhook1013/FireController/internal/cli"
	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/mcpadapter"
	"github.com/benhook1013/FireController/internal/profile"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestUnifiedJobToolsRecoverCLICommittedResponseAndPartialProgress(t *testing.T) {
	f := mutationFixture(t)
	var corrupt atomic.Bool
	var writes atomic.Int64
	committed := make(chan client.JobReceipt, 1)
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PATCH" && strings.Contains(r.URL.Path, "/jobs/") {
			writes.Add(1)
			if corrupt.CompareAndSwap(true, false) {
				rec := httptest.NewRecorder()
				f.handler.ServeHTTP(rec, r)
				var receipt client.JobReceipt
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &receipt) != nil {
					t.Error("write did not produce its committed receipt")
				}
				committed <- receipt
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"id":"incomplete"}`))
				return
			}
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer service.Close()
	binding := localContext()
	binding.ServerURL = service.URL
	binding.InstanceID = f.store.InstanceID()
	binding.ProjectID = f.project
	binding.WorkerID = f.sender
	path := profiles(t, map[string]profile.Context{"chosen": binding}, f.credential)
	session := connect(t, adapter(t, path, "chosen"), "")
	var job client.JobReceipt
	decodeResult(t, call(t, session, "jobs_create", map[string]any{"idempotency_key": "setup-current", "title": "Job", "brief": "Standing brief"}), &job)
	countEvents := func() int {
		t.Helper()
		var n int
		if err := f.store.DB().QueryRow("SELECT count(*) FROM events WHERE project_id=?", f.project).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	beforeEvents := countEvents()
	corrupt.Store(true)
	var out, stderr bytes.Buffer
	code := cli.Run([]string{"--profiles-file", path, "--profile", "chosen", "jobs", "update", job.ID, "--expect-revision", "1", "--key", "original-key", "--progress", "PRIVATE_PROGRESS", "--evidence", "proof:one"}, nil, &out, &stderr)
	if code == cli.ExitSuccess || out.Len() != 0 || !strings.Contains(stderr.String(), "outcome_unknown") {
		t.Fatal("lost committed response not uncertain")
	}
	request := map[string]any{"job_id": job.ID, "idempotency_key": "original-key", "expected_revision": 1, "progress": map[string]any{"summary": "PRIVATE_PROGRESS", "evidence": []string{"proof:one"}}}
	var original client.JobReceipt
	decodeResult(t, call(t, session, "job_update", request), &original)
	first := <-committed
	if original != first || original.Revision != 2 || original.Outcome != "updated" || writes.Load() != 2 || countEvents() != beforeEvents+1 {
		t.Fatal("cross-adapter recovery retried or duplicated")
	}
	var recoveredHistory client.Page[client.ProgressHistoryEntry]
	decodeResult(t, call(t, session, "job_progress_history", map[string]any{"job_id": job.ID}), &recoveredHistory)
	if len(recoveredHistory.Items) != 1 || recoveredHistory.HasMore || recoveredHistory.Items[0].JobRevision != 2 {
		t.Fatal("recovering committed receipt changed progress history", recoveredHistory)
	}
	var correction client.JobReceipt
	decodeResult(t, call(t, session, "job_update", map[string]any{"job_id": job.ID, "idempotency_key": "correction", "expected_revision": 2, "status": "blocked", "progress": map[string]any{"next": "Next", "evidence": []string{}}}), &correction)
	var replay client.JobReceipt
	decodeResult(t, call(t, session, "job_update", request), &replay)
	if replay != original {
		t.Fatal("later edit changed original receipt")
	}
	var current client.Job
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &current)
	if current.Revision != 3 || current.Progress.Summary != "PRIVATE_PROGRESS" || current.Progress.Next != "Next" || len(current.Progress.Evidence) != 0 || current.Brief != "Standing brief" || current.Notes.Items == nil || current.Checklist.Remaining == nil {
		t.Fatal("default job state incomplete")
	}
	var page client.Page[client.ProgressHistoryEntry]
	decodeResult(t, call(t, session, "job_progress_history", map[string]any{"job_id": job.ID, "limit": 1}), &page)
	if len(page.Items) != 1 || !page.HasMore || page.Items[0].JobRevision != 3 {
		t.Fatal("archive was not bounded")
	}
	var noop client.JobReceipt
	decodeResult(t, call(t, session, "job_update", map[string]any{"job_id": job.ID, "idempotency_key": "noop", "expected_revision": 3, "status": "blocked"}), &noop)
	if noop.Revision != 3 || noop.Outcome != "unchanged" {
		t.Fatal("noop revision changed")
	}
	if f.providers.Load() != 1 {
		t.Fatal("unexpected provider work")
	}
}
func TestUnifiedJobToolsRejectBeforeCredentialAndNetwork(t *testing.T) {
	var count atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { count.Add(1) }))
	defer s.Close()
	binding := localContext()
	binding.ServerURL = s.URL
	session := connect(t, adapter(t, profiles(t, map[string]profile.Context{"alpha": binding}, "missing-credential"), "alpha"), "")
	base := `{"job_id":"job-one","idempotency_key":"key","expected_revision":1,"progress":{"summary":"ok"}}`
	cases := []string{`{}`, strings.Replace(base, `"expected_revision":1`, `"expected_revision":0`, 1), strings.Replace(base, `"summary":"ok"`, `"summary":null`, 1), strings.Replace(base, `"summary":"ok"`, `"evidence":null`, 1), strings.Replace(base, `"summary":"ok"`, `"summary":"one","summary":"two"`, 1), strings.Replace(base, `"summary":"ok"`, `"Summary":"ok"`, 1), strings.Replace(base, `"summary":"ok"`, `"summary":"bad\ud800"`, 1), strings.Replace(base, `"summary":"ok"`, `"evidence":[null]`, 1), strings.Replace(base, `"summary":"ok"`, `"summary":"ok","unexpected":1`, 1)}
	for _, raw := range cases {
		diagnosticResult(t, call(t, session, "job_update", json.RawMessage(raw)), "invalid_arguments", false)
	}
	if count.Load() != 0 {
		t.Fatal("invalid arguments reached HTTP")
	}
}

func TestUnifiedJobReadStrictBeforeCredentialsAndCancellation(t *testing.T) {
	var calls atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer service.Close()
	identity := localContext()
	identity.ServerURL = service.URL
	session := connect(t, adapter(t, profiles(t, map[string]profile.Context{"alpha": identity}, "missing-credential"), "alpha"), "")
	for _, raw := range []string{`{}`, `null`, `{"job_id":null}`, `{"job_id":"../job"}`, `{"job_id":"job","limit":0}`, `{"job_id":"job","limit":101}`, `{"job_id":"job","limit":null}`, `{"job_id":"job","limit":1.0}`, `{"job_id":"job","limit":1,"limit":2}`, `{"job_id":"job","worker_id":"other"}`, `{"job_id":"job","cursor":"next"}`, `{"Job_id":"job"}`, `{"job_id":"\ud800"}`} {
		diagnosticResult(t, call(t, session, "job_read", json.RawMessage(raw)), "invalid_arguments", false)
	}
	if calls.Load() != 0 {
		t.Fatal("invalid arguments contacted service")
	}
	f := mutationFixture(t)
	var reads atomic.Int64
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			f.handler.ServeHTTP(w, r)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/jobs/job-one") {
			t.Error("fanout")
		}
		reads.Add(1)
		<-r.Context().Done()
	}))
	defer blocked.Close()
	a := f.adapter(t, blocked.URL, f.sender)
	a.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, r mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				ctx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
				defer cancel()
				return next(ctx, method, r)
			}
			return next(ctx, method, r)
		}
	})
	bounded := connect(t, a, "")
	started := time.Now()
	diagnosticResult(t, call(t, bounded, "job_read", map[string]any{"job_id": "job-one"}), "deadline_exceeded", false)
	if reads.Load() != 1 || time.Since(started) > time.Second {
		t.Fatal("cancellation/retry", reads.Load())
	}
}

func TestUnifiedJobUpdateWithDependenciesAndEscapedProgress(t *testing.T) {
	f := mutationFixture(t)
	srv := httptest.NewServer(f.handler)
	defer srv.Close()
	binding := localContext()
	binding.ServerURL, binding.InstanceID, binding.ProjectID, binding.WorkerID = srv.URL, f.store.InstanceID(), f.project, f.sender
	path := profiles(t, map[string]profile.Context{"chosen": binding}, f.credential)
	session := connect(t, adapter(t, path, "chosen"), "")
	var job client.JobReceipt
	decodeResult(t, call(t, session, "jobs_create", map[string]any{"idempotency_key": "setup-job", "title": "Job"}), &job)
	var receipt client.JobReceipt
	decodeResult(t, call(t, session, "job_update", map[string]any{"job_id": job.ID, "expected_revision": 1, "idempotency_key": "set-deps", "blocked_by": []string{}}), &receipt)
	if receipt.ID != job.ID || receipt.Revision != 1 || receipt.Outcome != "unchanged" {
		t.Fatalf("dependency-only update: %+v", receipt)
	}
	large := map[string]any{"job_id": job.ID, "expected_revision": 1, "idempotency_key": "large-progress", "brief": strings.Repeat("&", 32<<10), "progress": map[string]string{"summary": strings.Repeat("&", 8<<10), "next": strings.Repeat("&", 8<<10)}}
	if b, _ := json.Marshal(large); len(b) <= 256<<10 {
		t.Fatal("fixture did not cross old encoded limit")
	}
	decodeResult(t, call(t, session, "job_update", large), &receipt)
	if receipt.ID != job.ID || receipt.Revision != 2 {
		t.Fatalf("escaped update: %+v", receipt)
	}
}

func TestUnifiedJobToolsPreserveIndependentChecklistAndHistory(t *testing.T) {
	f := mutationFixture(t)
	service := httptest.NewServer(f.handler)
	defer service.Close()
	session := connect(t, f.adapter(t, service.URL, f.sender), "")
	var job client.JobReceipt
	decodeResult(t, call(t, session, "jobs_create", map[string]any{"idempotency_key": "checklist-setup", "title": "Checklist", "brief": "Standing instructions"}), &job)
	var empty client.Checklist
	decodeResult(t, call(t, session, "job_checklist_read", map[string]any{"job_id": job.ID}), &empty)
	if empty.Revision != 0 || empty.Items == nil || empty.JobRevision != 1 {
		t.Fatal("initial checklist not explicit")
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
	decodeResult(t, call(t, session, "job_update", progress), &edited)
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &current)
	if edited.Revision != 2 || current.Progress.Summary != "Completed" || current.Progress.Next != "continue" || current.Progress.Blocker != "review" || len(current.Progress.Evidence) != 1 {
		t.Fatal("MCP normal edit did not write current progress")
	}
	progress["expected_revision"] = 2
	progress["idempotency_key"] = "clear-selected-progress"
	progress["progress"] = map[string]any{"next": "", "evidence": []string{}}
	decodeResult(t, call(t, session, "job_update", progress), &edited)
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &current)
	if edited.Revision != 3 || current.Revision != 3 ||
		current.Progress.Next != "" || current.Progress.Evidence == nil || len(current.Progress.Evidence) != 0 ||
		current.Progress.Summary != "Completed" || current.Progress.Blocker != "review" {
		t.Fatal("MCP normal edit lost explicit clears or overwrote omitted fields")
	}
	progress["expected_revision"] = 3
	progress["idempotency_key"] = "bad-current-progress"
	progress["progress"] = map[string]any{"summary": "Must not write", "evidence": nil}
	diagnosticResult(t, call(t, session, "job_update", progress), "invalid_arguments", false)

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
	decodeResult(t, call(t, session, "job_update", json.RawMessage(encoded)), &updated)
	decodeResult(t, call(t, session, "job_update", json.RawMessage(encoded)), &replay)
	if updated.ID != created.ID || updated.Revision != 2 || updated.Outcome != "updated" || updated != replay {
		t.Fatalf("combined edit did not apply or replay: %+v %+v", updated, replay)
	}
	var current client.Job
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": created.ID}), &current)
	if current.Brief != brief || current.Progress.Summary != progress || current.Progress.Next != progress {
		t.Fatal("large combined edit lost data")
	}
	edit["expected_revision"], edit["idempotency_key"] = 2, "too-large"
	edit["brief"] = strings.Repeat("<", (32<<10)+1536)
	diagnosticResult(t, call(t, session, "job_update", edit), "invalid_arguments", false)
	edit["brief"] = "must not write"
	edit["progress"] = map[string]string{"unexpected": "field"}
	diagnosticResult(t, call(t, session, "job_update", edit), "invalid_arguments", false)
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
