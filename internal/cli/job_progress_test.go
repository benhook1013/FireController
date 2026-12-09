package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/cli"
	"github.com/benhook1013/FireController/internal/client"
)

func TestUnifiedJobCommandsPartialClearReplayAndExplicitArchive(t *testing.T) {
	f := setupServiceFixture(t)
	project := f.project(t, "cli-current-progress")
	worker := f.worker(t, project, "Builder")
	job := f.call(t, "POST", "/api/v1/projects/"+project+"/jobs", f.admin, worker, map[string]any{"title": "Job", "brief": "Standing brief"})["id"].(string)
	service := httptest.NewServer(f.handler)
	defer service.Close()
	profiles := mutationProfiles(t, f, service.URL, map[string][2]string{"builder": {project, worker}})
	invoke := func(args ...string) string {
		t.Helper()
		code, out, err := mutationInvoke(t, profiles, "builder", args...)
		if code != cli.ExitSuccess || err != "" {
			t.Fatalf("CLI failed: %d %s", code, err)
		}
		return out
	}
	update := []string{"jobs", "update", job, "--expect-revision", "1", "--key", "progress-once", "--progress", "-- literal progress\n<text>", "--next", "Next", "--evidence", "proof:one"}
	first := invoke(update...)
	if first != invoke(update...) || strings.Contains(first, "literal progress") {
		t.Fatal("receipt replay/body echo")
	}
	var receipt client.JobReceipt
	if json.Unmarshal([]byte(first), &receipt) != nil || receipt.Revision != 2 || receipt.Outcome != "updated" {
		t.Fatal("bad receipt")
	}
	var current client.Job
	if json.Unmarshal([]byte(invoke("jobs", "read", job)), &current) != nil || current.Progress.Summary != "-- literal progress\n<text>" || current.Progress.Next != "Next" || current.Brief != "Standing brief" || current.Notes.Items == nil || current.Checklist.Remaining == nil {
		t.Fatal("default detail not complete")
	}
	invoke("jobs", "update", job, "--expect-revision", "2", "--key", "clear-evidence", "--evidence=", "--blocker", "Blocked")
	invoke("jobs", "update", job, "--expect-revision", "3", "--key", "clear-summary", "--progress=", "--next=")
	if json.Unmarshal([]byte(invoke("jobs", "read", job)), &current) != nil || current.Progress.Summary != "" || current.Progress.Next != "" || current.Progress.Blocker != "Blocked" || len(current.Progress.Evidence) != 0 {
		t.Fatal("partial clear lost omitted blocker")
	}
	var noop client.JobReceipt
	if json.Unmarshal([]byte(invoke("jobs", "update", job, "--expect-revision", "4", "--key", "noop", "--blocker", "Blocked")), &noop) != nil || noop.Revision != 4 || noop.Outcome != "unchanged" {
		t.Fatal("noop changed revision")
	}
	var history client.Page[client.ProgressHistoryEntry]
	if json.Unmarshal([]byte(invoke("jobs", "progress-history", job, "--limit", "1")), &history) != nil || len(history.Items) != 1 || !history.HasMore || history.Items[0].JobRevision != 4 {
		t.Fatal("explicit archive first page")
	}
	if json.Unmarshal([]byte(invoke("jobs", "progress-history", job, "--limit", "1", "--cursor", history.Cursor)), &history) != nil || len(history.Items) != 1 || history.Items[0].JobRevision != 3 {
		t.Fatal("explicit continuation")
	}
	code, out, err := mutationInvoke(t, profiles, "builder", "jobs", "update", job, "--expect-revision", "1", "--key", "stale", "--progress", "stale")
	if code != cli.ExitConflict || out != "" || !strings.Contains(err, "revision_conflict") {
		t.Fatal("CAS refused incorrectly")
	}
	var closed client.JobReceipt
	if json.Unmarshal([]byte(invoke("jobs", "update", job, "--expect-revision", "4", "--key", "complete", "--status", "completed")), &closed) != nil || closed.Revision != 5 || closed.Outcome != "updated" {
		t.Fatal("status-only guarded update did not return revised receipt", closed)
	}
	if json.Unmarshal([]byte(invoke("jobs", "read", job)), &current) != nil || current.Status != "completed" || current.Progress.Blocker != "Blocked" {
		t.Fatal("status-only update lost prior progress or did not complete", current)
	}
	if f.resolverHit.Load() != 1 {
		t.Fatal("job operations contacted provider")
	}
}
func TestUnifiedJobArgumentsBeforeCredentials(t *testing.T) {
	base := []string{"jobs", "update", "job-one", "--key", "key", "--expect-revision", "1"}
	cases := [][]string{base, append(append([]string{}, base...), "--body", "obsolete"), append(append([]string{}, base...), "--evidence=", "--evidence", "proof"), append(append([]string{}, base...), "--progress", "bad\x00"), append(append([]string{}, base...), "--progress", "one", "--progress", "two"), {"jobs", "edit", "job-one"}, {"jobs", "checkpoint", "job-one"}, {"jobs", "checkpoint-latest", "job-one"}, {"jobs", "checkpoints", "job-one"}, {"jobs", "context", "job-one"}, {"jobs", "updates", "job-one"}, {"jobs", "progress-history", "job-one", "--limit", "101"}}
	for _, args := range cases {
		code, out, err := run(append([]string{"--profile", "absent", "--profiles-file", "/missing/profiles.json"}, args...), nil)
		if code != cli.ExitUsage || out != "" || !strings.Contains(err, "invalid_arguments") {
			t.Fatalf("invalid command reached credentials: %v %d %s", args, code, err)
		}
	}
}

