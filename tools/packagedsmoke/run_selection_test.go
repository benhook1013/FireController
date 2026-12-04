//go:build packaged_smoke

package packagedsmoke

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/cli"
	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewruntime"
	"github.com/benhook1013/FireController/internal/reviews"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// This proves real packaged selection and normal native admission, deliberately
// holding at a trusted Git stub before allowance/review execution. All GitHub
// wire reads terminate at an owned loopback HTTPS fixture through CONNECT.
func TestPackagedRunSelectionSmoke(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("controlled POSIX Git/CLI stubs and child CA trust qualified by this Linux fixture only")
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	private := privateFixtureDirectory(t)
	if os.Chmod(private, 0700) != nil {
		t.Fatal("private selection fixture unavailable")
	}
	binDir := os.Getenv("FC_SMOKE_BIN_DIR")
	if binDir == "" {
		binDir, _ = filepath.Abs("../../bin")
	}
	if !filepath.IsAbs(binDir) {
		t.Fatal("absolute packaged binaries required")
	}
	binaries := map[string]string{}
	hashes := map[string][32]byte{}
	for _, name := range []string{"fc", "fcd", "fcmcp"} {
		binaries[name] = filepath.Join(binDir, name)
		hashes[name] = binaryHash(t, binaries[name])
		t.Logf("selection input %s sha256=%x", name, hashes[name])
	}
	defer func() {
		for name, path := range binaries {
			if binaryHash(t, path) != hashes[name] {
				t.Errorf("packaged %s changed", name)
			}
		}
	}()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal("fixture authority unavailable")
	}
	providerToken := hex.EncodeToString(secret)
	tokenFile := filepath.Join(private, "provider.token")
	if os.WriteFile(tokenFile, []byte(providerToken+"\n"), 0600) != nil {
		t.Fatal("private provider token unavailable")
	}
	provider := newRunSelectionHTTPSFixture(t, private, providerToken)
	env := []string{"TMPDIR=" + private, "TMP=" + private, "TEMP=" + private, "PATH=", "HTTP_PROXY=" + provider.proxy, "HTTPS_PROXY=" + provider.proxy, "NO_PROXY=127.0.0.1,localhost", "SSL_CERT_FILE=" + provider.ca, "SSL_CERT_DIR=" + private}
	gitLog, cliLog := filepath.Join(private, "git.argv"), filepath.Join(private, "review.argv")
	gitStub, cliStub := filepath.Join(private, "git-stub"), filepath.Join(private, "cli-stub")
	for path, logPath := range map[string]string{gitStub: gitLog, cliStub: cliLog} {
		script := "#!/bin/sh\nprintf 'invocation\\n' >> " + runSelectionShellQuote(logPath) + "\nprintf '%s\\n' \"$@\" >> " + runSelectionShellQuote(logPath) + "\nexit 2\n"
		if os.WriteFile(path, []byte(script), 0700) != nil {
			t.Fatal("trusted executable fixture unavailable")
		}
	}
	catalogPath := filepath.Join(private, "catalog.json")
	catalogJSON, _ := json.Marshal(map[string]any{"version": 1, "capabilities": []any{map[string]any{"id": "selection-smoke", "account": "synthetic-account", "organization": "synthetic-org", "channels": []string{"cli"}, "github_credential_file": tokenFile, "git_executable": gitStub, "cli_executable": cliStub, "authentication_environment": map[string]string{}}}})
	if os.WriteFile(catalogPath, catalogJSON, 0600) != nil {
		t.Fatal("private operator catalog unavailable")
	}
	inputs := map[string][32]byte{}
	for _, path := range []string{tokenFile, catalogPath, gitStub, cliStub, provider.ca} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal("fixture input unreadable")
		}
		inputs[path] = sha256.Sum256(body)
	}
	data := filepath.Join(private, "data")
	bootstrap := startSelectionDaemon(t, ctx, binaries["fcd"], data, env)
	adminFile := filepath.Join(data, "bootstrap-admin.token")
	admin, err := os.ReadFile(adminFile)
	if err != nil {
		t.Fatal("bootstrap authority unavailable")
	}
	bootstrap.stop(t)
	project, worker, _, workerFile := seedAccess(t, ctx, data, bootstrap.instance, strings.TrimSpace(string(admin)), private)
	originalSnapshot := seedRunSelectionConfiguration(t, ctx, data, catalogPath, project, worker, strings.TrimSpace(string(admin)), 0, []int64{2, 3}, true)
	initial := readUpgradeState(t, ctx, data)
	// The enabled automatic observer starts independently of explicit selection.
	// Hold both lanes' first source GETs before submitting any selection, so exact
	// selection counts and metadata conservation have a deterministic boundary.
	firstObserver := provider.holdNextObserver(t)
	daemon := startSelectionDaemon(t, ctx, binaries["fcd"], data, env, "--review-catalog", catalogPath)
	firstObserver.awaitStarted(t, ctx)
	target, _ := url.Parse("http://" + daemon.address)
	var targetMu sync.RWMutex
	forward := httputil.NewSingleHostReverseProxy(target)
	forward.Director = func(r *http.Request) {
		targetMu.RLock()
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		targetMu.RUnlock()
	}
	forward.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(502) }
	var appHTTP, unexpected atomic.Int64
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		appHTTP.Add(1)
		if r.Method != "GET" && !(r.Method == "POST" && r.URL.Path == "/api/v1/projects/"+project+"/reviews/selections") {
			unexpected.Add(1)
			w.WriteHeader(403)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { gateway.CloseClientConnections(); gateway.Close() })
	profiles := filepath.Join(private, "profiles.json")
	calls := 0
	safe := func(body []byte) {
		t.Helper()
		if len(body) > 64<<10 || bytes.Contains(body, bytes.TrimSpace(admin)) || bytes.Contains(body, []byte(providerToken)) {
			t.Fatal("output exceeded bounds or disclosed credential")
		}
	}
	call := func(args ...string) json.RawMessage {
		t.Helper()
		out := runCLI(t, ctx, binaries["fc"], env, append([]string{"--profiles-file", profiles, "--profile", "selector"}, args...)...)
		calls++
		safe(out)
		return out
	}
	call("profile", "create", "--server", gateway.URL, "--instance", bootstrap.instance, "--project", project, "--worker", worker, "--credential-file", workerFile)
	originalArgs := []string{"reviews", "start", "--channel", "cli", "--expect-pr", "3", "--expected-configuration-revision", "1", "--key", "selected-once", "--wait-seconds", "0"}
	enqueueStarted := time.Now()
	original := call(originalArgs...)
	enqueueDuration := time.Since(enqueueStarted)
	var receipt client.ReviewRequestReceipt
	decode(t, original, &receipt)
	if receipt.State != "queued" || receipt.Revision != 1 || !strings.HasPrefix(receipt.ID, "review_selection_") || len(original) > 256 {
		t.Fatal("selection receipt was not original/compact")
	}
	var selected client.ReviewRunState
	decode(t, call("reviews", "run-read", "--selection-id", receipt.ID, "--wait-seconds", "2"), &selected)
	assertSelected := func(value client.ReviewRunState) {
		t.Helper()
		if value.Selection.ID != receipt.ID || value.Selection.State != "selected" || value.Selection.ExpectedPullNumber != 3 || value.Selection.ProjectID != project || value.Selection.WorkerID != worker || value.Operation == nil || value.Operation.ID != value.Selection.OperationID || value.Operation.PullNumber != 3 || value.Operation.State != "held" || value.Operation.Reason != "source_unavailable" {
			t.Fatal("selected operation did not reach deliberate Git hold")
		}
	}
	assertSelected(selected)
	var operation client.ReviewOperation
	decode(t, call("reviews", "operation", selected.Operation.ID, "--diagnostics"), &operation)
	if !reflect.DeepEqual(operation, *selected.Operation) {
		t.Fatal("retained selection child differs from exact operation read")
	}
	gitBefore, err := os.ReadFile(gitLog)
	if err != nil || bytes.Count(gitBefore, []byte("invocation\n")) != 1 || bytes.Contains(gitBefore, []byte(providerToken)) {
		t.Fatal("trusted Git fixture was not invoked safely")
	}
	if _, err = os.Stat(cliLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("allowance/review executable unexpectedly invoked")
	}
	providerBefore := provider.inventory()
	// PR2 is open but its grant is closed. The four-slot source window can
	// issue one PR3 lookahead GET before cancelling/joining unused work; the
	// required PR3 acquisition must still happen after PR2 is evaluated. Freeze
	// that optional request here so later reads/replays cannot spend it again.
	lookaheadGETs := providerBefore["GET /repos/synthetic/packaged-smoke/pulls/3"] - 2
	expectedFirst := map[string]int{"GET /repositories/991": 2, "GET /repos/synthetic/packaged-smoke/pulls/2": 1, "GET /repos/synthetic/packaged-smoke/pulls/3": 2 + lookaheadGETs}
	if lookaheadGETs < 0 || lookaheadGETs > 1 || !reflect.DeepEqual(providerBefore, expectedFirst) {
		t.Fatalf("first source request inventory differs: %v", providerBefore)
	}
	// Actual packaged provider reads update pre-existing display facts without
	// another provider request, while the original pinned snapshot stays intact.
	var currentSnapshot string
	for _, number := range []string{"2", "3"} {
		var current client.ReviewPull
		decode(t, call("reviews", "pull", number), &current)
		if currentSnapshot == "" {
			currentSnapshot = current.SnapshotID
		}
		if current.SnapshotID != currentSnapshot || currentSnapshot == originalSnapshot {
			t.Fatal("current source snapshot is missing or inconsistent")
		}
		if current.Pull.Title != "Synthetic selection target" || current.Pull.Diff == nil || *current.Pull.Diff != (client.ReviewPullDiff{Files: 1, Additions: 3, Deletions: 2}) || current.Pull.IsDraft == nil || *current.Pull.IsDraft {
			t.Fatal("fresh source metadata missing from actual CLI read")
		}
	}
	var pinned client.ReviewPull
	decode(t, call("reviews", "pull", "3", "--snapshot", originalSnapshot), &pinned)
	if pinned.Pull.Title != "Before provider" || pinned.Pull.IsDraft == nil || !*pinned.Pull.IsDraft || pinned.Pull.Diff == nil || pinned.Pull.Diff.Files != 17 {
		t.Fatal("source publication rewrote original pinned metadata")
	}
	if !reflect.DeepEqual(provider.inventory(), expectedFirst) {
		t.Fatal("stored metadata reads reacquired provider facts")
	}
	// Expect-PR is a genuine assertion: the closed channel front remains PR3,
	// so another explicit invocation expecting PR2 creates no native child/Git.
	var mismatch client.ReviewRunState
	decode(t, call("reviews", "start", "--channel", "cli", "--expect-pr", "2", "--key", "wrong-front", "--wait-seconds", "2"), &mismatch)
	if mismatch.Selection.State != "held" || mismatch.Selection.Reason != "expected_pr_mismatch" || mismatch.Operation != nil {
		t.Fatal("expected PR redirected selection")
	}
	if body, err := os.ReadFile(gitLog); err != nil || !bytes.Equal(body, gitBefore) {
		t.Fatal("mismatched expected PR touched Git")
	}
	// Expected PR2 caps lookahead at PR2: this mismatched selection must add
	// only its repository and PR2 reads, never another PR3 request.
	expectedProvider := map[string]int{"GET /repositories/991": 3, "GET /repos/synthetic/packaged-smoke/pulls/2": 2, "GET /repos/synthetic/packaged-smoke/pulls/3": 2 + lookaheadGETs}
	if !reflect.DeepEqual(provider.inventory(), expectedProvider) {
		t.Fatalf("bounded source request inventory differs: %v", provider.inventory())
	}
	// Official SDK stdio shares exactly the same binding/key, without acquisition.
	command := exec.CommandContext(ctx, binaries["fcmcp"], "--profiles-file", profiles, "--profile", "selector")
	command.Env = env
	stderr := &boundedOutput{}
	command.Stderr = stderr
	sdk := mcp.NewClient(&mcp.Implementation{Name: "packaged-run-selection", Version: "1"}, nil)
	connectCtx, stopConnect := context.WithTimeout(ctx, stepTimeout)
	session, err := sdk.Connect(connectCtx, &mcp.CommandTransport{Command: command, TerminateDuration: time.Second}, nil)
	stopConnect()
	if err != nil {
		if command.Process != nil {
			command.Process.Kill()
		}
		t.Fatal("actual SDK initialization failed")
	}
	var closeOnce sync.Once
	closeMCP := func() {
		closeOnce.Do(func() {
			if err := session.Close(); err != nil {
				t.Error("MCP close failed")
			}
			if command.ProcessState == nil || !command.ProcessState.Success() || stderr.len() != 0 {
				t.Error("MCP process did not join cleanly")
			}
		})
	}
	t.Cleanup(closeMCP)
	mcpCalls := 0
	tool := func(name string, args any) json.RawMessage {
		t.Helper()
		toolCtx, stop := context.WithTimeout(ctx, stepTimeout)
		defer stop()
		result, err := session.CallTool(toolCtx, &mcp.CallToolParams{Name: name, Arguments: args})
		mcpCalls++
		if err != nil || result == nil || result.IsError || len(result.Content) != 1 {
			t.Fatal("actual SDK selection tool failed")
		}
		raw, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal("SDK structured output unavailable")
		}
		safe(raw)
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok || !jsonEqual(raw, []byte(text.Text)) {
			t.Fatal("SDK compatibility text differs")
		}
		return raw
	}
	var mcpResult client.ReviewRunState
	decode(t, tool("review_start", map[string]any{"channel": "cli", "expected_pull_number": 3, "expected_configuration_revision": 1, "idempotency_key": "selected-once", "wait_seconds": 2}), &mcpResult)
	assertSelected(mcpResult)
	decode(t, tool("review_selection_read", map[string]any{"selection_id": receipt.ID}), &mcpResult)
	assertSelected(mcpResult)
	if !reflect.DeepEqual(provider.inventory(), expectedProvider) {
		t.Fatal("MCP replay/read acquired source")
	}
	// Output failure is uncertain, but recovering the original key cannot spend
	// another review. No replacement action or private profile is invented.
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal("stdout failure fixture unavailable")
	}
	lostCtx, stopLost := context.WithTimeout(ctx, stepTimeout)
	lost := exec.CommandContext(lostCtx, binaries["fc"], append([]string{"--profiles-file", profiles, "--profile", "selector"}, originalArgs...)...)
	lost.Env = env
	lost.Stdout = null
	lostErr := &boundedOutput{}
	lost.Stderr = lostErr
	lost.WaitDelay = time.Second
	lostRun := lost.Run()
	stopLost()
	null.Close()
	calls++
	safe(lostErr.bytes())
	var exit *exec.ExitError
	var failure struct {
		Error struct {
			Code    string `json:"code"`
			Unknown bool   `json:"outcome_unknown"`
		} `json:"error"`
	}
	if !errors.As(lostRun, &exit) || exit.ExitCode() != cli.ExitConfig || json.Unmarshal(lostErr.bytes(), &failure) != nil || failure.Error.Code != "output_failed" || !failure.Error.Unknown {
		t.Fatal("lost selection output was not recoverably uncertain")
	}
	if !bytes.Equal(original, call(originalArgs...)) {
		t.Fatal("wait0 recovery changed original receipt")
	}
	closeMCP()
	daemon.stop(t)
	firstObserver.awaitCancelled(t, ctx)
	beforeRestart := readUpgradeState(t, ctx, data)
	if initial.counts["review_active_queue_snapshots"] != 1 {
		t.Fatal("selection did not start with one retained active queue link")
	}
	assertPackagedActiveQueueProjection(t, ctx, data, project, beforeRestart, 4, 2, 3)
	assertRunSelectionFrontFrame(t, ctx, data, project)
	if initial.counts["review_activity_current"] != 0 || beforeRestart.counts["review_activity_current"] != 1 {
		t.Fatal("selection did not index exactly its one held attempt")
	}
	assertRunSelectionActivity(t, ctx, data, project, selected.Operation.AttemptID)
	if initial.counts["review_front_frames"] != 0 || beforeRestart.counts["review_front_frames"] != 1 {
		t.Fatal("selection did not retain exactly its one channel source frame")
	}
	seedRunSelectionConfiguration(t, ctx, data, catalogPath, project, worker, strings.TrimSpace(string(admin)), 1, []int64{3, 2}, false)
	afterConfig := readUpgradeState(t, ctx, data)
	if afterConfig.tables["review_front_frames"] != beforeRestart.tables["review_front_frames"] {
		t.Fatal("configuration changed retained source frame")
	}
	secondObserver := provider.holdNextObserver(t)
	restarted := startSelectionDaemon(t, ctx, binaries["fcd"], data, env, "--review-catalog", catalogPath)
	secondObserver.awaitStarted(t, ctx)
	if restarted.instance != bootstrap.instance {
		t.Fatal("restart changed instance")
	}
	next, _ := url.Parse("http://" + restarted.address)
	targetMu.Lock()
	target = next
	targetMu.Unlock()
	replayArgs := append([]string(nil), originalArgs...)
	replayArgs[len(replayArgs)-1] = "2"
	var replay client.ReviewRunState
	decode(t, call(replayArgs...), &replay)
	assertSelected(replay)
	decode(t, call("reviews", "run-read", "--selection-id", receipt.ID), &replay)
	assertSelected(replay)
	if !reflect.DeepEqual(provider.inventory(), expectedProvider) {
		t.Fatal("later config/restart/replay/read reacquired source")
	}
	if body, err := os.ReadFile(gitLog); err != nil || !bytes.Equal(body, gitBefore) {
		t.Fatal("restart or replay launched another Git command")
	}
	restarted.stop(t)
	secondObserver.awaitCancelled(t, ctx)
	final := readUpgradeState(t, ctx, data)
	if !reflect.DeepEqual(final, afterConfig) {
		t.Fatal("restart/recovery/read altered retained tables")
	}
	changed := map[string]bool{"review_selections": true, "review_operations": true, "review_execution_attempts": true, "review_execution_transitions": true, "review_execution_reservations": true, "review_round_operation_bindings": true, "review_front_frames": true, "events": true, "receipts": true, "sqlite_sequence": true}
	for _, name := range []string{"review_snapshots", "review_workspace", "review_current_pulls", "review_pull_versions", "review_pull_memberships", "review_current_attempts", "review_attempt_versions", "review_attempt_memberships", "review_current_totals", "review_current_attempt_order", "review_activity_current", "review_active_queue_snapshots"} {
		changed[name] = true
	}
	for name, h := range initial.tables {
		if !changed[name] && (beforeRestart.tables[name] != h || beforeRestart.counts[name] != initial.counts[name]) {
			t.Fatalf("selection changed unrelated table %s", name)
		}
	}
	if beforeRestart.counts["review_selections"] != 2 || beforeRestart.counts["review_operations"] != 1 || beforeRestart.counts["review_execution_attempts"] != 1 || beforeRestart.counts["review_execution_reservations"] != 0 || beforeRestart.counts["review_round_operation_bindings"] != 1 {
		t.Fatal("selection duplicated work or retained false reservation")
	}
	for _, name := range []string{"review_execution_evidence", "review_adjudication_state", "review_round_completions"} {
		if beforeRestart.counts[name] != 0 {
			t.Fatalf("selection fabricated captured/finalized credit in %s", name)
		}
	}
	for path, h := range inputs {
		body, err := os.ReadFile(path)
		if err != nil || sha256.Sum256(body) != h {
			t.Fatal("private immutable fixture input changed")
		}
	}
	expectedTotal := map[string]int{"GET /repositories/991": 7, "GET /repos/synthetic/packaged-smoke/pulls/2": 2, "GET /repos/synthetic/packaged-smoke/pulls/3": 2 + lookaheadGETs}
	if provider.observerRequests.Load() != 4 || !reflect.DeepEqual(provider.totalInventory(), expectedTotal) {
		t.Fatalf("selection and held observer total inventory differs: %v", provider.totalInventory())
	}
	if unexpected.Load() != 0 || provider.forbidden.Load() != 0 {
		t.Fatal("fixture observed unexpected method/route/origin")
	}
	t.Logf("packaged one-call selection passed: total=%s enqueue=%s cli_calls=%d mcp_calls=%d application_http=%d loopback_github_gets=%d selection_source_gets=%d lookahead_gets=%d held_observer_gets=4 git_stub_calls=1 cli_review_calls=0 native_operations=1 owned_processes=0", time.Since(started).Round(time.Millisecond), enqueueDuration.Round(time.Millisecond), calls, mcpCalls, appHTTP.Load(), 11+lookaheadGETs, 7+lookaheadGETs, lookaheadGETs)
}

