package reviewprovider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const testMergeGateContext = "firecontroller/merge-gate"

func TestObserveMergeGateCIRequiresExactCurrentTestMerge(t *testing.T) {
	for _, tc := range []struct {
		mode, state string
	}{
		{"merge", "satisfied"},
		{"fallback", "satisfied"},
		{"conflicting", "unproven"},
		{"cached_base_parent", "unproven"},
		{"wrong_app", "unproven"},
		{"newer_pending", "pending"},
		{"move_candidate", "unproven"},
		{"move_results", "unproven"},
		{"move_actions", "unproven"},
		{"move_empty_merge", "unproven"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newCIObservationFixture(t, tc.mode)
			// Deliberately distinct from the target's actual base ref.
			out, err := f.g.ObserveMergeGateCI(t.Context(), ciObservationTarget(), "release", []RequiredCheck{{Context: "build", AppID: 10}}, testMergeGateContext)
			if err != nil || out.State != tc.state || out.Authority.Branch != "release" {
				t.Fatalf("unexpected gate result %s (%s), authority %s: %v", out.State, out.Reason, out.Authority.Branch, err)
			}
			if tc.mode == "merge" && (out.SelectedCommitSHA != candidateMerge || out.Selection != "test_merge" || len(out.Attempts) != 1 || out.Attempts[0].RunID != 50) {
				t.Fatalf("missing exact native test merge proof: %+v", out)
			}
			if tc.mode == "fallback" && (out.SelectedCommitSHA != candidateHead || out.Selection != "head" || out.Candidate.MergeSHA != candidateMerge || out.TestMergeResults == nil || len(out.TestMergeResults.Checks) != 0 || len(out.TestMergeResults.Statuses) != 0) {
				t.Fatalf("fallback did not bind head results to a verified comparison with empty test merge results: %+v", out)
			}
			paths, counts := f.snapshot()
			allowsHead := tc.mode == "fallback" || tc.mode == "move_empty_merge"
			for _, path := range paths {
				if !allowsHead && (strings.Contains(path, "/commits/"+candidateHead+"/") || strings.Contains(path, "head_sha="+candidateHead)) ||
					strings.Contains(path, "/protection") || strings.Contains(path, "/rules/branches/") {
					t.Fatalf("queried an unrelated source of CI proof: %s", path)
				}
			}
			if tc.mode == "merge" && (counts[candidateBranchPath] != 4 || counts["/repos/owner/repo/commits/"+candidateMerge+"/check-runs"] != 2) {
				t.Fatalf("missing final exact candidate or results recheck: %v", counts)
			}
		})
	}
}

func TestObserveMergeGateCIRejectsVerifiedMergeAgainstDifferentBase(t *testing.T) {
	f := newCIObservationFixture(t, "cached_base_parent")
	liveBase := strings.Repeat("d", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == candidateCommitPath {
			_ = json.NewEncoder(w).Encode(candidateCommitFixture(liveBase, candidateHead))
			return
		}
		f.serve(w, r)
	}))
	defer server.Close()
	g := testGitHub(server, "synthetic-ci-observation-token")
	out, err := g.ObserveMergeGateCI(t.Context(), ciObservationTarget(), "main", []RequiredCheck{{Context: "build", AppID: 10}}, testMergeGateContext)
	if err != nil || out.State != "unproven" || out.Candidate == nil || out.Candidate.MergeState != "verified" ||
		out.Candidate.MergeBaseParentSHA != liveBase || out.Results != nil {
		t.Fatalf("verified different base influenced exact comparison: %+v (%v)", out, err)
	}
}

func TestObserveMergeGateCIDiscardsOwnContextOnBothReads(t *testing.T) {
	for _, native := range []bool{true, false} {
		name, mode := "self context alone leaves test merge inventory empty", "fallback"
		if native {
			name, mode = "native check with changing self context", "merge"
		}
		t.Run(name, func(t *testing.T) {
			f := newCIObservationFixture(t, mode)
			mergePath := "/repos/owner/repo/commits/" + candidateMerge
			var statusCalls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case mergePath + "/check-suites":
					if native {
						f.serve(w, r)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "check_suites": []map[string]any{{"id": 41, "head_sha": candidateMerge, "app": map[string]any{"id": 10}}}})
				case mergePath + "/check-runs":
					rows := make([]map[string]any, 0, 2)
					if native {
						rows = f.checks(candidateMerge, 1)
					}
					check := ciCheckFixture(1071)
					check["name"], check["head_sha"], check["check_suite"] = strings.ToUpper(testMergeGateContext), candidateMerge, map[string]any{"id": 41}
					rows = append(rows, check)
					_ = json.NewEncoder(w).Encode(ciEnvelope(rows, len(rows)))
				case mergePath + "/statuses":
					// The gate may be publishing on the same SHA while CI is observed.
					call := statusCalls.Add(1)
					status := ciStatusFixture(91 + call)
					status["context"] = strings.ToUpper(testMergeGateContext)
					if call > 1 {
						status["state"] = "failure"
					}
					_ = json.NewEncoder(w).Encode([]map[string]any{status})
				default:
					f.serve(w, r)
				}
			}))
			defer server.Close()
			g := testGitHub(server, "synthetic-ci-observation-token")
			out, err := g.ObserveMergeGateCI(t.Context(), ciObservationTarget(), "main", []RequiredCheck{{Context: "build", AppID: 10}}, testMergeGateContext)
			if err != nil {
				t.Fatal(err)
			}
			sha, wantChecks := candidateHead, 0
			if native {
				sha, wantChecks = candidateMerge, 1
			}
			if out.State != "satisfied" || out.SelectedCommitSHA != sha || out.TestMergeResults == nil || len(out.TestMergeResults.Checks) != wantChecks || len(out.TestMergeResults.Statuses) != 0 || statusCalls.Load() != 2 {
				t.Fatalf("own context changed native evidence: %+v", out)
			}
		})
	}
}

func TestObserveMergeGateCIRejectsEmptyOrRecursiveRequirementsBeforeHTTP(t *testing.T) {
	f := newCIObservationFixture(t, "merge")
	for _, checks := range [][]RequiredCheck{
		nil,
		{{Context: strings.ToUpper(testMergeGateContext), AppID: 10}},
		{{Context: "build", AppID: 10}, {Context: "build", AppID: 11}},
	} {
		_, err := f.g.ObserveMergeGateCI(t.Context(), ciObservationTarget(), "main", checks, testMergeGateContext)
		if err == nil {
			t.Fatalf("accepted invalid native CI configuration: %v", checks)
		}
	}
	if paths, _ := f.snapshot(); len(paths) != 0 {
		t.Fatalf("invalid native CI configuration made provider requests: %v", paths)
	}
}
