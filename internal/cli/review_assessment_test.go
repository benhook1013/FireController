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

func cliPolicyAssessment(project string) client.ReviewPolicyAssessment {
	now := "2026-10-16T00:00:00Z"
	return client.ReviewPolicyAssessment{ProjectID: project, EvidenceID: cliEvidenceID, Source: "captured_comparison", PolicyRevision: 1, EvaluatedAt: now, State: "held", Channels: []client.ReviewPolicyAssessmentChannel{{Channel: "cli", Pending: true}}, Anchor: client.ReviewAnchor{RepositoryID: 1, Repository: "owner/repo", PullNumber: 2, CandidateSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ParentSHA: strings.Repeat("b", 40), MergeBaseSHA: strings.Repeat("c", 40), PatchSHA256: strings.Repeat("d", 64), BaseRef: "main", ObservedAt: now}}
}

func TestReviewPolicyAssessmentCLIBoundReadAndArgumentPrecedence(t *testing.T) {
	f := setupServiceFixture(t)
	project := f.project(t, "assessment")
	worker := f.worker(t, project, "Builder")
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+f.admin || r.Header.Get("X-FC-Instance") != f.store.InstanceID() || r.URL.RawQuery != "" {
			t.Error("CLI changed assessment authority or requested provider refresh")
		}
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": f.store.InstanceID()})
			return
		}
		if r.Header.Get("X-FC-Worker") != worker || r.URL.Path != "/api/v1/projects/"+project+"/reviews/evidence/"+cliEvidenceID+"/policy" {
			t.Error("CLI assessment lost selected profile binding")
		}
		w.Header().Set("Content-Type", "application/json")
		value := cliPolicyAssessment(project)
		value.IncomingRoutesPending = 103
		value.Reason = "routed_findings_pending"
		value.Channels[0].Covered = true
		_ = json.NewEncoder(w).Encode(value)
	}))
	defer srv.Close()
	path := mutationProfiles(t, f, srv.URL, map[string][2]string{"builder": {project, worker}})
	code, out, stderr := mutationInvoke(t, path, "builder", "reviews", "assess", cliEvidenceID)
	var result client.ReviewPolicyAssessment
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &result) != nil || result.State != "held" || result.IncomingRoutesPending != 103 || !result.Channels[0].Covered || !result.Channels[0].Pending || result.Source != "captured_comparison" || strings.Count(out, "\n") != 1 || calls.Load() != 2 {
		t.Fatal("assessment was not one quiet explicit read", code, out, stderr)
	}
	var explained client.ReviewPolicyAssessmentOutput
	if json.Unmarshal([]byte(out), &explained) != nil || len(explained.Channels) != 1 || explained.Channels[0].Reason != "review_work_pending" || explained.Channels[0].NextAction != "finish_retained_review_work" || !strings.Contains(out, `"rounds_complete":false`) {
		t.Fatal("CLI omitted the channel hold or explicit false", out)
	}
	before := calls.Load()
	for _, args := range [][]string{
		{"reviews", "assess"}, {"reviews", "assess", "../private"}, {"reviews", "assess", cliEvidenceID, "extra"},
		{"reviews", "assess", cliEvidenceID, "--snapshot", "review_snapshot_" + strings.Repeat("a", 32)},
		{"reviews", "assess", cliEvidenceID, "--project", project}, {"reviews", "assess", cliEvidenceID, "--worker", worker},
		{"reviews", "assess", cliEvidenceID, "--limit", "1"}, {"reviews", "assess", cliEvidenceID, "--refresh"},
		{"reviews", "assess", "review_run_" + strings.Repeat("a", 32)},
	} {
		code, out, stderr := run(append([]string{"--profiles-file", "/unavailable/assessment-profile"}, args...), map[string]string{"FC_PROFILE": "missing"})
		if code != cli.ExitUsage || out != "" || !strings.Contains(stderr, "invalid_arguments") {
			t.Fatal("invalid assessment reached credential loading", args, code, stderr)
		}
	}
	if calls.Load() != before {
		t.Fatal("invalid arguments performed HTTP")
	}
}