// Check full scoped snapshot-to-version and active position correspondence
// before allowing expected projection tables to differ. An empty projection
// for retained merged history must still carry its authenticated link.
func assertPackagedActiveQueueProjection(t *testing.T, ctx context.Context, data, project string, image upgradeState, snapshots int, pulls ...int64) {
	t.Helper()
	if image.metadata["schema:review_active_queue_projection"] != "1" ||
		image.counts["review_snapshots"] != snapshots || image.counts["review_active_queue_snapshots"] != snapshots ||
		image.counts["review_active_queue_versions"] != 1 || image.counts["review_active_queue_positions"] != len(pulls) {
		t.Fatal("active queue projection has missing or unrelated snapshot, version or position rows")
	}
	type pair struct {
		Position int
		Number   int64
	}
	expected := make([]pair, len(pulls))
	for i, pull := range pulls {
		expected[i] = pair{i, pull}
	}
	wire, err := json.Marshal(expected)
	if err != nil {
		t.Fatal("synthetic active queue expectation unavailable", err)
	}
	digest := sha256.Sum256(wire)
	versionID := hex.EncodeToString(digest[:])
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(data, "firecontroller.sqlite")), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal("active queue projection unavailable", err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT s.revision,v.id,v.member_count,v.gc_pending,p.position,p.number
 FROM review_snapshots s JOIN review_active_queue_snapshots a USING(project_id,snapshot_id)
 JOIN review_active_queue_versions v ON (v.project_id,v.id)=(a.project_id,a.version_id)
 LEFT JOIN review_active_queue_positions p USING(project_id,version_id)
 WHERE s.project_id=? ORDER BY s.revision,p.position`, project)
	if err != nil {
		t.Fatal("active queue correspondence unreadable", err)
	}
	defer rows.Close()
	perSnapshot := max(1, len(pulls))
	seen := 0
	for rows.Next() {
		var revision, count, pending int
		var position, pull sql.NullInt64
		var id string
		if err := rows.Scan(&revision, &id, &count, &pending, &position, &pull); err != nil {
			t.Fatal("active queue projection row unreadable", err)
		}
		if id != versionID || revision != 1+seen/perSnapshot || count != len(pulls) || pending != 0 {
			t.Fatal("snapshot lost its exact live active queue version")
		}
		if len(pulls) == 0 {
			if position.Valid || pull.Valid {
				t.Fatal("active queue invented eligibility for merged transfer history")
			}
		} else {
			pos := seen % perSnapshot
			if !position.Valid || position.Int64 != int64(pos) || !pull.Valid || pull.Int64 != pulls[pos] {
				t.Fatal("active queue lost its exact enrolled position and pull")
			}
		}
		seen++
	}
	if err := rows.Err(); err != nil || seen != snapshots*perSnapshot {
		t.Fatal("active queue lost a retained snapshot or position", err)
	}
}

// The deliberate source hold updates the canonical activity projection, not
// the undated totals or captured/finalized review history.
func assertRunSelectionActivity(t *testing.T, ctx context.Context, data, project, attempt string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(data, "firecontroller.sqlite")), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal("selection activity snapshot unavailable")
	}
	defer db.Close()
	if err = reviews.ValidateActivityIndex(ctx, db); err != nil {
		t.Fatal("selection retained an invalid activity projection", err)
	}
	var count int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM review_activity_current
 WHERE project_id=? AND kind='attempt' AND source='native-executor' AND identity=? AND pull_number=3
 AND channel='cli' AND classification='held' AND finish_seconds IS NOT NULL AND finish_nanos IS NOT NULL`, project, attempt).Scan(&count)
	if err != nil || attempt == "" || count != 1 {
		t.Fatal("selection did not index its exact dated CLI hold", err)
	}
}

