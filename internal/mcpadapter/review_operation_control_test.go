package mcpadapter_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

func TestReviewOperationControlSDKBoundWire(t *testing.T) {
	binding := localContext()
	id := "review_operation_" + strings.Repeat("a", 32)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": binding.InstanceID})
			return
		}
		requests.Add(1)
		var input client.ReviewOperationControl
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.ExpectedRevision != 3 || input.Action != "pause" || r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/"+binding.ProjectID+"/reviews/operations/"+id+"/control" || r.Header.Get("X-FC-Worker") != binding.WorkerID || r.Header.Get("X-FC-Instance") != binding.InstanceID || r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Idempotency-Key") != "pause-key" {
			t.Error("control lost explicit action, key or bound scope", input)
		}
		_ = json.NewEncoder(w).Encode(client.ReviewOperationControlReceipt{ID: id, State: "queued", Revision: 4, Paused: true})
	}))
	defer server.Close()
	bound := binding
	bound.ServerURL = server.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": bound}, credential(t)), "chosen")
	control := map[string]any{"operation_id": id, "expected_revision": 3, "action": "pause", "idempotency_key": "pause-key"}
	var receipt client.ReviewOperationControlReceipt
	decodeResult(t, call(t, session, "review_operation_control", control), &receipt)
	if receipt.ID != id || !receipt.Paused || receipt.Revision != 4 || requests.Load() != 1 {
		t.Fatal(receipt)
	}
}

func TestReviewOperationControlSDKStrictBeforeCredentials(t *testing.T) {
	binding := localContext()
	binding.ServerURL = "http://127.0.0.1:1"
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"alpha": binding}, "missing-private-token"), "alpha")
	id := "review_operation_" + strings.Repeat("a", 32)
	for _, raw := range []string{`{}`, `{"operation_id":"` + id + `","expected_revision":1,"action":"pause","idempotency_key":"x","worker_id":"other"}`, `{"operation_id":"` + id + `","expected_revision":null,"action":"pause","idempotency_key":"x"}`, `{"operation_id":"` + id + `","expected_revision":1,"action":"stop","idempotency_key":"x"}`, `{"operation_id":"` + id + `","expected_revision":1,"action":"pause","action":"resume","idempotency_key":"x"}`} {
		diagnosticResult(t, call(t, session, "review_operation_control", json.RawMessage(raw)), "invalid_arguments", false)
	}
	listed, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range listed.Tools {
		if tool.Name == "review_operation_control" {
			found = true
			if tool.Annotations == nil || tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint || tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
				t.Fatal("wrong control annotations")
			}
		}
	}
	if !found {
		t.Fatal("control missing discovery")
	}
}
