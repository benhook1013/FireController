package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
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
		if code != 0 || stderr != "" || !strings.Contains(out, "undispatched") || !strings.Contains(out, "--expect-revision") {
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