// Explicit selection retains only its bounded acquired prefix for provider-free
// front evaluation. The last selection expected PR2, so it must replace the
// previous full frame with PR2 alone, never invent PR3 or claim a complete scan.
func assertRunSelectionFrontFrame(t *testing.T, ctx context.Context, data, project string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(data, "firecontroller.sqlite")), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal("selection source frame snapshot unavailable")
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err = reviewexec.ValidateFrontSnapshot(ctx, db); err != nil {
		t.Fatal("selection retained an invalid source frame")
	}
	var retainedProject, channel, checked, observed, reason, body string
	var repository, configuration, complete int64
	if err = db.QueryRowContext(ctx, `SELECT project_id,channel,repository_id,configuration_revision,checked_at,source_observed_at,complete,source_reason,prefix_json FROM review_front_frames`).Scan(&retainedProject, &channel, &repository, &configuration, &checked, &observed, &complete, &reason, &body); err != nil {
		t.Fatal("selection source frame unreadable")
	}
	if retainedProject != project || channel != "cli" || repository != 991 || configuration != 1 || complete != 0 || reason != "" {
		t.Fatal("selection source frame changed scope or completeness")
	}
	checkedAt, checkedErr := time.Parse(time.RFC3339Nano, checked)
	observedAt, observedErr := time.Parse(time.RFC3339Nano, observed)
	if checkedErr != nil || observedErr != nil || checkedAt.Before(observedAt) {
		t.Fatal("selection source frame has invalid source timing")
	}
	var prefix []map[string]any
	if err = json.Unmarshal([]byte(body), &prefix); err != nil {
		t.Fatal("selection source frame prefix invalid")
	}
	want := []map[string]any{{"number": float64(2), "visible_at_acquisition": true, "state": "open", "merged": false, "head_sha": strings.Repeat("a", 40), "base_sha": strings.Repeat("b", 40), "base_ref": "main", "parent_pull_number": float64(0), "parent_sha": strings.Repeat("b", 40), "observed_at": observed}}
	if !reflect.DeepEqual(prefix, want) {
		t.Fatal("selection source frame differs from its bounded acquired prefix")
	}
}

func runSelectionShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
func seedRunSelectionConfiguration(t *testing.T, ctx context.Context, data, catalogPath, project, worker, admin string, previous int64, queue []int64, initial bool) string {
	t.Helper()
	store, err := core.Open(ctx, data)
	if err != nil {
		t.Fatal("stopped selection setup unavailable")
	}
	defer store.Close()
	catalog, err := reviewruntime.LoadCatalog(catalogPath)
	if err != nil || len(catalog.Capabilities) != 1 {
		t.Fatal("trusted catalog invalid")
	}
	cap := catalog.Capabilities[0]
	engine, err := reviewexec.New(store, []reviewexec.Capability{{ID: cap.ID, Provider: "coderabbit", Account: cap.Account, Channels: cap.Channels, Fingerprint: cap.Fingerprint}})
	if err != nil {
		t.Fatal("trusted setup engine invalid")
	}
	mux := http.NewServeMux()
	engine.Register(mux)
	reviews.Register(mux, store)
	var originalSnapshot string
	call := func(path, key string, body any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal("setup body unavailable")
		}
		r := httptest.NewRequest("POST", path, bytes.NewReader(raw)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+admin)
		r.Header.Set("X-FC-Instance", store.InstanceID())
		r.Header.Set("X-FC-Worker", worker)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code < 200 || w.Code >= 300 {
			t.Fatalf("trusted configuration %s rejected status=%d", path, w.Code)
		}
		if strings.HasSuffix(path, "/observations") {
			var receipt reviews.Receipt
			decode(t, w.Body.Bytes(), &receipt)
			originalSnapshot = receipt.ID
		}
	}
	prefix := "/api/v1/projects/" + project + "/reviews"
	if initial {
		call(prefix+"/policy", "policy", map[string]any{"expected_revision": 0, "required_channels": []string{"cli"}, "paused_channels": []string{}, "max_review_files": 0})
	}
	call(prefix+"/execution/configuration", fmt.Sprintf("configuration-%d", previous), map[string]any{"expected_revision": previous, "capability_id": cap.ID, "mode": "independent", "queue": queue, "channels": []string{"cli"}, "paused": false})
	if initial {
		// Enrollment installs the current product plan before this explicit close.
		r := httptest.NewRequest("GET", prefix+"/rounds/2/cli", nil).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+admin)
		r.Header.Set("X-FC-Instance", store.InstanceID())
		r.Header.Set("X-FC-Worker", worker)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var control reviewexec.RoundControl
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &control) != nil || !control.Configured {
			t.Fatal("enrolled round control unavailable")
		}
		call(prefix+"/rounds/2/cli", "close-two", map[string]any{"expected_revision": control.Revision, "action": "close"})
		pulls := []reviews.PullInput{}
		for _, n := range []int64{2, 3} {
			draft := true
			pulls = append(pulls, reviews.PullInput{Number: n, Title: "Before provider", State: "open", HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", CIState: "unknown", Mergeability: "unknown", Diff: &reviews.PullDiff{Files: 17, Additions: 1, Deletions: 1}, IsDraft: &draft})
		}
		zero := int64(0)
		call(prefix+"/observations", "initial-source-metadata", reviews.ObservationRequest{ExpectedRevision: &zero, RepositoryID: 991, Source: "synthetic-import", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Queue: pulls})
	}
	return originalSnapshot
}

