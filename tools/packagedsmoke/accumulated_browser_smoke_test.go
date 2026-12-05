//go:build packaged_smoke && linux

package packagedsmoke

import (
	"bytes"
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
)

// TestPackagedAccumulatedBrowserSmoke checks real rendered accumulated-data and
// browser-session workflows against the unchanged supplied daemon.
func TestPackagedAccumulatedBrowserSmoke(t *testing.T) {
	in := packagedBrowserInput(t, "accumulated browser", 45*time.Second)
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
		t.Fatal("private accumulated browser admin credential unavailable")
	}
	bootstrap.stop(t)
	project, worker, otherWorker, _ := seedAccess(t, ctx, data, bootstrap.instance, strings.TrimSpace(string(adminBytes)), private)
	credential := seedBrowserReadOnlyCredential(t, ctx, data, bootstrap.instance, project, strings.TrimSpace(string(adminBytes)), private)
	daemon := startDaemon(t, ctx, binary, data, env)
	if daemon.instance != bootstrap.instance {
		t.Fatal("accumulated browser fixture identity changed")
	}
	health(t, ctx, daemon.address)
	executable, env := playwrightEnvironment(t, env)
	config := map[string]string{"origin": "http://" + daemon.address, "project": project, "worker": worker, "other_worker": otherWorker, "instance": daemon.instance, "admin_file": filepath.Join(data, "bootstrap-admin.token"), "credential_file": credential, "executable": executable, "proxy": browserDeny.URL}
	if directory := browserProofDirectory(t); directory != "" {
		config["diagnostic_directory"] = directory
	}
	output, command := in.runBrowserDriver(t, "accumulated_browser_smoke.mjs", env, config)
	lines := bytes.Split(bytes.TrimSpace(output.bytes()), []byte("\n"))
	var result struct {
		State  string   `json:"state"`
		Checks []string `json:"checks"`
		Facts  struct {
			Requests          int `json:"requests"`
			FixtureWrites     int `json:"fixture_writes"`
			PageErrors        int `json:"page_errors"`
			External          int `json:"external_requests"`
			DomainWrites      int `json:"browser_domain_writes"`
			DeliveryBodyBytes int `json:"delivery_last_body_bytes"`
			DeliverySaved     int `json:"delivery_avoided_json_bytes"`
		} `json:"facts"`
	}
	if json.Unmarshal(lines[len(lines)-1], &result) != nil || result.State != "PASS" || len(result.Checks) != 8 || result.Facts.Requests == 0 || result.Facts.FixtureWrites != 108 || result.Facts.PageErrors != 0 || result.Facts.External != 0 || result.Facts.DomainWrites != 0 || result.Facts.DeliveryBodyBytes <= 0 || result.Facts.DeliverySaved <= 0 {
		t.Fatal("accumulated browser proof receipt invalid")
	}

	if external.Load() != 0 {
		t.Fatal("external daemon request")
	}
	daemon.stop(t)
	for _, pid := range []int{-output.browserPID(), -command.Process.Pid, daemon.command.Process.Pid} {
		if pid == 0 || pid == -1 || syscall.Kill(pid, 0) != syscall.ESRCH {
			t.Error("owned accumulated browser process survived clean shutdown")
		}
	}
}
