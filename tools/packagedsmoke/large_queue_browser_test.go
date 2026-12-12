//go:build packaged_smoke && linux

package packagedsmoke

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/server"
)

const (
	largeQueueCount   = 250
	largeQueueMerged  = 240
	largeQueueRemoved = 249
)

func TestPackagedLargeQueueBrowserSmoke(t *testing.T) {
	in := packagedBrowserInput(t, "large review queue", 45*time.Second)
	var daemonExternal atomic.Int64
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		daemonExternal.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(deny.Close)
	browserDeny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(browserDeny.Close)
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
	queue := seedLargeBrowserQueue(t, in, data, bootstrap.instance, project, worker, admin)
	daemon := startDaemon(t, in.ctx, in.binary, data, env)
	if daemon.instance != bootstrap.instance {
		t.Fatal("fixture instance changed")
	}
	origin := "http://" + daemon.address
	prefix := origin + "/api/v1/projects/" + project + "/reviews"
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: stepTimeout}
	read := func(path string, value any) {
		t.Helper()
		r, err := http.NewRequestWithContext(in.ctx, http.MethodGet, prefix+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+admin)
		r.Header.Set("X-FC-Instance", daemon.instance)
		r.Header.Set("X-FC-Worker", worker)
		response, err := client.Do(r)
		if err != nil {
			t.Fatal("large queue GET failed", err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
		if err != nil || response.StatusCode != http.StatusOK || bytes.Contains(body, []byte(admin)) {
			t.Fatalf("large queue GET %s returned status %d", strings.Split(path, "?")[0], response.StatusCode)
		}
		decode(t, body, value)
	}
	checkViews := func(want []int64, revision int64) {
		t.Helper()
		var configuration reviewexec.ExecutionConfiguration
		read("/execution/configuration", &configuration)
		if configuration.Revision != revision || !configuration.Paused || !slices.Equal(configuration.Queue, want) {
			t.Fatalf("execution configuration revision=%d entries=%d, expected revision=%d entries=%d", configuration.Revision, len(configuration.Queue), revision, len(want))
		}
		var current []int64
		cursor := ""
		for page := 1; ; page++ {
			var result reviews.QueueResponse
			read("/queue?limit=100&cursor="+url.QueryEscape(cursor), &result)
			for _, pull := range result.Items {
				current = append(current, pull.Number)
			}
			if !result.HasMore {
				break
			}
			if result.Cursor == "" || result.Cursor == cursor || page == 3 {
				t.Fatal("queue continuation did not reach the tail")
			}
			cursor = result.Cursor
		}
		if !slices.Equal(current, want) {
			t.Fatalf("queue API differs from scheduler %d / %d entries", len(current), len(want))
		}
		var active reviews.ActiveQueueResponse
		read("/queue/active?limit=100", &active)
		var activeNumbers []int64
		for _, pull := range active.Items {
			activeNumbers = append(activeNumbers, pull.Number)
		}
		if active.HasMore || !slices.Equal(activeNumbers, want[largeQueueMerged:]) {
			t.Fatalf("unexpected active queue %v", activeNumbers)
		}
	}
	checkViews(queue, 1)
	executable, env := playwrightEnvironment(t, env)
	config := map[string]any{
		"origin": origin, "instance": daemon.instance, "project": project, "worker": worker, "credential_file": credential,
		"executable": executable, "proxy": browserDeny.URL, "entries": largeQueueCount, "merged": largeQueueMerged, "retired": largeQueueRemoved,
	}
	output, _ := in.runBrowserDriver(t, "large_queue_browser.mjs", env, config)
	lines := bytes.Split(bytes.TrimSpace(output.bytes()), []byte("\n"))
	var result struct {
		State       string `json:"state"`
		HistorySize int    `json:"history_size"`
		RemoveCalls int    `json:"remove_calls"`
	}
	if len(lines) != 2 || json.Unmarshal(lines[1], &result) != nil || result.State != "PASS" || result.HistorySize != largeQueueMerged || result.RemoveCalls != 1 {
		t.Fatal("large queue browser did not verify the full history and one guarded removal")
	}
	checkViews(slices.Delete(slices.Clone(queue), largeQueueRemoved-1, largeQueueRemoved), 2)
	if daemonExternal.Load() != 0 {
		t.Fatal("queue fixture attempted external provider access")
	}
	t.Logf("queue browser exercised %d PRs (%d merged), with scheduler and paged API agreeing after one removal", largeQueueCount, largeQueueMerged)
}

func seedLargeBrowserQueue(t *testing.T, in browserSmokeInput, data, instance, project, worker, admin string) []int64 {
	t.Helper()
	return seedBrowserQueue(t, in, data, instance, project, worker, admin, largeQueueCount, largeQueueMerged, largeQueueRemoved, func(at time.Time, number int64) time.Time {
		return at.Add(-10 * 24 * time.Hour).Add(time.Duration(number) * time.Minute)
	})
}

// seedBrowserQueue stores count PRs: 1..merged merged at mergedAt, the rest
// open; retained and the last PR carry one finished run.
func seedBrowserQueue(t *testing.T, in browserSmokeInput, data, instance, project, worker, admin string, count, merged, retained int, mergedAt func(time.Time, int64) time.Time) []int64 {
	t.Helper()
	store, err := core.Open(in.ctx, data)
	if err != nil {
		t.Fatal("stopped queue fixture unavailable", err)
	}
	defer store.Close()
	const capability = "queue-browser-fixture"
	engine, err := reviewexec.New(store, []reviewexec.Capability{{ID: capability, Provider: "coderabbit", Account: capability, Channels: []string{"cli"}}}, reviewexec.WithNativeProjection())
	if err != nil {
		t.Fatal(err)
	}
	mux := server.New(store)
	reviews.Register(mux, store)
	engine.Register(mux)
	call := func(path, key string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project+"/reviews"+path, bytes.NewReader(raw)).WithContext(in.ctx)
		r.Header.Set("Authorization", "Bearer "+admin)
		r.Header.Set("X-FC-Instance", instance)
		r.Header.Set("X-FC-Worker", worker)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusCreated {
			t.Fatalf("large queue seed %s status %d: %s", path, w.Code, w.Body.String())
		}
	}
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	var zero int64
	queue := make([]int64, count)
	pulls := make([]reviews.PullInput, count)
	for i := range pulls {
		number := int64(i + 1)
		queue[i] = number
		pull := reviews.PullInput{
			Number: number, Title: fmt.Sprintf("Synthetic queue PR %d", number), State: "open", Complete: true,
			HeadSHA: fmt.Sprintf("%040x", number), BaseRef: "main", BaseSHA: strings.Repeat("b", 40),
			CIState: "unknown", Mergeability: "unknown",
		}
		if number <= int64(merged) {
			pull.State = "merged"
			pull.MergedAt = mergedAt(at, number).Format(time.RFC3339)
		}
		if number == int64(retained) || number == int64(count) {
			pull.Runs = []reviews.RunInput{{
				SourceRunID: fmt.Sprintf("retained-run-%d", number), Channel: "cli", HeadSHA: pull.HeadSHA, Reviewer: "Synthetic reviewer",
				Scope: "full", Outcome: "completed", Attributable: true, Complete: true, Finalized: true,
				StartedAt: at.Add(-time.Minute).Format(time.RFC3339), FinishedAt: at.Format(time.RFC3339),
				Found: 1, Accepted: 1, Findings: []reviews.Finding{{
					SourceFindingID: fmt.Sprintf("synthetic-finding-%d", number), Title: fmt.Sprintf("Retained result for PR %d", number),
					Detail: "Synthetic review evidence.", Severity: "medium", Disposition: "accepted",
				}},
			}}
		}
		pulls[i] = pull
	}
	call("/observations", "seed-large-queue-observation", reviews.ObservationRequest{
		ExpectedRevision: &zero, RepositoryID: 991, Source: capability, ObservedAt: at.Format(time.RFC3339), Queue: pulls,
	})
	call("/execution/configuration", "seed-large-queue-configuration", reviewexec.Configuration{
		ExpectedRevision: &zero, CapabilityID: capability, Mode: "independent", Channels: []string{"cli"}, Queue: queue, Paused: true,
	})
	return queue
}