type runSelectionHTTPSFixture struct {
	proxy, ca        string
	mu               sync.Mutex
	paths            map[string]int
	forbidden        atomic.Int64
	observerRequests atomic.Int64
	nextObserver     *runSelectionObserverGate
	stopObservers    chan struct{}
}

type runSelectionObserverGate struct {
	started, finished                      chan struct{}
	startedCount, finishedCount, cancelled atomic.Int64
}

func (f *runSelectionHTTPSFixture) holdNextObserver(t *testing.T) *runSelectionObserverGate {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.nextObserver != nil {
		t.Fatal("previous observer gate was not consumed")
	}
	gate := &runSelectionObserverGate{started: make(chan struct{}), finished: make(chan struct{})}
	f.nextObserver = gate
	return gate
}

func (g *runSelectionObserverGate) awaitStarted(t *testing.T, ctx context.Context) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	select {
	case <-g.started:
	case <-waitCtx.Done():
		t.Fatal("automatic observer did not reach its controlled source gate")
	}
}

func (g *runSelectionObserverGate) awaitCancelled(t *testing.T, ctx context.Context) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	select {
	case <-g.finished:
		if g.cancelled.Load() != 2 {
			t.Fatal("observer lane gates were released without daemon cancellation")
		}
	case <-waitCtx.Done():
		t.Fatal("automatic observer source request did not join after daemon shutdown")
	}
}

