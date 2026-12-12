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
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func reviewExecutionFixture(t *testing.T, native ...bool) (*serviceFixture, string, string) {
	t.Helper()
	f, project, worker, enroll := reviewExecutionBeforeEnrollmentFixture(t, native...)
	enroll()
	return f, project, worker
}

// Adoption is naturally applied before queue enrollment. Keep the public
// handlers available at that boundary without deleting product-created defaults.
func reviewExecutionBeforeEnrollmentFixture(t *testing.T, native ...bool) (*serviceFixture, string, string, func()) {
	t.Helper()
	f := setupServiceFixture(t)
	project := f.project(t, "execution-fixture")
	worker := f.worker(t, project, "Builder")
	if err := reviewexec.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if err := reviews.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	var options []reviewexec.EngineOption
	if len(native) > 0 && native[0] {
		options = append(options, reviewexec.WithNativeProjection())
	}
	engine, err := reviewexec.New(f.store, []reviewexec.Capability{{ID: "fixture", Provider: "synthetic", Account: "fixture", Channels: []string{"cli", "hosted"}}}, options...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	scope, err := f.store.AdminScope(r)
	if err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if _, err := engine.ConfigurePolicy(t.Context(), scope, "policy", reviewexec.PolicyConfiguration{ExpectedRevision: &zero, RequiredChannels: []string{"cli"}, MaxReviewFiles: 0}); err != nil {
		t.Fatal(err)
	}
	enroll := func() {
		t.Helper()
		if _, err := engine.Configure(t.Context(), scope, "config", reviewexec.Configuration{ExpectedRevision: &zero, CapabilityID: "fixture", Mode: "independent", Queue: []int64{2}, Channels: []string{"cli", "hosted"}}); err != nil {
			t.Fatal(err)
		}
	}
	// Reads and enqueue are public handlers, without a provider driver/supervisor.
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	engine.Register(mux)
	f.handler = mux
	return f, project, worker, enroll
}

func reviewRequestArgs() []string {
	return []string{"reviews", "request", "2", "--key", "explicit-review-key", "--expect-config", "1", "--channel", "cli", "--head", strings.Repeat("a", 40), "--wait-seconds", "0"}
}

func TestReviewExecutionCLIExplicitOrderWire(t *testing.T) {
	testReviewExecutionCLIBypassWire(t, "--out-of-order", "allow_out_of_order")
}

func TestReviewExecutionCLIFileLimitOverrideWire(t *testing.T) {
	testReviewExecutionCLIBypassWire(t, "--override-file-limit", "override_file_limit")
}

const (
	wireInstance = "instance-wire"
	wireProject  = "project-wire"
	wireWorker   = "worker-wire"
	wireToken    = "synthetic-wire-token"
)

func wireCLIProfile(t *testing.T, service string) string {
	t.Helper()
	credential := writeCredential(t, t.TempDir(), "wire", wireToken)
	return fixture(t, encode(t, map[string]any{"version": 1, "profiles": map[string]any{
		"chosen": map[string]any{"server_url": service, "instance_id": wireInstance, "project_id": wireProject, "worker_id": wireWorker, "credential_file": credential},
	}}))
}

func testReviewExecutionCLIBypassWire(t *testing.T, flag, wire string) {
	for _, choice := range []struct {
		name, argument string
		enabled        bool
	}{{"default", "", false}, {"bare", flag, true}, {"true", flag + "=true", true}, {"false", flag + "=false", false}} {
		t.Run(choice.name, func(t *testing.T) {
			var posts atomic.Int64
			want := `{"expected_configuration_revision":1,"pull_number":2,"channel":"cli","head_sha":"` + strings.Repeat("a", 40) + `"`
			if choice.enabled {
				want += `,"` + wire + `":true`
			}
			want += `}`
			service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/instance" {
					_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": wireInstance})
					return
				}
				posts.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != want || r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/"+wireProject+"/reviews/requests" || r.Header.Get("X-FC-Worker") != wireWorker || r.Header.Get("X-FC-Instance") != wireInstance || r.Header.Get("Authorization") != "Bearer "+wireToken || r.Header.Get("Idempotency-Key") != "explicit-review-key" || r.Header.Get("Prefer") != "wait=0" {
					t.Error("CLI changed exact action or binding", string(body), err)
				}
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(client.ReviewRequestReceipt{ID: "review_operation_" + strings.Repeat("a", 32), State: "queued", Revision: 1})
			}))
			defer service.Close()
			args := reviewRequestArgs()
			if choice.argument != "" {
				// Place a bare boolean immediately before --key to check that it does not consume the key.
				args = append(append(append([]string{}, args[:3]...), choice.argument), args[3:]...)
			}
			receipt := mutationSuccess(t, wireCLIProfile(t, service.URL), "chosen", args...)
			if receipt["state"] != "queued" || receipt["revision"] != float64(1) || posts.Load() != 1 {
				t.Fatal("CLI did not return one queued receipt", receipt)
			}
		})
	}
}

