package mcpadapter_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

func TestProjectMapPartialToolSDKExplicitPatchWithoutHiddenRead(t *testing.T) {
	binding := localContext()
	var calls atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": binding.InstanceID})
			return
		}
		calls.Add(1)
		var input map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&input) != nil || len(input) != 2 || string(input["expected_revision"]) != "2" || string(input["changes"]) != `{"description":""}` || r.Method != http.MethodPatch || r.URL.Path != "/api/v1/projects/"+binding.ProjectID+"/map/entries/entry-one" || r.Header.Get("X-FC-Worker") != binding.WorkerID || r.Header.Get("Idempotency-Key") != "clear" {
			t.Error("partial update performed a hidden read or changed bound patch", input)
		}
		_ = json.NewEncoder(w).Encode(client.ProjectMapReceipt{ID: "entry-one", Revision: 3, Outcome: "updated"})
	}))
	defer service.Close()
	bound := binding
	bound.ServerURL = service.URL
	session := connect(t, adapter(t, profiles(t, map[string]profile.Context{"chosen": bound}, credential(t)), "chosen"), "")
	catalog, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range catalog.Tools {
		if tool.Name == "map_entry_update" {
			found = true
			a := tool.Annotations
			if a == nil || a.ReadOnlyHint || !a.IdempotentHint || a.DestructiveHint == nil || !*a.DestructiveHint || a.OpenWorldHint == nil || *a.OpenWorldHint {
				t.Fatal("wrong partial mutation effects")
			}
		}
	}
	if !found {
		t.Fatal("partial update missing from discovery")
	}
	diagnosticResult(t, call(t, session, "map_entry_update", map[string]any{"entry_id": "entry-one", "expected_revision": 2, "idempotency_key": "bad", "changes": map[string]any{"state": nil}}), "invalid_arguments", false)
	var receipt client.ProjectMapReceipt
	decodeResult(t, call(t, session, "map_entry_update", map[string]any{"entry_id": "entry-one", "expected_revision": 2, "idempotency_key": "clear", "changes": map[string]any{"description": ""}}), &receipt)
	if receipt.ID != "entry-one" || receipt.Revision != 3 || calls.Load() != 1 {
		t.Fatal(receipt)
	}
}
