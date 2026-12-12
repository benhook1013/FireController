package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
)

const cliSelectionID = "review_selection_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestReviewRunCLIInvalidBeforeCredentials(t *testing.T) {
	base := []string{"reviews", "start", "--channel", "cli", "--key", "selection-once"}
	cases := [][]string{{"reviews", "start"}, {"reviews", "start", "--channel", "cli"}, {"reviews", "start", "--channel", "other", "--key", "key"}, {"reviews", "run-read"}, {"reviews", "run-read", "--selection-id", "bad"}, {"reviews", "run-read", "--selection-id", cliSelectionID, "--key", "forbidden"}}
	for _, suffix := range [][]string{{"--expect-pr", "0"}, {"--expect-pr", "02"}, {"--expect-pr", "2147483648"}, {"--expected-configuration-revision", "0"}, {"--expected-configuration-revision", "+1"}, {"--expected-configuration-revision", "9223372036854775807"}, {"--wait-seconds", "-1"}, {"--wait-seconds", "901"}, {"--wait-seconds", "00"}, {"--wait-seconds", "0", "--wait-seconds", "1"}, {"--channel", "hosted"}, {"--worker", "other"}, {"--head", strings.Repeat("a", 40)}, {"--snapshot", "snapshot"}, {"unexpected"}} {
		cases = append(cases, append(append([]string{}, base...), suffix...))
	}
	for _, args := range cases {
		code, out, stderr := run(append([]string{"--profiles-file", "/missing/selection-profiles"}, args...), map[string]string{"FC_PROFILE": "missing"})
		if code != cli.ExitUsage || out != "" || !strings.Contains(stderr, "invalid_arguments") {
			t.Fatal("invalid selection reached credentials", args, code, stderr)
		}
	}
}

func TestReviewRunCLIUsefulDefaultWaitAndPreservedHistoricalRead(t *testing.T) {
	f := setupServiceFixture(t)
	project := f.project(t, "selection-wire")
	worker := f.worker(t, project, "Builder")
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": f.store.InstanceID()})
			return
		}
		if r.Header.Get("X-FC-Worker") != worker || r.Header.Get("X-FC-Instance") != f.store.InstanceID() {
			t.Error("lost context")
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			posts.Add(1)
			if r.Header.Get("Prefer") != "wait=2" || r.Header.Get("Idempotency-Key") != "minimal-selection" {
				t.Error("default wait/key changed")
			}
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["channel"] != "hosted" {
				t.Error("optional assertions were invented")
			}
			_ = json.NewEncoder(w).Encode(client.ReviewRunState{Selection: client.ReviewRunSelection{ID: cliSelectionID, ProjectID: project, ActorID: "principal_one", WorkerID: worker, Channel: "hosted", ConfigurationRevision: 1, PolicyRevision: 1, ExpectedPullNumber: 0, State: "empty", Reason: "queue_complete", Revision: 2, CreatedAt: "2026-10-18T01:00:00Z", UpdatedAt: "2026-10-18T00:59:00Z"}})
			return
		}
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/reviews/selections/"+cliSelectionID) {
			if r.Header.Get("Prefer") != "wait=0" || r.Header.Get("Idempotency-Key") != "" {
				t.Error("selection read changed wait or became mutation")
			}
			_ = json.NewEncoder(w).Encode(client.ReviewRunState{Selection: client.ReviewRunSelection{ID: cliSelectionID, ProjectID: project, ActorID: "principal_one", WorkerID: worker, Channel: "hosted", ConfigurationRevision: 1, PolicyRevision: 1, State: "held", Reason: "source_budget_exhausted", Revision: 3, CreatedAt: "2026-10-18T01:00:00Z", UpdatedAt: "2026-10-18T01:01:00Z"}})
			return
		}
		// An old historical run request must still reach the original history route,
		// not be reinterpreted as a selection or mutation.
		if !strings.Contains(r.URL.Path, "/reviews/runs/review_run_") || r.Header.Get("Prefer") != "" {
			t.Error("historical run command was redirected")
		}
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"fixture historical run missing"},"request_id":"history"}`)
	}))
	defer srv.Close()
	profiles := mutationProfiles(t, f, srv.URL, map[string][2]string{"builder": {project, worker}})
	code, out, stderr := mutationInvoke(t, profiles, "builder", "reviews", "start", "--channel", "hosted", "--key", "minimal-selection")
	var result client.ReviewRunState
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &result) != nil || result.Selection.State != "empty" || posts.Load() != 1 || strings.Contains(out, `"Result"`) {
		t.Fatal("useful response expanded/polled", code, stderr)
	}
	code, out, stderr = mutationInvoke(t, profiles, "builder", "reviews", "run-read", "--selection-id", cliSelectionID)
	var held client.ReviewSelectionOutput
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &held) != nil || held.Selection.ID != cliSelectionID || held.Selection.Reason != "source_budget_exhausted" || held.Selection.OperationID != "" || held.Operation != nil || held.Diagnostic == nil || !strings.Contains(held.Diagnostic.NextAction, "new key and current configuration") || posts.Load() != 1 {
		t.Fatal("CLI selection hold missing or changed original action", code, out, stderr)
	}
	code, _, stderr = mutationInvoke(t, profiles, "builder", "reviews", "run", "review_run_"+strings.Repeat("a", 32))
	if code == cli.ExitUsage || posts.Load() != 1 || !strings.Contains(stderr, "not_found") {
		t.Fatal("historical run parser changed", code, stderr)
	}
}
