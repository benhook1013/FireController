package client_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

func sampleCIAssessment() client.ReviewSourceCIAssessment {
	source := sampleSourceObservation()
	return client.ReviewSourceCIAssessment{ProjectID: "project-one", RefreshID: sourceRefreshID, Source: "observed_ci", ConfigurationRevision: 1, SourceObservedAt: source.ObservedAt, EvaluatedAt: source.ObservedAt, Target: source, State: "satisfied", Selection: "head", SelectedCommitSHA: source.HeadSHA, MergeState: "conflicting", ObservedAt: source.ObservedAt, Required: 1, Satisfied: 1}
}

func TestReviewCILocalReadRejectsContradictoryOrCrossScopeFacts(t *testing.T) {
	var response atomic.Value
	var calls atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/projects/project-one/reviews/source/2/ci" || r.URL.RawQuery != "" || r.Header.Get("Prefer") != "" {
			t.Error("CI read changed route or requested remote refresh")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response.Load().(string)))
	}))
	defer service.Close()
	c := newClient(t, service)
	valid, _ := json.Marshal(sampleCIAssessment())
	response.Store(string(valid))
	if got, err := c.ReviewSourceCIAssessment(t.Context(), 2); err != nil || got.State != "satisfied" || calls.Load() != 1 {
		t.Fatal(got, err, calls.Load())
	}
	mutations := map[string]func(map[string]any){
		"wrong project":         func(v map[string]any) { v["project_id"] = "other" },
		"wrong pull":            func(v map[string]any) { v["target"].(map[string]any)["pull_number"] = 3 },
		"wrong commit":          func(v map[string]any) { v["selected_commit_sha"] = strings.Repeat("c", 40) },
		"wrong count":           func(v map[string]any) { v["required"] = 2 },
		"false pass":            func(v map[string]any) { v["satisfied"] = 0; v["pending"] = 1 },
		"unknown field":         func(v map[string]any) { v["raw_provider_capture"] = "private" },
		"missing count":         func(v map[string]any) { delete(v, "failed") },
		"null state":            func(v map[string]any) { v["state"] = nil },
		"malformed observation": func(v map[string]any) { v["observed_at"] = "not-a-time" },
		"zero revision pass":    func(v map[string]any) { v["configuration_revision"] = 0 },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			var value map[string]any
			_ = json.Unmarshal(valid, &value)
			mutate(value)
			body, _ := json.Marshal(value)
			response.Store(string(body))
			_, err := c.ReviewSourceCIAssessment(t.Context(), 2)
			checkError(t, err, "invalid_response")
		})
	}
}

func TestReviewCIRefreshPreservesOptionAndRejectsMismatchedOutcome(t *testing.T) {
	var include atomic.Bool
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		var request map[string]any
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&request) != nil || request["include_ci"] != true || r.Header.Get("Prefer") != "wait=2" {
			t.Error("CI option or selected wait lost")
		}
		w.Header().Set("Content-Type", "application/json")
		operation := sampleSourceOperation()
		operation.IncludeCI = include.Load()
		if operation.IncludeCI {
			summary := client.ReviewSourceCISummary{State: "satisfied", Selection: "head", SelectedCommitSHA: operation.HeadSHA, MergeState: "conflicting", ObservedAt: operation.UpdatedAt, Required: 1, Satisfied: 1}
			operation.CI = &summary
		}
		_ = json.NewEncoder(w).Encode(operation)
	}))
	defer service.Close()
	c := newClient(t, service)
	request := client.ReviewSourceRequest{ExpectedConfigurationRevision: 1, PullNumber: 2, HeadSHA: strings.Repeat("a", 40), IncludeCI: true}
	include.Store(true)
	if got, err := c.RefreshReviewSource(t.Context(), "explicit-ci", request, 2); err != nil || got.Operation == nil || got.Operation.CI == nil {
		t.Fatal(got, err)
	}
	include.Store(false)
	_, err := c.RefreshReviewSource(t.Context(), "explicit-ci", request, 2)
	checkError(t, err, "invalid_response")
}

func TestReviewCIRetainedClockRollbackDoesNotChangeApplicability(t *testing.T) {
	value := sampleCIAssessment()
	value.ObservedAt = "2099-01-02T00:00:00Z"
	value.SourceObservedAt = "2099-01-03T00:00:00Z"
	value.Target.ObservedAt = value.SourceObservedAt
	value.EvaluatedAt = "2026-01-01T00:00:00Z"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		write(w, 200, value)
	}))
	defer server.Close()
	c := newClient(t, server)
	got, err := c.ReviewSourceCIAssessment(t.Context(), 2)
	if err != nil || got.ObservedAt != value.ObservedAt || got.EvaluatedAt != value.EvaluatedAt || got.State != "satisfied" {
		t.Fatal("retained observation became unreadable after clock rollback", got, err)
	}
}

