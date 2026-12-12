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
	"testing"
	"time"
)

const (
	busyQueueCount  = 35
	busyQueueMerged = 30
)

// A busy repository merges more PRs inside the recent window than one queue
// page holds. The queue shows only the newest ten, so the head jump and the
// overview head card both find the first open PR on the first page.
func TestPackagedBusyMergedHeadBrowserSmoke(t *testing.T) {
	in := packagedBrowserInput(t, "busy merged head", 45*time.Second)
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	t.Cleanup(deny.Close)
	env := []string{"HOME=" + in.private, "TMPDIR=" + in.private, "PATH=", "HTTP_PROXY=" + deny.URL, "HTTPS_PROXY=" + deny.URL, "NO_PROXY=127.0.0.1,localhost"}
	data := filepath.Join(in.private, "data")
	bootstrap := startDaemon(t, in.ctx, in.binary, data, env)
	rawAdmin, err := os.ReadFile(filepath.Join(data, "bootstrap-admin.token"))
	if err != nil || len(bytes.TrimSpace(rawAdmin)) == 0 {
		t.Fatal("disposable bootstrap credential unavailable")
	}
	admin := strings.TrimSpace(string(rawAdmin))
	bootstrap.stop(t)
	project, worker, _, credential := seedAccess(t, in.ctx, data, bootstrap.instance, admin, in.private)
	// Merged roughly every 80 minutes over the last 40 hours: all inside the
	// 48-hour recent window, newest last.
	seedBrowserQueue(t, in, data, bootstrap.instance, project, worker, admin, busyQueueCount, busyQueueMerged, busyQueueCount, func(at time.Time, number int64) time.Time {
		return at.Add(-time.Duration(busyQueueMerged-number) * 80 * time.Minute)
	})
	daemon := startDaemon(t, in.ctx, in.binary, data, env)
	executable, env := playwrightEnvironment(t, env)
	config := map[string]any{
		"origin": "http://" + daemon.address, "project": project, "credential_file": credential,
		"executable": executable, "proxy": deny.URL, "head": busyQueueMerged + 1, "shown": 10,
	}
	output, _ := in.runBrowserDriver(t, "busy_merged_head_browser.mjs", env, config)
	lines := bytes.Split(bytes.TrimSpace(output.bytes()), []byte("\n"))
	var result struct {
		State string `json:"state"`
	}
	t.Logf("busy merged head driver: %s", output.bytes())
	if len(lines) == 0 || json.Unmarshal(lines[len(lines)-1], &result) != nil || result.State != "PASS" {
		t.Fatal("busy repository hid the queue head behind recent merges")
	}
}