func TestUnifiedJobCommandSharedDeadlineAndPrecancel(t *testing.T) {
	f := setupServiceFixture(t)
	project := f.project(t, "context-budget")
	worker := f.worker(t, project, "Bound")
	var reads atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			// Consume more than the elapsed-time assertion's slack to
			// distinguish a shared deadline from a fresh read budget.
			select {
			case <-time.After(1500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			f.handler.ServeHTTP(w, r)
			return
		}
		reads.Add(1)
		<-r.Context().Done()
	}))
	defer service.Close()
	path := mutationProfiles(t, f, service.URL, map[string][2]string{"bound": {project, worker}})
	// The ordinary CLI allows a separate bounded bootstrap and read. An
	// earlier caller deadline instead bounds the entire attempt.
	budget, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	args := []string{"--profiles-file", path, "--profile", "bound", "jobs", "read", "job-one"}
	var out, err bytes.Buffer
	started := time.Now()
	code := cli.RunContext(budget, args, nil, &out, &err)
	elapsed := time.Since(started)
	if code != cli.ExitCancelled || out.Len() != 0 || !strings.Contains(err.String(), "deadline_exceeded") || strings.Contains(err.String(), "outcome_unknown") || reads.Load() != 1 || elapsed < 4500*time.Millisecond || elapsed > 6*time.Second {
		t.Fatal(code, out.String(), err.String(), reads.Load(), elapsed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout, stderr bytes.Buffer
	code = cli.RunContext(ctx, []string{"--profiles-file", path, "--profile", "bound", "jobs", "read", "job-one"}, nil, &stdout, &stderr)
	if code != cli.ExitCancelled || stdout.Len() != 0 || reads.Load() != 1 {
		t.Fatal("canceled context connected", code, stderr.String())
	}
}

func TestUnifiedChecklistRemainsIndependentOfJobProgress(t *testing.T) {
	f := setupServiceFixture(t)
	project := f.project(t, "cli-progress")
	worker := f.worker(t, project, "Builder")
	job := f.call(t, "POST", "/api/v1/projects/"+project+"/jobs", f.admin, worker, map[string]any{"title": "Progress job", "brief": "Standing brief"})["id"].(string)
	service := httptest.NewServer(f.handler)
	defer service.Close()
	path := mutationProfiles(t, f, service.URL, map[string][2]string{"builder": {project, worker}})
	invoke := func(args ...string) string {
		t.Helper()
		code, out, err := mutationInvoke(t, path, "builder", args...)
		if code != cli.ExitSuccess || err != "" {
			t.Fatalf("progress CLI: %d %s %s", code, out, err)
		}
		return out
	}
	var checklist client.Checklist
	if json.Unmarshal([]byte(invoke("jobs", "checklist", job)), &checklist) != nil || checklist.Revision != 0 || checklist.Items == nil || checklist.JobRevision != 1 {
		t.Fatal("empty checklist not explicit")
	}
	items := `[{"id":"prove","text":"Run proof","done":false}]`
	input := filepath.Join(t.TempDir(), "items.json")
	if err := os.WriteFile(input, []byte(items), 0600); err != nil {
		t.Fatal(err)
	}
	set := []string{"jobs", "checklist-set", job, "--key", "plan-once", "--expect-revision", "1", "--expect-checklist-revision", "0", "--items-file", input}
	var setReceipt, setReplay client.ChecklistReceipt
	if json.Unmarshal([]byte(invoke(set...)), &setReceipt) != nil || setReceipt.Revision != 1 || setReceipt.Outcome != "updated" {
		t.Fatal("initial checklist replacement failed")
	}
	if json.Unmarshal([]byte(invoke(set...)), &setReplay) != nil || setReplay != setReceipt {
		t.Fatal("checklist retry added a revision")
	}
	if json.Unmarshal([]byte(invoke("jobs", "checklist", job)), &checklist) != nil || checklist.Revision != 1 || len(checklist.Items) != 1 || checklist.Items[0].Done || checklist.Items[0].ID != "prove" {
		t.Fatal("current checklist changed item identity/completion")
	}
	f.call(t, "PATCH", "/api/v1/projects/"+project+"/jobs/"+job, f.admin, worker, map[string]any{"expected_revision": 1, "status": "blocked"})
	code, out, err := mutationInvoke(t, path, "builder", "jobs", "checklist-set", job, "--key", "stale", "--expect-revision", "1", "--expect-checklist-revision", "1", "--items", items)
	if code != cli.ExitConflict || out != "" || !strings.Contains(err, "revision_conflict") {
		t.Fatal("stale brief guard did not surface")
	}
	completed := strings.Replace(items, "false", "true", 1)
	invoke("jobs", "checklist-set", job, "--key", "plan-done", "--expect-revision", "2", "--expect-checklist-revision", "1", "--items", completed)
	var history client.Page[client.ChecklistHistoryEntry]
	if json.Unmarshal([]byte(invoke("jobs", "checklist-history", job, "--limit", "1")), &history) != nil || len(history.Items) != 1 || !history.HasMore || history.Items[0].Revision != 2 || !history.Items[0].Items[0].Done || history.Items[0].JobRevision != 2 {
		t.Fatal("explicit checklist archive lost completion or captured brief revision")
	}
	if json.Unmarshal([]byte(invoke("jobs", "checklist-history", job, "--limit", "1", "--cursor", history.Cursor)), &history) != nil || len(history.Items) != 1 || history.HasMore || history.Items[0].Revision != 1 || history.Items[0].Items[0].Done {
		t.Fatal("checklist continuation lost old state")
	}
	var current client.Job
	if json.Unmarshal([]byte(invoke("jobs", "read", job)), &current) != nil || current.Brief != "Standing brief" || current.Revision != 2 || f.resolverHit.Load() != 1 {
		t.Fatal("progress changed standing brief/revision or performed provider work")
	}
}
