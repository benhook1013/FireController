package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/benhook1013/FireController/internal/cli"
	"github.com/benhook1013/FireController/internal/client"
)

func TestJobReadCommandSingleExactReadAndPreviewDisclosure(t *testing.T) {
	f := setupServiceFixture(t)
	project := f.project(t, "context-cli")
	caller := f.worker(t, project, "Caller")
	other := f.worker(t, project, "Other")
	job := f.call(t, "POST", "/api/v1/projects/"+project+"/jobs", f.admin, caller, map[string]any{"title": "Selected job", "brief": "Authoritative brief", "worker_id": other})["id"].(string)
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method == "GET" && r.URL.Path != "/api/v1/instance" && (r.URL.Path != "/api/v1/projects/"+project+"/jobs/"+job || r.Header.Get("X-FC-Worker") != caller) {
			t.Error("context fanned out/binding changed", r.URL)
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer service.Close()
	path := mutationProfiles(t, f, service.URL, map[string][2]string{"caller": {project, caller}})
	code, out, diagnostic := mutationInvoke(t, path, "caller", "jobs", "read", job)
	var got client.Job
	if code != cli.ExitSuccess || diagnostic != "" || json.Unmarshal([]byte(out), &got) != nil || got.Progress.Evidence == nil || got.Checklist.Remaining == nil || got.Notes.Items == nil || got.ID != job || got.WorkerID != other || requests.Load() != 2 {
		t.Fatal("combined command", code, diagnostic, got, requests.Load())
	}
	if code, _, diag := mutationInvoke(t, path, "caller", "notes", "add", "--job", job, "--body", "Short preview", "--key", "context-note"); code != cli.ExitSuccess {
		t.Fatal(diag)
	}
	var before int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM events").Scan(&before); err != nil {
		t.Fatal(err)
	}
	start := requests.Load()
	code, out, diagnostic = mutationInvoke(t, path, "caller", "jobs", "context", job)
	if code != cli.ExitUsage || out != "" || !strings.Contains(diagnostic, "invalid_arguments") || requests.Load() != start {
		t.Fatal("native combined route still exposed", code, out, diagnostic)
	}
	start = requests.Load()
	code, out, diagnostic = mutationInvoke(t, path, "caller", "jobs", "read", job)
	if code != cli.ExitSuccess || diagnostic != "" || json.Unmarshal([]byte(out), &got) != nil || len(got.Notes.Items) != 1 || got.Notes.Items[0].JobID != job || got.Notes.Items[0].BodyTruncated || got.Notes.Items[0].BodyPreview != "Short preview" || requests.Load() != start+2 {
		t.Fatal("short preview implied full content/fanout", code, diagnostic, got)
	}
	var after int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM events").Scan(&after); err != nil || after != before || f.resolverHit.Load() != 1 {
		t.Fatal("context wrote/called provider", before, after, err)
	}
}
