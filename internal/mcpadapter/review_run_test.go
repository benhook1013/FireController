package mcpadapter_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/profile"
)

func TestReviewStartMCPStrictArgumentsAndDiscovery(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()
	binding := localContext()
	binding.ServerURL = server.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": binding}, "missing-selection-credential"), "chosen")
	listed, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tool := range listed.Tools {
		if tool.Name != "review_start" && tool.Name != "review_selection_read" {
			continue
		}
		seen[tool.Name] = true
		write := tool.Name == "review_start"
		a := tool.Annotations
		if a == nil || a.ReadOnlyHint == write || !a.IdempotentHint || a.DestructiveHint == nil || *a.DestructiveHint || a.OpenWorldHint == nil || *a.OpenWorldHint != write {
			t.Fatal("selection effects incorrectly advertised", tool.Name)
		}
	}
	if len(seen) != 2 {
		t.Fatal("selection tools missing")
	}
	for name, rows := range map[string][]string{
		"review_start":          {`{}`, `null`, `[]`, `{"channel":"cli"}`, `{"channel":"cli","idempotency_key":"once","expected_pull_number":null}`, `{"channel":"cli","idempotency_key":"once","expected_configuration_revision":0}`, `{"channel":"cli","idempotency_key":"once","expected_configuration_revision":9223372036854775807}`, `{"channel":"cli","idempotency_key":"once","expected_pull_number":1.5}`, `{"channel":"cli","idempotency_key":"once","wait_seconds":901}`, `{"channel":"cli","idempotency_key":"once","channel":"hosted"}`, `{"channel":"cli","idempotency_key":"once","worker_id":"other"}`, `{"channel":"CLI","idempotency_key":"once"}`},
		"review_selection_read": {`{}`, `{"selection_id":"review_run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, `{"selection_id":"review_selection_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","wait_seconds":-1}`, `{"selection_id":"review_selection_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","project_id":"other"}`},
	} {
		for _, raw := range rows {
			diagnosticResult(t, call(t, session, name, json.RawMessage(raw)), "invalid_arguments", false)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid selection arguments loaded credentials or contacted service")
	}
}

func TestReviewSelectionMCPSourceHoldExplainsOriginalReadOnlyResult(t *testing.T) {
	binding := localContext()
	value := client.ReviewRunState{Selection: client.ReviewRunSelection{ID: "review_selection_" + strings.Repeat("a", 32), ProjectID: binding.ProjectID, ActorID: "principal_original", WorkerID: binding.WorkerID, Channel: "cli", ConfigurationRevision: 7, PolicyRevision: 2, ExpectedPullNumber: 3365, State: "held", Reason: "source_unavailable", Revision: 3, CreatedAt: "2026-10-18T01:00:00Z", UpdatedAt: "2026-10-18T01:01:00Z"}}
	var reads, unexpected atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" && r.Method == "GET" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": binding.InstanceID})
			return
		}
		if r.Method != "GET" || r.URL.Path != "/api/v1/projects/"+binding.ProjectID+"/reviews/selections/"+value.Selection.ID || r.Header.Get("Prefer") != "wait=0" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-FC-Worker") != binding.WorkerID {
			unexpected.Add(1)
			w.WriteHeader(500)
			return
		}
		reads.Add(1)
		_ = json.NewEncoder(w).Encode(value)
	}))
	defer service.Close()
	binding.ServerURL = service.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": binding}, credential(t)), "chosen")
	var out client.ReviewSelectionOutput
	decodeResult(t, call(t, session, "review_selection_read", map[string]any{"selection_id": value.Selection.ID}), &out)
	if !reflect.DeepEqual(out.ReviewRunState, value) || out.Operation != nil || out.Diagnostic == nil || !strings.Contains(out.Diagnostic.Explanation, "did not retain its exact failure cause") || !strings.Contains(out.Diagnostic.NextAction, "old key replays") || reads.Load() != 1 || unexpected.Load() != 0 {
		t.Fatal("SDK hold invented cause, changed facts or requested work", out)
	}
}

func boundedPositiveReviewWait(t *testing.T, preference string) bool {
	t.Helper()
	seconds, err := strconv.Atoi(strings.TrimPrefix(preference, "wait="))
	if !strings.HasPrefix(preference, "wait=") || err != nil || seconds < 0 || seconds > 50 {
		t.Error("invalid bounded review wait", preference)
		return false
	}
	return seconds > 0
}
