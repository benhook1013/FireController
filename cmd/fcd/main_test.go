package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/apiroutes"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/server"
)

type output struct {
	sync.Mutex
	data  bytes.Buffer
	ready chan struct{}
	once  sync.Once
}

func (o *output) Write(data []byte) (int, error) {
	o.Lock()
	defer o.Unlock()
	n, err := o.data.Write(data)
	if bytes.Contains(o.data.Bytes(), []byte("\n")) {
		o.once.Do(func() { close(o.ready) })
	}
	return n, err
}
func (o *output) String() string { o.Lock(); defer o.Unlock(); return o.data.String() }

// This watchdog preserves the predecessor's cold startup bound. HTTP
// readiness and shutdown keep their independent, tighter checks.
func awaitDaemonListening(t *testing.T, cancel context.CancelFunc, stdout, stderr *output, done <-chan int, joined *bool) map[string]string {
	t.Helper()
	start := time.Now()
	watchdog := time.NewTimer(15 * time.Second)
	defer watchdog.Stop()
	select {
	case <-stdout.ready:
	case code := <-done:
		*joined = true
		cancel()
		t.Fatalf("daemon stopped before listening: code=%d diagnostics=%s", code, stderr.String())
	case <-watchdog.C:
		cancel()
		select {
		case code := <-done:
			t.Fatalf("daemon did not announce listening after %s: canceled with code=%d diagnostics=%s", time.Since(start), code, stderr.String())
		case <-time.After(6 * time.Second):
			t.Fatalf("daemon did not announce listening and did not stop after cancellation: diagnostics=%s", stderr.String())
		}
	}
	var started map[string]string
	if err := json.Unmarshal([]byte(stdout.String()), &started); err != nil {
		cancel()
		t.Fatalf("invalid daemon listening event: %v", err)
	}
	if started["event"] != "listening" || started["address"] == "" || started["instance_id"] == "" {
		cancel()
		t.Fatal("daemon did not announce listening with a bound address and instance identity")
	}
	t.Logf("daemon announced listening after %s", time.Since(start))
	return started
}

func TestExecutableBootIdentityAndGracefulRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	// Seed a pre-conversion database. The daemon must convert it before
	// announcing readiness and retain the existing instance on restart.
	original, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	instance := original.InstanceID()
	var originalMode int
	err = original.DB().QueryRowContext(t.Context(), "PRAGMA auto_vacuum").Scan(&originalMode)
	closeErr := original.Close()
	if err != nil || closeErr != nil || originalMode != 0 {
		t.Fatalf("expected legacy NONE database: mode=%d, query=%v, close=%v", originalMode, err, closeErr)
	}
	for _, listen := range []string{"127.0.0.1:0", "localhost:0"} {
		ctx, cancel := context.WithCancel(t.Context())
		stdout := &output{ready: make(chan struct{})}
		stderr := &output{ready: make(chan struct{})}
		done := make(chan int, 1)
		joined := false
		t.Cleanup(func() {
			cancel()
			if !joined {
				select {
				case <-done:
				case <-time.After(6 * time.Second):
					t.Error("daemon did not stop after test cancellation")
				}
			}
		})
		phase, startupLimit := "warm restart", 5*time.Second
		if instance == "" {
			// Cold installation applies every domain migration. Keep that setup
			// separate from the tighter existing-instance readiness bound.
			phase, startupLimit = "cold schema installation", 15*time.Second
		}
		startedAt := time.Now()
		go func() { done <- run(ctx, []string{"--data-dir", dir, "--listen", listen}, stdout, stderr) }()
		select {
		case <-stdout.ready:
		case code := <-done:
			joined = true
			cancel()
			t.Fatalf("startup stopped: code=%d diagnostics=%s", code, stderr.String())
		case <-time.After(startupLimit):
			cancel()
			t.Fatalf("%s deadline after %s: diagnostics=%s", phase, startupLimit, stderr.String())
		}
		t.Logf("%s completed in %s", phase, time.Since(startedAt))
		var started map[string]string
		if err := json.Unmarshal([]byte(stdout.String()), &started); err != nil {
			cancel()
			t.Fatalf("invalid daemon listening event: %v", err)
		}
		if started["event"] != "listening" || started["address"] == "" || started["instance_id"] == "" {
			cancel()
			t.Fatal("daemon did not announce listening with a bound address and instance identity")
		}
		db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		var vacuumMode int
		err = db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&vacuumMode)
		closeErr := db.Close()
		if err != nil || closeErr != nil || vacuumMode != 2 {
			cancel()
			t.Fatalf("daemon listened before enabling incremental vacuum: mode=%d, query=%v, close=%v", vacuumMode, err, closeErr)
		}
		host, _, err := net.SplitHostPort(started["address"])
		if err != nil || host != "127.0.0.1" {
			cancel()
			t.Fatalf("listener %s did not bind pinned IPv4 loopback: %s", listen, started["address"])
		}
		if instance != started["instance_id"] {
			cancel()
			t.Fatal("daemon changed existing instance")
		}
		transport := &http.Transport{DisableKeepAlives: true}
		client := &http.Client{Timeout: time.Second, Transport: transport}
		response, err := client.Get("http://" + started["address"] + "/readyz")
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != 200 {
			cancel()
			t.Fatal("not ready")
		}
		for _, route := range []string{
			"/api/v1/projects/untrusted/jobs",
			"/api/v1/projects/untrusted/inbox/untrusted",
			"/api/v1/projects/untrusted/reviews/queue",
			"/api/v1/projects/untrusted/reviews/operations/review_operation_" + strings.Repeat("a", 32),
			"/api/v1/projects/untrusted/reviews/evidence/review_evidence_" + strings.Repeat("a", 32),
			"/api/v1/projects/untrusted/reviews/evidence/review_evidence_" + strings.Repeat("a", 32) + "/adjudication",
			"/api/v1/projects/untrusted/reviews/pulls/1",
			"/api/v1/projects/untrusted/reviews/pulls/1/runs",
			"/api/v1/projects/untrusted/reviews/runs/review_run_" + strings.Repeat("a", 32),
		} {
			response, err = client.Get("http://" + started["address"] + route)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			if response.StatusCode != http.StatusUnauthorized {
				cancel()
				t.Fatalf("domain route %s not registered with authentication: %d", route, response.StatusCode)
			}
		}
		data, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		token := strings.TrimSpace(string(data))
		req, _ := http.NewRequest("GET", "http://"+started["address"]+"/api/v1/instance", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		response, err = client.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || response.StatusCode != 200 || !bytes.Contains(body, []byte(instance)) {
			cancel()
			t.Fatal("authenticated instance inspection failed")
		}
		transport.CloseIdleConnections()
		cancel()
		select {
		case code := <-done:
			joined = true
			if code != 0 {
				t.Fatalf("shutdown code=%d diagnostics=%s", code, stderr.String())
			}
		case <-time.After(6 * time.Second):
			t.Fatal("shutdown deadline")
		}
		if strings.Contains(stdout.String()+stderr.String(), token) || stderr.String() != "" {
			t.Fatal("startup/shutdown emitted credential or diagnostics")
		}
	}
}

type listenerAddress struct {
	net.Listener
	address net.Addr
}

func (l listenerAddress) Addr() net.Addr { return l.address }

func TestBoundListenerRejectsUnsafeOrUnexpectedAddressAndClosesSocket(t *testing.T) {
	for _, test := range []struct {
		name    string
		address net.Addr
	}{
		{"public TCP", &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 8080}},
		{"unspecified TCP", &net.TCPAddr{IP: net.IPv4zero, Port: 8080}},
		{"unexpected address type", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}},
		{"missing TCP address", (*net.TCPAddr)(nil)},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			if validateLoopbackListener(listenerAddress{Listener: listener, address: test.address}) {
				t.Fatal("unsafe bound address accepted")
			}
			if _, err := listener.Accept(); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("rejected listener socket was not closed: %v", err)
			}
		})
	}
}

func TestConfigurationRejectsNonLoopbackBeforeCreatingState(t *testing.T) {
	for _, address := range []string{"0.0.0.0:8080", "[::]:8080", "controller.example:8080", "127.0.0.1:65536", "127.0.0.1:bad"} {
		dir := filepath.Join(t.TempDir(), "absent")
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), []string{"--data-dir", dir, "--listen", address}, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Fatal("unsafe listener accepted")
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("invalid configuration created state")
		}
	}
}