func TestReviewExecutionCLIReadsAndQueuedReceiptRemainBound(t *testing.T) {
	f, project, worker := reviewExecutionFixture(t)
	other := f.worker(t, project, "Other")
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+f.admin || r.Header.Get("X-FC-Instance") != f.store.InstanceID() {
			t.Error("lost credential/instance binding")
		}
		if strings.Contains(r.URL.Path, "/reviews/") && (r.Header.Get("X-FC-Worker") == "" || r.URL.RawQuery != "") {
			t.Error("lost worker binding or introduced selectors")
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer service.Close()
	path := mutationProfiles(t, f, service.URL, map[string][2]string{"builder": {project, worker}, "other": {project, other}})
	providers := f.resolverHit.Load()
	code, out, stderr := mutationInvoke(t, path, "builder", "reviews", "execution")
	var config client.ReviewExecutionConfiguration
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &config) != nil || config.ProjectID != project || config.Revision != 1 {
		t.Fatal("stored config read failed", code, stderr)
	}
	before := requests.Load()
	receipt := mutationSuccess(t, path, "builder", reviewRequestArgs()...)
	if receipt["state"] != "queued" || receipt["revision"] != float64(1) || requests.Load()-before != 2 {
		t.Fatal("enqueue waited, polled or expanded receipt")
	}
	replay := mutationSuccess(t, path, "builder", reviewRequestArgs()...)
	if encodeString(replay) != encodeString(receipt) {
		t.Fatal("exact request replay changed receipt")
	}
	id := receipt["id"].(string)
	code, out, stderr = mutationInvoke(t, path, "other", "reviews", "operation", id, "--diagnostics")
	var operation client.ReviewOperation
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &operation) != nil || operation.ID != id || operation.WorkerID != worker || operation.State != "queued" || operation.AttemptID != "" {
		t.Fatal("explicit operation read changed attribution or fabricated dispatch", code, stderr)
	}
	var count int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM review_operations`).Scan(&count); err != nil || count != 1 {
		t.Fatal("replay created another operation", err)
	}
	if f.resolverHit.Load() != providers {
		t.Fatal("local execution controls performed provider work")
	}
}

func TestReviewExecutionCLIInvalidArgumentsPrecedeCredentialAndHTTP(t *testing.T) {
	var requests atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer service.Close()
	path := fixture(t, encode(t, map[string]any{"version": 1, "profiles": map[string]any{"chosen": map[string]any{"server_url": service.URL, "instance_id": "instance-fixture", "project_id": "project-fixture", "worker_id": "worker-fixture", "credential_file": "missing-private-token"}}}))
	base := reviewRequestArgs()
	replace := func(index int, value string) []string {
		out := append([]string(nil), base...)
		out[index] = value
		return out
	}
	invalid := [][]string{
		{"reviews", "execution", "extra"}, {"reviews", "execution", "--project", "other"}, {"reviews", "operation"}, {"reviews", "operation", "../escape"}, {"reviews", "operation", "review_operation_" + strings.Repeat("A", 32)},
		{"reviews", "operation", "review_operation_" + strings.Repeat("a", 32), "--worker", "other"},
		base[:3], replace(2, "0"), replace(2, "2147483648"), replace(2, "+2"), replace(2, "02"), replace(2, "2.0"), replace(4, ""), replace(4, " padded"), replace(4, "bad\nkey"), replace(6, "0"), replace(6, "-1"), replace(6, "01"), replace(6, "1.5"), replace(6, "9223372036854775808"), replace(8, "CLI"), replace(8, "manual"), replace(10, strings.Repeat("A", 40)), replace(10, strings.Repeat("a", 39)), replace(10, string([]byte{255})),
		append(append([]string(nil), base...), "--head", strings.Repeat("a", 40)), append(append([]string(nil), base...), "--project", "other"), append(append([]string(nil), base...), "extra"),
	}
	for _, suffix := range [][]string{{"--out-of-order", "--out-of-order"}, {"--out-of-order=false", "--out-of-order"}, {"--out-of-order="}, {"--out-of-order=1"}, {"--out-of-order=TRUE"}, {"--out-of-order=null"}, {"--out-of-order", "false"}, {"--allow-out-of-order"}} {
		invalid = append(invalid, append(append([]string{}, base...), suffix...))
	}
	for _, suffix := range [][]string{{"--override-file-limit", "--override-file-limit"}, {"--override-file-limit=null"}, {"--override-file-limit=1"}, {"--override-file-limit", "false"}} {
		invalid = append(invalid, append(append([]string{}, base...), suffix...))
	}
	for _, flag := range []string{"--out-of-order", "--out-of-order=true", "--out-of-order=false", "--override-file-limit", "--override-file-limit=false"} {
		invalid = append(invalid, []string{"reviews", "start", "--channel", "cli", "--key", "automatic", flag})
	}
	for _, args := range invalid {
		code, out, stderr := mutationInvoke(t, path, "chosen", args...)
		if code != cli.ExitUsage || out != "" || !strings.Contains(stderr, "invalid_arguments") {
			t.Fatalf("invalid args reached credential: %v: %d %s", args, code, stderr)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid args reached HTTP")
	}
}
