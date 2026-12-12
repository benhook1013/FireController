//go:build packaged_smoke && linux

package packagedsmoke

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/server"
)

// TestPackagedMultiProjectBrowserSmoke checks real rendered multiproject-data and
// browser-session workflows against the unchanged supplied daemon.
func TestPackagedMultiProjectBrowserSmoke(t *testing.T) {
	in := packagedBrowserInput(t, "multiproject browser", 45*time.Second)
	ctx, private, binary := in.ctx, in.private, in.binary
	var external atomic.Int64
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { external.Add(1); w.WriteHeader(502) }))
	defer deny.Close()
	browserDeny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) }))
	defer browserDeny.Close()
	env := []string{"HOME=" + private, "USERPROFILE=" + private, "TMPDIR=" + private, "PATH=", "HTTP_PROXY=" + deny.URL, "HTTPS_PROXY=" + deny.URL, "NO_PROXY=127.0.0.1,localhost"}
	data := filepath.Join(private, "data")
	bootstrap := startDaemon(t, ctx, binary, data, env)
	health(t, ctx, bootstrap.address)
	adminBytes, err := os.ReadFile(filepath.Join(data, "bootstrap-admin.token"))
	if err != nil || len(bytes.TrimSpace(adminBytes)) == 0 {
		t.Fatal("private multiproject browser admin credential unavailable")
	}
	bootstrap.stop(t)
	project, worker, otherWorker, _ := seedAccess(t, ctx, data, bootstrap.instance, strings.TrimSpace(string(adminBytes)), private)
	credential := seedBrowserReadOnlyCredential(t, ctx, data, bootstrap.instance, project, strings.TrimSpace(string(adminBytes)), private)
	secondProject, secondWorker, secondOther := seedSecondBrowserProject(t, ctx, data, bootstrap.instance, strings.TrimSpace(string(adminBytes)))
	secondPrivate := filepath.Join(private, "second")
	if os.Mkdir(secondPrivate, 0700) != nil {
		t.Fatal("second credential directory unavailable")
	}
	secondCredential := seedBrowserReadOnlyCredential(t, ctx, data, bootstrap.instance, secondProject, strings.TrimSpace(string(adminBytes)), secondPrivate)

	daemon := startDaemon(t, ctx, binary, data, env)
	if daemon.instance != bootstrap.instance {
		t.Fatal("multiproject browser fixture identity changed")
	}
	health(t, ctx, daemon.address)
	executable, env := playwrightEnvironment(t, env)
	config := map[string]string{"origin": "http://" + daemon.address, "project": project, "worker": worker, "other_worker": otherWorker, "instance": daemon.instance, "admin_file": filepath.Join(data, "bootstrap-admin.token"), "credential_file": credential, "executable": executable, "proxy": browserDeny.URL, "second_project": secondProject, "second_worker": secondWorker, "second_other_worker": secondOther, "second_credential_file": secondCredential}
	if directory := browserProofDirectory(t); directory != "" {
		config["diagnostic_directory"] = directory
	}
	output, command := in.runBrowserDriver(t, "multiproject_browser_smoke.mjs", env, config)
	lines := bytes.Split(bytes.TrimSpace(output.bytes()), []byte("\n"))
	var result struct {
		State  string   `json:"state"`
		Checks []string `json:"checks"`
		Facts  struct {
			Requests      int `json:"requests"`
			FixtureWrites int `json:"fixture_writes"`
			PageErrors    int `json:"page_errors"`
			External      int `json:"external_requests"`
			DomainWrites  int `json:"browser_domain_writes"`
		} `json:"facts"`
	}
	if json.Unmarshal(lines[len(lines)-1], &result) != nil || result.State != "PASS" || len(result.Checks) != 5 || result.Facts.Requests == 0 || result.Facts.FixtureWrites != 8 || result.Facts.PageErrors != 0 || result.Facts.External != 0 || result.Facts.DomainWrites != 0 {
		t.Fatal("multiproject browser proof receipt invalid")
	}

	if external.Load() != 0 {
		t.Fatal("external daemon request")
	}
	daemon.stop(t)
	for _, pid := range []int{-output.browserPID(), -command.Process.Pid, daemon.command.Process.Pid} {
		if pid == 0 || pid == -1 || syscall.Kill(pid, 0) != syscall.ESRCH {
			t.Error("owned multiproject browser process survived clean shutdown")
		}
	}
}

func seedSecondBrowserProject(t *testing.T, ctx context.Context, data, instance, admin string) (string, string, string) {
	t.Helper()
	store, err := core.Open(ctx, data)
	if err != nil {
		t.Fatal("second stopped fixture unavailable")
	}
	defer store.Close()
	if store.InstanceID() != instance {
		t.Fatal("second fixture identity changed")
	}
	lookups := 0
	mux := server.New(store, server.WithRepositoryResolver(func(context.Context, string) (server.RepositoryIdentity, error) {
		lookups++
		return server.RepositoryIdentity{ID: 992, FullName: "synthetic/second-project"}, nil
	}))
	call := func(path string, body any) string {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal("second fixture JSON unavailable")
		}
		request := httptest.NewRequest("POST", path, bytes.NewReader(raw)).WithContext(ctx)
		request.Header.Set("Authorization", "Bearer "+admin)
		request.Header.Set("X-FC-Instance", instance)
		request.Header.Set("Idempotency-Key", core.NewID("multiproject"))
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		var result struct {
			ID string `json:"id"`
		}
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.ID == "" {
			t.Fatal("second trusted setup refused")
		}
		return result.ID
	}
	project := call("/api/v1/projects", map[string]any{"name": "Second project", "repository": "synthetic/second-project"})
	worker := call("/api/v1/projects/"+project+"/workers", map[string]any{"name": "Second builder"})
	other := call("/api/v1/projects/"+project+"/workers", map[string]any{"name": "Second inspector"})
	if lookups != 1 {
		t.Fatal("unexpected second fixture lookup")
	}
	return project, worker, other
}