func TestInvalidGitHubCredentialRejectsBeforeCreatingState(t *testing.T) {
	for _, kind := range []string{"missing", "directory", "empty", "malformed", "nonprivate"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "nonprivate" && runtime.GOOS == "windows" {
				t.Skip("Unix permission bits are not Windows access-control proof")
			}
			root := t.TempDir()
			tokenPath := filepath.Join(root, "operator.token")
			switch kind {
			case "directory":
				if err := os.Mkdir(tokenPath, 0700); err != nil {
					t.Fatal(err)
				}
			case "empty", "malformed", "nonprivate":
				data := ""
				if kind == "malformed" {
					data = "synthetic token with spaces"
				}
				if kind == "nonprivate" {
					data = "synthetic-private-token"
				}
				if err := os.WriteFile(tokenPath, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				if kind == "nonprivate" {
					if err := os.Chmod(tokenPath, 0644); err != nil {
						t.Fatal(err)
					}
				}
			}
			dataDir := filepath.Join(root, "must-remain-absent")
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), []string{"--data-dir", dataDir, "--listen", "127.0.0.1:0", "--github-token-file", tokenPath}, &stdout, &stderr)
			if code != 3 || stdout.Len() != 0 || !strings.Contains(stderr.String(), `"code":"configuration_invalid"`) || strings.Contains(stderr.String(), tokenPath) || strings.Contains(stderr.String(), "synthetic") {
				t.Fatalf("invalid credential diagnostic or exit: code=%d", code)
			}
			if _, err := os.Lstat(dataDir); !os.IsNotExist(err) {
				t.Fatal("invalid optional credential created persistent state")
			}
		})
	}
}

func TestHTTPShutdownDrainsRequestsBeforeForcedClose(t *testing.T) {
	t.Run("production drain covers composed project creation", func(t *testing.T) {
		const projectCreateBudget = (5 + 2 + 2) * time.Second // resolve, admission, transaction
		if httpShutdownDrainBudget <= projectCreateBudget {
			t.Fatalf("HTTP drain budget %s must leave time after the composed request budget %s", httpShutdownDrainBudget, projectCreateBudget)
		}
	})

	t.Run("request survives signal cancellation while draining", func(t *testing.T) {
		signalContext, cancelSignal := context.WithCancel(context.Background())
		defer cancelSignal()
		entered := make(chan struct{})
		release := make(chan struct{})
		requestCanceled := make(chan struct{})
		srv := newHTTPServer(signalContext, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			select {
			case <-release:
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
				close(requestCanceled)
			}
		}))
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(listener) }()
		responseDone := make(chan error, 1)
		go func() {
			response, requestErr := http.Get("http://" + listener.Addr().String())
			if requestErr == nil {
				_ = response.Body.Close()
			}
			responseDone <- requestErr
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("request did not enter handler")
		}
		cancelSignal()
		select {
		case <-requestCanceled:
			t.Fatal("signal cancellation aborted the in-flight request")
		default:
		}
		shutdownDone := make(chan error, 1)
		go func() { shutdownDone <- shutdownHTTPServer(srv, httpShutdownDrainBudget) }()
		select {
		case err := <-shutdownDone:
			t.Fatalf("shutdown did not wait for in-flight request: %v", err)
		case <-time.After(25 * time.Millisecond):
		}
		close(release)
		select {
		case err := <-shutdownDone:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("graceful drain did not finish")
		}
		if err := <-responseDone; err != nil {
			t.Fatal(err)
		}
		if err := <-serveDone; !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("serve result: %v", err)
		}
	})

	t.Run("deadline forces close", func(t *testing.T) {
		signalContext, cancelSignal := context.WithCancel(context.Background())
		defer cancelSignal()
		entered := make(chan struct{})
		requestCanceled := make(chan struct{})
		srv := newHTTPServer(signalContext, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done()
			close(requestCanceled)
		}))
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = srv.Serve(listener) }()
		go func() {
			response, requestErr := http.Get("http://" + listener.Addr().String())
			if requestErr == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("request did not enter handler")
		}
		cancelSignal()
		started := time.Now()
		if err := shutdownHTTPServer(srv, 40*time.Millisecond); err == nil {
			t.Fatal("expected bounded shutdown to force-close stuck handler")
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("bounded shutdown took too long: %s", elapsed)
		}
		select {
		case <-requestCanceled:
		case <-time.After(time.Second):
			t.Fatal("forced close did not cancel request")
		}
	})
}