func TestReviewCIMismatchCapabilityReadAndAgentProjection(t *testing.T) {
	value := sampleCIAssessment()
	value.State, value.Reason, value.Selection, value.SelectedCommitSHA, value.MergeState = "unproven", "ci_merge_base_mismatch", "", "", "unproven"
	value.Required, value.Satisfied = 0, 0
	value.MergeBaseMismatch = &client.CIMergeBaseMismatch{PRBaseSHA: value.Target.BaseSHA, LiveBaseSHA: strings.Repeat("d", 40), MergeSHA: strings.Repeat("e", 40), MergeBaseParentSHA: value.Target.BaseSHA}
	var response atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		if r.Method != "GET" || r.URL.Path != "/api/v1/projects/project-one/reviews/source/2/ci" || len(r.Header.Values("X-FC-CI-Watch")) != 1 || r.Header.Get("X-FC-CI-Watch") != "change-v3" || r.Header.Get("Prefer") != "" || r.Header.Get("X-FC-CI-Workflow-Details") != "" {
			t.Error("assessment capability changed scope or wait semantics")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(response.Load().([]byte))
	}))
	defer server.Close()
	c := newClient(t, server)
	for _, diagnostics := range []bool{false, true} {
		if diagnostics {
			checks := []client.ReviewCIContext{}
			value.Checks = &checks
		}
		valid, _ := json.Marshal(value)
		response.Store(valid)
		read := c.ReviewSourceCIAssessment
		if diagnostics {
			read = c.ReviewSourceCIDiagnostics
		}
		got, err := read(t.Context(), 2)
		if err != nil || got.MergeBaseMismatch == nil {
			t.Fatal(got, err)
		}
		agent := client.AgentReviewCI(got)
		for _, sha := range []string{value.MergeBaseMismatch.PRBaseSHA, value.MergeBaseMismatch.LiveBaseSHA, value.MergeBaseMismatch.MergeSHA, value.MergeBaseMismatch.MergeBaseParentSHA} {
			if agent.Diagnostic == nil || !strings.Contains(agent.Diagnostic.Explanation, sha) {
				t.Fatal("agent lost exact facts", agent)
			}
		}
		for name, mutate := range map[string]func(map[string]any){
			"legacy mismatch claims a head selection": func(m map[string]any) {
				delete(m, "merge_base_mismatch")
				m["selection"], m["selected_commit_sha"] = "head", value.Target.HeadSHA
			},
			"wrong base": func(m map[string]any) {
				m["merge_base_mismatch"].(map[string]any)["pr_base_sha"] = strings.Repeat("f", 40)
			},
			"same parent": func(m map[string]any) {
				m["merge_base_mismatch"].(map[string]any)["live_base_sha"] = value.Target.BaseSHA
			},
			"malformed sha":        func(m map[string]any) { m["merge_base_mismatch"].(map[string]any)["merge_sha"] = "private" },
			"unknown nested field": func(m map[string]any) { m["merge_base_mismatch"].(map[string]any)["raw_capture"] = "private" },
			"wrong project":        func(m map[string]any) { m["project_id"] = "other" },
			"wrong pull":           func(m map[string]any) { m["target"].(map[string]any)["pull_number"] = 3 },
			"wrong reason":         func(m map[string]any) { m["reason"] = "ci_merge_pending" },
		} {
			t.Run(name, func(t *testing.T) {
				var m map[string]any
				_ = json.Unmarshal(valid, &m)
				mutate(m)
				body, _ := json.Marshal(m)
				response.Store(body)
				_, err := read(t.Context(), 2)
				checkError(t, err, "invalid_response")
			})
		}
		// Older services may omit the optional facts without a watch acknowledgement.
		valueWithoutFacts := value
		valueWithoutFacts.MergeBaseMismatch = nil
		legacy, _ := json.Marshal(valueWithoutFacts)
		response.Store(legacy)
		if got, err := read(t.Context(), 2); err != nil || got.MergeBaseMismatch != nil {
			t.Fatal("legacy read compatibility lost", got, err)
		}
	}
}
