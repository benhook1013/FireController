package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
)

func TestReviewCheckpointCLIInvalidBeforeCredentials(t *testing.T) {
	id := "review_publication_" + strings.Repeat("a", 32)
	evidence := "review_evidence_" + strings.Repeat("a", 32)
	cases := [][]string{{"reviews", "publication", "../bad"}, {"reviews", "publication", id, "--wait-seconds", "0"}, {"reviews", "publish", evidence, "--expect-revision", "-1", "--key", "k"}, {"reviews", "publish", evidence, "--expect-revision", "0", "--key", "k", "--retry-unposted"}, {"reviews", "publication-recover", id, "--expect-revision", "0", "--key", "k"}, {"reviews", "publication-recover", id, "--expect-revision", "9223372036854775807", "--key", "k"}}
	for _, operation := range []string{"publish", "publication-recover"} {
		selected := evidence
		if operation == "publication-recover" {
			selected = id
		}
		for _, missing := range []string{"--key", "--expect-revision", "--wait-seconds"} {
			args := []string{"reviews", operation, selected}
			if missing != "--expect-revision" {
				args = append(args, "--expect-revision", "1")
			}
			if missing != "--key" {
				args = append(args, "--key", "valid-key")
			}
			args = append(args, missing, "--retry-unposted")
			cases = append(cases, args)
		}
	}
	for _, suffix := range [][]string{{"--wait-seconds", "901"}, {"--wait-seconds", "01"}, {"--wait-seconds", "0", "--wait-seconds", "1"}, {"--retry-unposted=true"}, {"--retry-unposted", "--retry-unposted"}, {"--project", "other"}} {
		cases = append(cases, append([]string{"reviews", "publication-recover", id, "--expect-revision", "1", "--key", "k"}, suffix...))
	}
	for _, args := range cases {
		code, out, err := mutationInvoke(t, "/missing/checkpoint/profiles", "chosen", args...)
		if code != cli.ExitUsage || out != "" || !strings.Contains(err, "invalid_arguments") {
			t.Fatal("invalid input reached credentials", args, code, out, err)
		}
	}
}

func TestReviewCheckpointCLIControlledTerminalWaitsStayFlat(t *testing.T) {
	f := setupServiceFixture(t)
	project := f.project(t, "checkpoint-wire")
	worker := f.worker(t, project, "Builder")
	id := "review_publication_" + strings.Repeat("a", 32)
	evidence := "review_evidence_" + strings.Repeat("a", 32)
	at := "2026-10-15T00:00:00Z"
	operation := client.ReviewCheckpointPublication{ID: id, ProjectID: project, EvidenceID: evidence, State: "held", Revision: 2, Reason: "capability_unavailable", SourceRevision: 1, CreatedAt: at, UpdatedAt: at, Anchor: client.ReviewAnchor{RepositoryID: 1, Repository: "owner/repo", PullNumber: 2, CandidateSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ParentSHA: strings.Repeat("b", 40), MergeBaseSHA: strings.Repeat("b", 40), PatchSHA256: strings.Repeat("c", 64), BaseRef: "main", ObservedAt: at}}
	var posts int
	var setupStarted atomic.Pointer[time.Time]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			f.handler.ServeHTTP(w, r)
			return
		}
		if r.Method == "POST" {
			posts++
			want := 2
			if posts == 2 {
				want = 15
				var request client.ReviewCheckpointRecovery
				if json.NewDecoder(r.Body).Decode(&request) != nil || !request.RetryUnposted || request.ExpectedRevision != 2 {
					t.Error("recovery request not preserved")
				}
			}
			if !boundedReviewWait(r.Header.Get("Prefer"), want, setupStarted.Load()) {
				t.Error("explicit/default wait changed")
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(operation)
	}))
	defer srv.Close()
	path := mutationProfiles(t, f, srv.URL, map[string][2]string{"builder": {project, worker}})
	for _, args := range [][]string{{"reviews", "publish", evidence, "--expect-revision", "1", "--key", "default"}, {"reviews", "publication-recover", id, "--expect-revision", "2", "--key", "recovery", "--retry-unposted", "--wait-seconds", "15"}} {
		started := time.Now()
		setupStarted.Store(&started)
		code, out, stderr := mutationInvoke(t, path, "builder", args...)
		if code != 0 || stderr != "" || strings.Count(out, "\n") != 1 || strings.Contains(out, `"Operation"`) || !strings.Contains(out, `"state":"held"`) {
			t.Fatal("terminal result wrapped/refused", code, out, stderr)
		}
	}
	if posts != 2 {
		t.Fatal("implicit requests", posts)
	}
}
