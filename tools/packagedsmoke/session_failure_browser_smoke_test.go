//go:build packaged_smoke && linux

package packagedsmoke

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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
)

// TestPackagedSessionFailureBrowserSmoke checks session renewal failures, live
// credential revocation and cookie eviction against the unchanged supplied daemon.
func TestPackagedSessionFailureBrowserSmoke(t *testing.T) {
	in := packagedBrowserInput(t, "second session browser", 65*time.Second)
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
		t.Fatal("private second session browser admin credential unavailable")
	}
	bootstrap.stop(t)
	project, worker, otherWorker, writerCredential := seedAccess(t, ctx, data, bootstrap.instance, strings.TrimSpace(string(adminBytes)), private)
	credential := seedBrowserReadOnlyCredential(t, ctx, data, bootstrap.instance, project, strings.TrimSpace(string(adminBytes)), private)
	writerBytes, err := os.ReadFile(writerCredential)
	if err != nil {
		t.Fatal("writer fixture unavailable")
	}
	digest := sha256.Sum256(bytes.TrimSpace(writerBytes))
	store, err := core.Open(ctx, data)
	if err != nil {
		t.Fatal("stopped credential lookup unavailable")
	}
	var writerID string
	lookupErr := store.DB().QueryRowContext(ctx, "SELECT id FROM credentials WHERE token_sha256=?", hex.EncodeToString(digest[:])).Scan(&writerID)
	store.Close()
	if lookupErr != nil || writerID == "" {
		t.Fatal("writer credential identity unavailable")
	}

	daemon := startDaemon(t, ctx, binary, data, env)
	if daemon.instance != bootstrap.instance {
		t.Fatal("second session browser fixture identity changed")
	}
	health(t, ctx, daemon.address)
	executable, env := playwrightEnvironment(t, env)

	config := map[string]string{"origin": "http://" + daemon.address, "project": project, "worker": worker, "other_worker": otherWorker, "instance": daemon.instance, "admin_file": filepath.Join(data, "bootstrap-admin.token"), "credential_file": credential, "executable": executable, "proxy": browserDeny.URL, "writer_credential_file": writerCredential, "writer_credential_id": writerID}
	if directory := browserProofDirectory(t); directory != "" {
		config["diagnostic_directory"] = directory
	}
	output, command := in.runBrowserDriver(t, "session_failure_browser_smoke.mjs", env, config)
	lines := bytes.Split(bytes.TrimSpace(output.bytes()), []byte("\n"))
	var result struct {
		State  string   `json:"state"`
		Checks []string `json:"checks"`
		Facts  struct {
			Requests           int `json:"requests"`
			FixtureWrites      int `json:"fixture_writes"`
			PageErrors         int `json:"page_errors"`
			External           int `json:"external_requests"`
			DomainWrites       int `json:"browser_domain_writes"`
			Renewals           int `json:"renewals"`
			FailedRenewals     int `json:"failed_renewals"`
			Logouts            int `json:"logouts"`
			APICreatedSessions int `json:"api_created_sessions"`
			EvictedSessions    int `json:"evicted_sessions"`
			CookiePeak         int `json:"eviction_cookie_peak"`
		} `json:"facts"`
	}
	if json.Unmarshal(lines[len(lines)-1], &result) != nil || result.State != "PASS" || len(result.Checks) != 7 || result.Facts.Requests == 0 || result.Facts.FixtureWrites != 4 || result.Facts.PageErrors != 0 || result.Facts.External != 0 || result.Facts.DomainWrites != 0 || result.Facts.Renewals != 3 || result.Facts.FailedRenewals != 1 || result.Facts.Logouts != 5 || result.Facts.APICreatedSessions != 9 || result.Facts.EvictedSessions < 1 || result.Facts.EvictedSessions >= 9 || result.Facts.CookiePeak < 1 || result.Facts.CookiePeak > 8 {
		t.Fatal("second session browser proof receipt invalid")
	}

	if external.Load() != 0 {
		t.Fatal("external daemon request")
	}
	daemon.stop(t)
	for _, pid := range []int{-output.browserPID(), -command.Process.Pid, daemon.command.Process.Pid} {
		if pid == 0 || pid == -1 || syscall.Kill(pid, 0) != syscall.ESRCH {
			t.Error("owned second session browser process survived clean shutdown")
		}
	}
}
