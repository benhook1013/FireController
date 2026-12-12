package mcpadapter_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

// The API deliberately supports a combined 384 KiB encoded patch. This is a
// real public-handler/SDK comparison, rather than a parser-only budget test.
func TestCombinedJobPatchAcrossClients(t *testing.T) {
	f := mutationFixture(t)
	service := httptest.NewServer(f.handler)
	defer service.Close()
	binding := profile.Context{Profile: "chosen", ServerURL: service.URL, InstanceID: f.store.InstanceID(), ProjectID: f.project, WorkerID: f.sender}
	path := profiles(t, map[string]profile.Context{"chosen": binding}, f.credential)
	session := reviewControlsStdio(t, path, "chosen")
	var job client.JobReceipt
	decodeResult(t, call(t, session, "jobs_create", map[string]any{"idempotency_key": "fresh-combined-create", "title": "Combined text editing"}), &job)
	brief, summary, next := strings.Repeat("<", 32<<10), strings.Repeat("<", 8<<10), strings.Repeat("<", 8<<10)
	directory := t.TempDir()
	privateFile := func(name, content string) string {
		t.Helper()
		file := filepath.Join(directory, name)
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	update := func(revision, key string, flags ...string) client.JobReceipt {
		t.Helper()
		args := []string{"--profiles-file", path, "--profile", "chosen", "jobs", "update", job.ID, "--expect-revision", revision, "--key", key}
		var out, diagnostic bytes.Buffer
		code := cli.Run(append(args, flags...), nil, &out, &diagnostic)
		if code != cli.ExitSuccess || diagnostic.Len() != 0 {
			t.Fatalf("CLI update at revision %s failed: code=%d diagnostic=%s", revision, code, &diagnostic)
		}
		var receipt client.JobReceipt
		if json.Unmarshal(out.Bytes(), &receipt) != nil || receipt.ID != job.ID {
			t.Fatal("CLI update did not return a receipt for the job")
		}
		return receipt
	}
	const key = "fresh-combined-write"
	receipt := update("1", key, "--brief-file", privateFile("brief.md", brief), "--progress-file", privateFile("summary.md", summary), "--next-file", privateFile("next.md", next))
	if receipt.Revision != 2 {
		t.Fatal("CLI did not commit one patch")
	}
	const laterTitle = "Later title"
	if later := update("2", "later-title", "--title", laterTitle); later.Revision != 3 {
		t.Fatal("later CLI edit did not advance the job revision")
	}
	patch := map[string]any{
		"expected_revision": 1, "brief": brief,
		"progress": map[string]any{"summary": summary, "next": next},
	}
	body, err := json.Marshal(patch)
	if err != nil || len(body) <= 256<<10 || len(body) > 384<<10 {
		t.Fatalf("combined encoded fixture outside documented API bound: bytes=%d err=%v", len(body), err)
	}
	patch["job_id"], patch["idempotency_key"] = job.ID, key
	encoded, err := json.Marshal(patch)
	if err != nil {
		t.Fatal(err)
	}
	// Both SDK argument forms must recover the original receipt after a later edit.
	for _, input := range []struct {
		name string
		args any
	}{{"sdk-map", patch}, {"escaped-json", json.RawMessage(encoded)}} {
		t.Run(input.name, func(t *testing.T) {
			var replay client.JobReceipt
			decodeResult(t, call(t, session, "job_update", input.args), &replay)
			if replay != receipt {
				t.Fatal("cross-client exact replay changed receipt")
			}
		})
	}
	var current client.Job
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &current)
	if current.Revision != 3 || current.Title != laterTitle || current.Brief != brief || current.Progress.Summary != summary || current.Progress.Next != next {
		t.Fatal("exact recovery changed the later title or combined content")
	}
	// The larger transport budget must not widen other mutation parsers or
	// admit a larger job body. All refusals leave this session usable.
	for _, invalid := range []struct {
		tool string
		body string
	}{
		{"jobs_create", `{"idempotency_key":"oversize-create","title":"Bounded","brief":"` + strings.Repeat("x", 256<<10) + `"}`},
		{"job_update", `{"job_id":"` + job.ID + `","idempotency_key":"oversize-patch","expected_revision":3,"brief":"` + strings.Repeat("x", client.JobPatchMaxEncodedBytes) + `"}`},
	} {
		errorResult(t, call(t, session, invalid.tool, json.RawMessage(invalid.body)), "invalid_arguments")
	}
	var afterRefusal client.Job
	decodeResult(t, call(t, session, "job_read", map[string]any{"job_id": job.ID}), &afterRefusal)
	if !reflect.DeepEqual(current, afterRefusal) {
		t.Fatal("oversized inputs changed durable state")
	}
	if _, err := client.DecodeJobPatch(append(bytes.Repeat([]byte(" "), client.JobPatchMaxEncodedBytes), []byte(`{"expected_revision":3,"status":"parked"}`)...)); err == nil {
		t.Fatal("job decoder admitted an above-contract encoded body")
	}
}