func (f *runSelectionHTTPSFixture) inventory() map[string]int {
	out := f.totalInventory()
	// Only explicitly armed startup requests can enter this separate inventory.
	// The final total assertion still accounts for every provider request.
	if observed := int(f.observerRequests.Load()); observed != 0 {
		key := "GET /repositories/991"
		out[key] -= observed
		if out[key] == 0 {
			delete(out, key)
		}
	}
	return out
}

func (f *runSelectionHTTPSFixture) totalInventory() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for k, v := range f.paths {
		out[k] = v
	}
	return out
}
func newRunSelectionHTTPSFixture(t *testing.T, private, token string) *runSelectionHTTPSFixture {
	t.Helper()
	f := &runSelectionHTTPSFixture{paths: map[string]int{}, stopObservers: make(chan struct{})}
	cert, ca := selectionCertificate(t)
	f.ca = filepath.Join(private, "fixture-ca.pem")
	if os.WriteFile(f.ca, ca, 0600) != nil {
		t.Fatal("private CA unavailable")
	}
	repo := map[string]any{"id": 991, "full_name": "synthetic/packaged-smoke", "default_branch": "main"}
	api := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths[r.Method+" "+r.URL.Path]++
		f.mu.Unlock()
		refuse := func() { f.forbidden.Add(1); w.WriteHeader(502) }
		if r.Method != "GET" || r.Host != "api.github.com" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" || r.ContentLength > 0 {
			refuse()
			return
		}
		f.mu.Lock()
		gate := f.nextObserver
		var started int64
		if r.URL.Path != "/repositories/991" {
			gate = nil
		} else if gate != nil {
			// Metadata and enrichment reserve the account independently. Hold
			// one request from each lane before permitting the explicit command.
			started = gate.startedCount.Add(1)
			if started == 2 {
				f.nextObserver = nil
			}
			f.observerRequests.Add(1)
		}
		f.mu.Unlock()
		if gate != nil {
			if started == 2 {
				close(gate.started)
			}
			select {
			case <-r.Context().Done():
				gate.cancelled.Add(1)
			case <-f.stopObservers:
			}
			if gate.finishedCount.Add(1) == 2 {
				close(gate.finished)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch r.URL.Path {
		case "/repositories/991":
			body = repo
		case "/repos/synthetic/packaged-smoke/pulls/2", "/repos/synthetic/packaged-smoke/pulls/3":
			number := 2
			if strings.HasSuffix(r.URL.Path, "/3") {
				number = 3
			}
			body = map[string]any{"number": number, "title": "Synthetic selection target", "state": "open", "merged": false, "head": map[string]any{"sha": strings.Repeat("a", 40), "repo": repo}, "base": map[string]any{"sha": strings.Repeat("b", 40), "ref": "main", "repo": repo}, "changed_files": 1, "additions": 3, "deletions": 2, "draft": false}
		default:
			refuse()
			return
		}
		if json.NewEncoder(w).Encode(body) != nil {
			f.forbidden.Add(1)
		}
	}))
	api.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	api.Config.ErrorLog = log.New(io.Discard, "", 0)
	api.StartTLS()
	t.Cleanup(func() { api.CloseClientConnections(); api.Close() })
	var tunnels sync.Map
	var wg sync.WaitGroup
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wg.Add(1)
		defer wg.Done()
		if r.Method != "CONNECT" || r.Host != "api.github.com:443" {
			f.forbidden.Add(1)
			w.WriteHeader(502)
			return
		}
		upstream, err := net.DialTimeout("tcp", api.Listener.Addr().String(), stepTimeout)
		if err != nil {
			f.forbidden.Add(1)
			w.WriteHeader(502)
			return
		}
		downstream, buffer, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			f.forbidden.Add(1)
			return
		}
		tunnels.Store(downstream, upstream)
		defer func() { downstream.Close(); upstream.Close(); tunnels.Delete(downstream) }()
		if _, err = buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		if buffer.Flush() != nil {
			return
		}
		done := make(chan struct{}, 2)
		go func() { io.Copy(upstream, buffer); done <- struct{}{} }()
		go func() { io.Copy(downstream, upstream); done <- struct{}{} }()
		<-done
		downstream.Close()
		upstream.Close()
		<-done
	}))
	proxy.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.proxy = proxy.URL
	t.Cleanup(func() {
		tunnels.Range(func(k, v any) bool { k.(net.Conn).Close(); v.(net.Conn).Close(); return true })
		proxy.CloseClientConnections()
		proxy.Close()
		joined := make(chan struct{})
		go func() { wg.Wait(); close(joined) }()
		select {
		case <-joined:
		case <-time.After(stepTimeout):
			t.Error("owned selection CONNECT handlers did not join")
		}
	})
	t.Cleanup(func() { close(f.stopObservers) })
	return f
}

