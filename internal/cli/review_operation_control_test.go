package cli_test

import (
	"context"
	"encoding/json"
	"github.com/benhook1013/FireController/internal/cli"
	"github.com/benhook1013/FireController/internal/client"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReviewOperationControlCLIBoundWire(t *testing.T) {
	id := "review_operation_" + strings.Repeat("a", 32)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": wireInstance})
			return
		}
		requests.Add(1)
		var input client.ReviewOperationControl
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.ExpectedRevision != 3 || input.Action != "pause" || r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/"+wireProject+"/reviews/operations/"+id+"/control" || r.Header.Get("X-FC-Worker") != wireWorker || r.Header.Get("X-FC-Instance") != wireInstance || r.Header.Get("Authorization") != "Bearer "+wireToken || r.Header.Get("Idempotency-Key") != "pause-key" {
			t.Error("control lost explicit action, key or bound scope", input)
		}
		_ = json.NewEncoder(w).Encode(client.ReviewOperationControlReceipt{ID: id, State: "queued", Revision: 4, Paused: true})
	}))
	defer server.Close()
	code, stdout, stderr := mutationInvoke(t, wireCLIProfile(t, server.URL), "chosen", "reviews", "operation-control", id, "--action", "pause", "--expect-revision", "3", "--key", "pause-key")
	var receipt client.ReviewOperationControlReceipt
	if code != 0 || stderr != "" || json.Unmarshal([]byte(stdout), &receipt) != nil || receipt.ID != id || !receipt.Paused || receipt.Revision != 4 || requests.Load() != 1 {
		t.Fatal(code, stdout, stderr)
	}
}

func TestReviewOperationControlCLIHelpAndMalformedOffline(t *testing.T) {
	id := "review_operation_" + strings.Repeat("a", 32)
	for _, args := range [][]string{{"reviews", "operation-control", "--help"}, {"help", "reviews", "operation-control"}} {
		code, out, stderr := mutationInvoke(t, "/missing/private-profiles", "absent", args...)
		if code != 0 || stderr != "" || !strings.Contains(out, "undispatched") || !strings.Contains(out, "--expect-revision") || !strings.Contains(out, "docs/retained-review-quota-controls.md") {
			t.Fatal(code, out, stderr)
		}
	}
	for _, extra := range [][]string{{id, "--action", "pause", "--expect-revision", "1"}, {id, "--action", "stop", "--expect-revision", "1", "--key", "x"}, {id, "--action", "pause", "--expect-revision", "01", "--key", "x"}, {id, "--action", "pause", "--expect-revision", "1", "--key", "x", "--worker", "other"}, {id, "--action", "pause", "--action", "resume", "--expect-revision", "1", "--key", "x"}} {
		args := append([]string{"reviews", "operation-control"}, extra...)
		code, out, stderr := mutationInvoke(t, "/missing/private-profiles", "absent", args...)
		if code != cli.ExitUsage || out != "" || !strings.Contains(stderr, "invalid_arguments") {
			t.Fatal(code, out, stderr)
		}
	}
}

func TestReviewControlOutputFailureRetainsSameKeyRecovery(t *testing.T) {
	f, project, worker := reviewExecutionFixture(t)
	server := httptest.NewServer(f.handler)
	defer server.Close()
	profiles := mutationProfiles(t, f, server.URL, map[string][2]string{"builder": {project, worker}})
	code, out, stderr := mutationInvoke(t, profiles, "builder", reviewRequestArgs()...)
	var queued struct {
		ID string `json:"id"`
	}
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &queued) != nil {
		t.Fatal(code, out, stderr)
	}
	args := []string{"--profiles-file", profiles, "--profile", "builder", "reviews", "operation-control", queued.ID, "--action", "pause", "--expect-revision", "1", "--key", "original-control-key"}
	var diagnostic strings.Builder
	code = cli.RunContext(context.Background(), args, map[string]string{}, roundFailWriter{}, &diagnostic)
	if code != cli.ExitConfig || !strings.Contains(diagnostic.String(), `"outcome_unknown":true`) || !strings.Contains(diagnostic.String(), "exact same key") {
		t.Fatal(code, diagnostic.String())
	}
	code, out, stderr = mutationInvoke(t, profiles, "builder", args[4:]...)
	var receipt client.ReviewOperationControlReceipt
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &receipt) != nil || !receipt.Paused || receipt.Revision != 2 {
		t.Fatal("same-key recovery changed effect", code, out, stderr)
	}
}
