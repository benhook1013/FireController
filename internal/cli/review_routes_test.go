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

func TestReviewRoutesCLIExplicitReceiverProofWire(t *testing.T) {
	id := "review_route_" + strings.Repeat("a", 32)
	sha := strings.Repeat("f", 40)
	var calls atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": wireInstance})
			return
		}
		calls.Add(1)
		var input map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&input) != nil || len(input) != 4 || string(input["expected_revision"]) != "2" || string(input["expected_sha"]) != `""` || string(input["fix_sha"]) != "\""+sha+"\"" || string(input["proof_note"]) != `"Independent receiver proof"` || r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/"+wireProject+"/reviews/routes/"+id+"/fixes" || r.Header.Get("X-FC-Worker") != wireWorker || r.Header.Get("Idempotency-Key") != "receiver-proof" {
			t.Error("receiver proof lost an explicit guard, key, field or binding", input)
		}
		_ = json.NewEncoder(w).Encode(client.ReviewControlReceipt{ID: id, State: "fix_recorded", Revision: 3})
	}))
	defer service.Close()
	got := mutationSuccess(t, wireCLIProfile(t, service.URL), "chosen", "reviews", "route-fix", id, "--key", "receiver-proof", "--expect-revision", "2", "--expect-sha=", "--fix-sha", sha, "--proof", "Independent receiver proof")
	if got["id"] != id || got["state"] != "fix_recorded" || got["revision"] != float64(3) || calls.Load() != 1 {
		t.Fatal(got)
	}
}

func TestReviewRoutesCLIInvalidArgumentsBeforeCredentials(t *testing.T) {
	id := "review_route_" + strings.Repeat("a", 32)
	cases := [][]string{{"reviews", "route", "../private"}, {"reviews", "routes"}, {"reviews", "routes", "--pr", "02"}, {"reviews", "routes", "--pr", "4", "--cursor", ""}, {"reviews", "routes", "--pr", "4", "--limit", "0"}, {"reviews", "route-decide", id, "--key", "key", "--expect-revision", "0", "--disposition", "accepted", "--reason", "reason"}, {"reviews", "route-fix", id, "--key", "key", "--expect-revision", "1", "--fix-sha", strings.Repeat("f", 40), "--proof", "proof"}, {"reviews", "decide", cliEvidenceID, "--key", "key", "--expect-revision", "0", "--finding", "0", "--disposition", "routed", "--reason", "reason"}}
	base := []string{"reviews", "route-create", cliEvidenceID, "--key", "key", "--expect-revision", "0", "--finding", "0", "--target-pr", "4", "--reason", "reason"}
	for _, suffix := range [][]string{{"--expect-route-revision", "-1"}, {"--expect-route-revision", "01"}, {"--target-pr", "4"}, {"--project", "other"}} {
		cases = append(cases, append(append([]string{}, base...), suffix...))
	}
	for _, args := range cases {
		code, out, stderr := run(append([]string{"--profiles-file", "/unavailable/route-profile"}, args...), map[string]string{"FC_PROFILE": "missing"})
		if code != cli.ExitUsage || out != "" || !strings.Contains(stderr, "invalid_arguments") {
			t.Fatal("bad route args reached credentials", args, code, stderr)
		}
	}
}