func startSelectionDaemon(t *testing.T, ctx context.Context, binary, data string, env []string, extra ...string) *daemonProcess {
	t.Helper()
	args := append([]string{"--data-dir", data, "--listen", "127.0.0.1:0"}, extra...)
	d := &daemonProcess{command: exec.CommandContext(ctx, binary, args...), output: &listeningOutput{record: make(chan listeningRecord, 1)}, stderr: &boundedOutput{}, done: make(chan struct{})}
	d.command.Env, d.command.Stdout, d.command.Stderr = env, d.output, d.stderr
	d.command.WaitDelay = time.Second
	if err := d.command.Start(); err != nil {
		t.Fatal("packaged daemon could not start")
	}
	go func() { d.err = d.command.Wait(); close(d.done) }()
	t.Cleanup(func() { d.stop(t) })
	select {
	case record := <-d.output.record:
		host, _, err := net.SplitHostPort(record.Address)
		if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() || record.Event != "listening" || record.InstanceID == "" {
			t.Fatal("packaged daemon listening record was invalid")
		}
		d.instance, d.address = record.InstanceID, record.Address
	case <-d.done:
		// Report bounded fingerprints, never captured diagnostics or private values.
		diagnostic := d.stderr.bytes()
		t.Fatalf("packaged daemon exited before readiness (exit=%d stderr_bytes=%d stderr_sha256=%x)", d.command.ProcessState.ExitCode(), len(diagnostic), sha256.Sum256(diagnostic))
	case <-time.After(stepTimeout):
		t.Fatal("packaged daemon readiness exceeded five seconds")
	}
	return d
}

func selectionCertificate(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	now := time.Now()
	caPublic, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal("fixture CA generation failed")
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Disposable collection fixture CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, caPublic, caKey)
	if err != nil {
		t.Fatal("fixture CA signing failed")
	}
	leafPublic, leafKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal("fixture TLS generation failed")
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "api.github.com"}, DNSNames: []string{"api.github.com"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, leafPublic, caKey)
	if err != nil {
		t.Fatal("fixture TLS signing failed")
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal("fixture TLS key unavailable")
	}
	cert, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal("fixture TLS pair unavailable")
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})
}