func TestHTTPShutdownDetachesLongReviewWaitsAndKeepsAcceptedWork(t *testing.T) {
	f := newObserverTestFixture(t)
	lifetime, cancelWaits := context.WithCancel(context.Background())
	defer cancelWaits()
	capabilities := []reviewexec.Capability{
		{ID: "failed", Provider: "coderabbit", Account: "failed", Channels: []string{"hosted"}},
		{ID: "sibling", Provider: "coderabbit", Account: "sibling", Channels: []string{"hosted"}},
	}
	engine, err := reviewexec.New(f.store, capabilities, reviewexec.WithResultWaitLifetime(lifetime))
	if err != nil {
		t.Fatal(err)
	}
	mux := server.New(f.store)
	engine.Register(mux)
	srv := newHTTPServer(context.Background(), mux)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(listener) }()
	defer func() {
		_ = srv.Close()
		_ = listener.Close()
	}()

	project := "failed"
	// Independent projects allow both waits to be admitted while preserving
	// the one-unfinished-request guard for each project/PR/channel.
	postPath := "/api/v1/projects/sibling/reviews/requests"
	getReceipt, err := engine.Enqueue(t.Context(), f.scope(t, project), "shutdown-get-seed", reviewexec.Request{ExpectedConfigurationRevision: 1, PullNumber: 1, Channel: "hosted", HeadSHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	var getOperation reviewexec.Receipt
	if json.Unmarshal(getReceipt, &getOperation) != nil {
		t.Fatal("GET wait fixture receipt is invalid")
	}
	getPath := "/api/v1/projects/" + project + "/reviews/operations/" + getOperation.ID
	body, err := json.Marshal(reviewexec.Request{ExpectedConfigurationRevision: 1, PullNumber: 1, Channel: "hosted", HeadSHA: strings.Repeat("b", 40)})
	if err != nil {
		t.Fatal(err)
	}
	startRequest := func(method, path, key, data string) <-chan struct {
		status int
		body   string
	} {
		done := make(chan struct {
			status int
			body   string
		}, 1)
		go func() {
			request, requestErr := http.NewRequest(method, "http://"+listener.Addr().String()+path, strings.NewReader(data))
			if requestErr != nil {
				done <- struct {
					status int
					body   string
				}{0, requestErr.Error()}
				return
			}
			request.Header.Set("Authorization", "Bearer "+f.admin)
			request.Header.Set("X-FC-Instance", f.store.InstanceID())
			request.Header.Set("Prefer", "wait=900")
			if key != "" {
				request.Header.Set("Idempotency-Key", key)
			}
			response, requestErr := (&http.Client{Timeout: 8 * time.Second}).Do(request)
			if requestErr != nil {
				done <- struct {
					status int
					body   string
				}{0, requestErr.Error()}
				return
			}
			defer response.Body.Close()
			content, _ := io.ReadAll(response.Body)
			done <- struct {
				status int
				body   string
			}{response.StatusCode, string(content)}
		}()
		return done
	}
	postDone := startRequest(http.MethodPost, postPath, "shutdown-post", string(body))
	getDone := startRequest(http.MethodGet, getPath, "", "")
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var count int
		if err = f.store.DB().QueryRow(`SELECT count(*) FROM review_operations`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case result := <-postDone:
		t.Fatal("long POST returned before lifecycle shutdown", result.status, result.body)
	case result := <-getDone:
		t.Fatal("long GET returned before lifecycle shutdown", result.status, result.body)
	case <-time.After(40 * time.Millisecond):
	}
	started := time.Now()
	cancelWaits()
	if err = shutdownHTTPServer(srv, 5*time.Second); err != nil {
		t.Fatal("lifecycle waits forced HTTP shutdown", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatal("wait cancellation did not make daemon shutdown prompt", elapsed)
	}
	for index, done := range []<-chan struct {
		status int
		body   string
	}{postDone, getDone} {
		select {
		case result := <-done:
			var accepted reviewexec.Receipt
			postAccepted := index == 0 && result.status == http.StatusAccepted && json.Unmarshal([]byte(result.body), &accepted) == nil && accepted.State == "queued" && accepted.Revision == 1 && strings.HasPrefix(accepted.ID, "review_operation_") && !strings.Contains(result.body, "outcome_unknown")
			getCanceled := index == 1 && result.status == http.StatusServiceUnavailable && strings.Contains(result.body, `"code":"overloaded"`) && !strings.Contains(result.body, `"state":"completed"`)
			if !postAccepted && !getCanceled {
				t.Fatal("accepted wait returned unsafe shutdown response", result.status, result.body)
			}
		case <-time.After(time.Second):
			t.Fatal("shutdown did not release a result waiter")
		}
	}
	if err = <-serveDone; !errors.Is(err, http.ErrServerClosed) {
		t.Fatal("server did not finish graceful shutdown", err)
	}
	var queued, receipts, queuedProjects int
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM review_operations WHERE state='queued'`).Scan(&queued); err != nil || queued != 2 {
		t.Fatal("shutdown changed accepted operations", queued, err)
	}
	if err = f.store.DB().QueryRow(`SELECT count(DISTINCT project_id) FROM review_operations WHERE state='queued' AND project_id IN ('failed','sibling')`).Scan(&queuedProjects); err != nil || queuedProjects != 2 {
		t.Fatal("shutdown changed the independent accepted project scopes", queuedProjects, err)
	}
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM receipts WHERE operation='reviews.request'`).Scan(&receipts); err != nil || receipts != 2 {
		t.Fatal("shutdown changed accepted receipts", receipts, err)
	}
}

func TestDaemonRouteIndex(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	store, err := core.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	adminBytes, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	admin := strings.TrimSpace(string(adminBytes))
	const reader = "synthetic-route-index-reader-token-000000"
	sum := sha256.Sum256([]byte(reader))
	for _, statement := range []string{
		`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('index-project','Private project name',1,'private/repository')`,
		`INSERT INTO credentials(id,principal_id,token_sha256,is_admin,revoked) VALUES('index-credential','private-principal','` + fmt.Sprintf("%x", sum) + `',0,0)`,
		`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('index-credential','index-project',1,0)`,
	} {
		if _, err := store.DB().ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	execution, err := reviewexec.New(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := newDaemonRoutes(ctx, store, execution, server.WithBrowser(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})))
	request := func(path, credential string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
			req.Header.Set("X-FC-Instance", store.InstanceID())
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	if got := request("/api/v1", ""); got.Code != http.StatusUnauthorized || strings.Contains(got.Body.String(), `"routes"`) {
		t.Fatalf("unauthenticated index returned status %d", got.Code)
	}
	got := request("/api/v1", reader)
	if got.Code != http.StatusOK {
		t.Fatalf("scoped index returned status %d", got.Code)
	}
	if adminIndex := request("/api/v1", admin); adminIndex.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), adminIndex.Body.Bytes()) {
		t.Fatal("different credentials must receive the same static index")
	}
	for _, sensitive := range []string{reader, admin, "index-project", "private-principal", "private/repository", "Private project name", store.InstanceID()} {
		if strings.Contains(got.Body.String(), sensitive) {
			t.Fatal("index includes instance data")
		}
	}
	var index apiroutes.Index
	if err := json.Unmarshal(got.Body.Bytes(), &index); err != nil {
		t.Fatal(err)
	}
	if index.MethodScope == "" || !slices.Equal(index.Routes, mux.Index().Routes) {
		t.Fatal("index does not match the production recorder")
	}
	for i, route := range index.Routes {
		if !strings.HasPrefix(route.Path, "/api/v1") || route.Method == http.MethodHead {
			t.Fatalf("unexpected route %v", route)
		}
		if i > 0 {
			prev := index.Routes[i-1]
			if prev.Path > route.Path || prev.Path == route.Path && prev.Method >= route.Method {
				t.Fatalf("index not strictly ordered: %v before %v", prev, route)
			}
		}
		if route.Method == http.MethodPost && (strings.HasSuffix(route.Path, "/{job_id}/updates") || strings.HasSuffix(route.Path, "/{job_id}/checkpoints")) {
			t.Fatalf("compatibility write advertised: %v", route)
		}
		for _, excluded := range []string{"/browser-session", "/credentials", "/operator/", "/hooks/", "/{project_id}/publication", "/map/import", "/adoption-obligations/preview", "/adoption-obligations/apply"} {
			if strings.Contains(route.Path, excluded) {
				t.Fatalf("non-client route advertised: %v", route)
			}
		}
	}
	for _, route := range []apiroutes.Route{
		{Method: "GET", Path: "/api/v1"},
		{Method: "GET", Path: "/api/v1/instance"},
		{Method: "GET", Path: "/api/v1/projects/{project_id}/jobs"},
		{Method: "GET", Path: "/api/v1/projects/{project_id}/presentation"},
		{Method: "GET", Path: "/api/v1/projects/{project_id}/map/entries"},
		{Method: "GET", Path: "/api/v1/projects/{project_id}/reviews/activity"},
		{Method: "GET", Path: "/api/v1/projects/{project_id}/inbox/{worker_id}"},
		{Method: "POST", Path: "/api/v1/projects/{project_id}/reviews/requests"},
		{Method: "POST", Path: "/api/v1/projects/{project_id}/reviews/ci/watch"},
		{Method: "GET", Path: "/api/v1/projects/{project_id}/message-events/stream"},
		{Method: "GET", Path: "/api/v1/projects/{project_id}/project-events/stream"},
		{Method: "GET", Path: "/api/v1/public/projects/{slug}/events"},
	} {
		if !slices.Contains(index.Routes, route) {
			t.Errorf("missing production route %v", route)
		}
	}
	if fallback := request("/", ""); fallback.Code != http.StatusTeapot {
		t.Fatalf("browser fallback no longer mounted: %d", fallback.Code)
	}
}
