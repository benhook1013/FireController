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

func TestReviewBatchMCPDiscoveryAndPreConnectionValidation(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()
	c := localContext()
	c.ServerURL = server.URL
	path := profiles(t, map[string]profile.Context{"batch": c}, "missing-private-credential")
	session := reviewControlsStdio(t, path, "batch")
	listed, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, tool := range listed.Tools {
		if tool.Name != "review_findings_decide" && tool.Name != "review_findings_fix" {
			continue
		}
		found++
		a := tool.Annotations
		if a == nil || a.ReadOnlyHint || !a.IdempotentHint || a.DestructiveHint == nil || !*a.DestructiveHint || a.OpenWorldHint == nil || *a.OpenWorldHint {
			t.Fatal("batch annotations changed authority", a)
		}
		encoded, _ := json.Marshal(tool.InputSchema)
		if !strings.Contains(string(encoded), `"maxItems":100`) || !strings.Contains(string(encoded), `"additionalProperties":false`) {
			t.Fatal("batch schema missing explicit bounded items")
		}
	}
	if found != 2 {
		t.Fatal("batch tools missing", found)
	}
	base := map[string]any{"evidence_id": "review_evidence_" + strings.Repeat("a", 32), "idempotency_key": "explicit", "expected_revision": 0, "items": []any{map[string]any{"finding": 0, "disposition": "accepted", "reason": "Explicit selected reason"}}}
	for _, items := range []any{nil, []any{}, []any{nil}, []any{map[string]any{"disposition": "accepted", "reason": "No selected index"}}, []any{map[string]any{"finding": 0, "disposition": "accepted", "reason": "Reason", "expected_route_revision": nil}}, []any{map[string]any{"finding": 0, "disposition": "accepted", "reason": "Reason"}, map[string]any{"finding": 0, "disposition": "rejected", "reason": "Reason"}}} {
		args := map[string]any{}
		for k, v := range base {
			args[k] = v
		}
		args["items"] = items
		diagnosticResult(t, call(t, session, "review_findings_decide", args), "invalid_arguments", false)
	}
	diagnosticResult(t, call(t, session, "review_findings_fix", map[string]any{"evidence_id": base["evidence_id"], "idempotency_key": "explicit", "expected_revision": 0, "items": []any{map[string]any{"finding": 0, "fix_sha": strings.Repeat("a", 40), "proof_note": "Proof"}}}), "invalid_arguments", false)
	if requests.Load() != 0 {
		t.Fatal("malformed batch reached credentials/network", requests.Load())
	}
}

func TestReviewBatchMCPKeepsExplicitItemsInOneBoundRequest(t *testing.T) {
	binding := localContext()
	id := "review_evidence_" + strings.Repeat("a", 32)
	var posts atomic.Int64
	// Escaped reasons previously exceeded the stdio frame ceiling. Keep the
	// real SDK/transport proof while the owner tests cover atomic finalization.
	reason := strings.Repeat("<", 2048)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": binding.InstanceID})
			return
		}
		posts.Add(1)
		var input client.ReviewDecisionBatchRequest
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.ExpectedRevision != 2 || len(input.Items) != 100 || r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/"+binding.ProjectID+"/reviews/evidence/"+id+"/decisions/batch" || r.Header.Get("X-FC-Worker") != binding.WorkerID || r.Header.Get("Idempotency-Key") != "large-selected-body" {
			t.Error("batch lost exact scope, key, revision or item count")
		}
		for i, item := range input.Items {
			if item.Finding != int64(i) || item.Reason != reason || item.Disposition != "accepted" {
				t.Error("batch changed a selected item", i)
				break
			}
		}
		_ = json.NewEncoder(w).Encode(client.ReviewControlReceipt{ID: id, State: "adjudicated_batch", Revision: 3})
	}))
	defer server.Close()
	bound := binding
	bound.ServerURL = server.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": bound}, credential(t)), "chosen")
	items := make([]any, 100)
	for i := range items {
		items[i] = map[string]any{"finding": i, "disposition": "accepted", "reason": reason}
	}
	args := map[string]any{"evidence_id": id, "idempotency_key": "large-selected-body", "expected_revision": 2, "items": items}
	wire, err := json.Marshal(args)
	if err != nil || len(wire) <= 400<<10 {
		t.Fatal("fixture did not exercise the escaped stdio envelope", err)
	}
	var receipt client.ReviewControlReceipt
	decodeResult(t, call(t, session, "review_findings_decide", args), &receipt)
	if posts.Load() != 1 || receipt.ID != id || receipt.State != "adjudicated_batch" || receipt.Revision != 3 {
		t.Fatal(receipt)
	}
}
