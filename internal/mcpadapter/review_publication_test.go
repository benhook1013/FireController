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

func TestReviewCheckpointMCPBoundWire(t *testing.T) {
	binding := localContext()
	evidence := "review_evidence_" + strings.Repeat("a", 32)
	id := "review_publication_" + strings.Repeat("b", 32)
	var posts atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": binding.InstanceID})
			return
		}
		posts.Add(1)
		var input client.ReviewCheckpointRequest
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.EvidenceID != evidence || input.ExpectedRevision != 2 || r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/"+binding.ProjectID+"/reviews/publications" || r.Header.Get("X-FC-Worker") != binding.WorkerID || r.Header.Get("Idempotency-Key") != "checkpoint-once" || r.Header.Get("Prefer") != "wait=0" {
			t.Error("checkpoint lost bound source, revision, key or wait", input)
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(client.ReviewRequestReceipt{ID: id, State: "queued", Revision: 1})
	}))
	defer service.Close()
	bound := binding
	bound.ServerURL = service.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": bound}, credential(t)), "chosen")
	args := map[string]any{"evidence_id": evidence, "idempotency_key": "checkpoint-once", "expected_revision": 2, "wait_seconds": 0}
	var receipt client.ReviewRequestReceipt
	decodeResult(t, call(t, session, "review_checkpoint_publish", args), &receipt)
	if posts.Load() != 1 || receipt.ID != id || receipt.State != "queued" {
		t.Fatal(receipt)
	}
}

func TestReviewCheckpointMCPDiscoveryAndInvalidBeforeCredentials(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	binding := localContext()
	binding.ServerURL = srv.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": binding}, "missing-checkpoint-token"), "chosen")
	tools, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"review_checkpoint_publish": 4, "review_checkpoint_read": 1, "review_checkpoint_recover": 5}
	reads, writes := 0, 0
	for _, tool := range tools.Tools {
		n, ok := want[tool.Name]
		if !ok {
			continue
		}
		delete(want, tool.Name)
		if tool.Annotations.ReadOnlyHint {
			reads++
		} else {
			writes++
		}
		var shape struct {
			Properties map[string]any
			Required   []string
			Additional bool `json:"additionalProperties"`
		}
		raw, _ := json.Marshal(tool.InputSchema)
		write := tool.Name != "review_checkpoint_read"
		required := 3
		if !write {
			required = 1
		}
		if json.Unmarshal(raw, &shape) != nil || len(shape.Properties) != n || len(shape.Required) != required || shape.Additional || tool.Annotations.ReadOnlyHint == write || tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint != write || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint || !tool.Annotations.IdempotentHint {
			t.Fatal("incorrect checkpoint schema/effects", tool.Name)
		}
	}
	if len(want) != 0 || reads != 1 || writes != 2 {
		t.Fatal("discovery totals wrong", want, reads, writes)
	}
	id := "review_publication_" + strings.Repeat("a", 32)
	evidence := "review_evidence_" + strings.Repeat("a", 32)
	for name, args := range map[string]map[string]any{"review_checkpoint_publish": {"evidence_id": evidence, "expected_revision": 0, "idempotency_key": "key"}, "review_checkpoint_read": {"publication_id": id}, "review_checkpoint_recover": {"publication_id": id, "expected_revision": 1, "idempotency_key": "key"}} {
		bad := func(v any) { t.Helper(); diagnosticResult(t, call(t, session, name, v), "invalid_arguments", false) }
		for field := range args {
			copy := map[string]any{}
			for k, v := range args {
				if k != field {
					copy[k] = v
				}
			}
			bad(copy)
			copy[field] = nil
			bad(copy)
		}
		for _, field := range []string{"profile", "project_id", "worker_id", "extra"} {
			copy := map[string]any{}
			for k, v := range args {
				copy[k] = v
			}
			copy[field] = "foreign"
			bad(copy)
		}
		if name != "review_checkpoint_read" {
			for _, v := range []any{nil, -1, 901, 1.5, "2"} {
				copy := map[string]any{}
				for k, x := range args {
					copy[k] = x
				}
				copy["wait_seconds"] = v
				bad(copy)
			}
		}
		if name == "review_checkpoint_recover" {
			for _, v := range []any{nil, 1, "true"} {
				copy := map[string]any{}
				for k, x := range args {
					copy[k] = x
				}
				copy["retry_unposted"] = v
				bad(copy)
			}
		}
		data, _ := json.Marshal(args)
		for field := range args {
			bad(json.RawMessage(strings.Replace(string(data), `"`+field+`":`, `"`+strings.ToUpper(field)+`":`, 1)))
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid checkpoint args accessed credentials/HTTP")
	}
}
