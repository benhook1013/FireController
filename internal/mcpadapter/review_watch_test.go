package mcpadapter_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/profile"
)

func TestReviewWatchSDKOfflineDiscoveryAndInvalidArguments(t *testing.T) {
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer service.Close()
	c := localContext()
	c.ServerURL = service.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"alpha": c}, "absent-private-token"), "alpha")
	listed, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range listed.Tools {
		if tool.Name != "wait_for_reviews" {
			continue
		}
		found = true
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
			t.Fatal("watch annotation implies provider work")
		}
		raw, _ := json.Marshal(tool.InputSchema)
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
			Additional bool                       `json:"additionalProperties"`
		}
		if json.Unmarshal(raw, &schema) != nil || len(schema.Properties) != 5 || len(schema.Required) != 0 || schema.Additional {
			t.Fatal(string(raw))
		}
		var wait struct{ Default, Maximum int }
		if json.Unmarshal(schema.Properties["wait_seconds"], &wait) != nil || wait.Default != 180 || wait.Maximum != 900 {
			t.Fatal("watch bounds not discoverable", string(raw))
		}
	}
	if !found {
		t.Fatal("watch tool not advertised")
	}
	for _, bad := range []any{map[string]any{"limit": 0}, map[string]any{"after": ""}, map[string]any{"wait_seconds": 901}, map[string]any{"project_id": "foreign"}, json.RawMessage(`{"limit":null}`), json.RawMessage(`{"limit":1,"limit":2}`), json.RawMessage(`{"After":"wrong-case"}`)} {
		errorResult(t, call(t, session, "wait_for_reviews", bad), "invalid_arguments")
	}
	if requests.Load() != 0 {
		t.Fatal("discovery/invalid arguments read credentials or contacted service")
	}
}
