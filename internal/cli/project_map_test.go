package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
)

func mapCLIService(t *testing.T) *serviceFixture {
	t.Helper()
	f := setupServiceFixture(t)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	projectmap.Register(mux, f.store)
	f.handler = mux
	return f
}
func mapCLIFile(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "entry.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func rawReceipt(t *testing.T, value any) string {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}
func mapLedgerCounts(t *testing.T, f *serviceFixture) []int {
	t.Helper()
	var result []int
	for _, table := range []string{"events", "receipts"} {
		var n int
		if err := f.store.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		result = append(result, n)
	}
	return result
}
func TestProjectMapCommandsRejectFilesAndArgumentsBeforeCredentials(t *testing.T) {
	dir := t.TempDir()
	valid := mapCLIFile(t, map[string]any{"kind": "workstream", "title": "Good"})
	for _, body := range [][]byte{[]byte(`{"kind":"workstream","title":"PRIVATE","Title":"alias"}`), []byte(`{"kind":"workstream","title":"PRIVATE","title":"again"}`), []byte(`{"kind":"workstream","title":null}`), []byte(`{"kind":"return_point","title":"PRIVATE","where":"wrong"}`), []byte(`{"kind":"workstream","title":"PRIVATE","links":[{"label":"bad","url":"javascript:alert(1)"}]}`), []byte(`{"kind":"workstream","title":"\ud800"}`), []byte{0xff}, []byte(strings.Repeat("x", (64<<10)+1))} {
		file := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(file, body, 0600); err != nil {
			t.Fatal(err)
		}
		code, out, err := run([]string{"--profiles-file", "/missing/PRIVATE-profile", "--profile", "absent", "map", "create", "--file", file, "--key", "k"}, nil)
		if code != cli.ExitUsage || out != "" || !strings.Contains(err, "invalid_map_file") || strings.Contains(err, "PRIVATE") {
			t.Fatal("file validation used credentials or leaked content", code, out, err)
		}
	}
	for _, args := range [][]string{
		{"map", "create", "--file", "relative", "--key", "k"}, {"map", "create", "--file", valid}, {"map", "create", "--file", valid, "--key", "k", "--key", "k"}, {"map", "create", "--file", valid, "--key", "k", "--worker", "other"}, {"map", "replace", "id", "--file", valid, "--key", "k", "--expect-revision", "0"}, {"map", "replace", "id", "--file", valid, "--key", "k", "--expect-revision", "9223372036854775807"}, {"map", "list", "--kind", "phase"}, {"map", "list", "--archived", "TRUE"}, {"map", "list", "--archived"}, {"map", "list", "--limit", "0"}, {"map", "list", "--cursor", " padded"}, {"map", "read", "../foreign"}, {"map", "revision", "id", "0"}, {"map", "history", "id", "--limit", "101"},
		{"jobs", "workstream-set", "job", "--expect-revision", "0", "--key", "k"}, {"jobs", "workstream-set", "job", "--clear", "--workstream", "id", "--expect-revision", "0", "--key", "k"}, {"jobs", "workstream-set", "job", "--clear=false", "--expect-revision", "0", "--key", "k"}, {"jobs", "workstream-set", "job", "--clear", "--expect-revision", "-1", "--key", "k"}, {"jobs", "workstream", "job", "--worker", "other"},
	} {
		code, out, err := run(append([]string{"--profiles-file", "/missing/PRIVATE-profile", "--profile", "absent"}, args...), nil)
		if code != cli.ExitUsage || out != "" || !strings.Contains(err, "invalid_arguments") || strings.Contains(err, "PRIVATE") {
			t.Fatal("argument validation used credentials", code, out, err)
		}
	}
}
func TestProjectMapFIFOIsExternallyBounded(t *testing.T) {
	if file := os.Getenv("FC_MAP_FIFO_CHILD"); file != "" {
		code, out, err := run([]string{"--profiles-file", "/missing/PRIVATE-profile", "--profile", "absent", "map", "create", "--file", file, "--key", "k"}, nil)
		if code != cli.ExitUsage || out != "" || !strings.Contains(err, "invalid_map_file") {
			t.Fatal(code, out, err)
		}
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("Unix FIFO fixture")
	}
	mkfifo, err := exec.LookPath("mkfifo")
	if err != nil {
		t.Skip("mkfifo unavailable")
	}
	file := filepath.Join(t.TempDir(), "entry.fifo")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, mkfifo, file).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestProjectMapFIFOIsExternallyBounded$")
	child.Env = append(os.Environ(), "FC_MAP_FIFO_CHILD="+file)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatal("FIFO rejection failed or blocked", err, string(out))
	}
}

type shortMapOutput struct{}

func (shortMapOutput) Write(value []byte) (int, error) { return len(value) - 1, nil }

func TestProjectMapCommittedOutputFailureAndSharedCancellation(t *testing.T) {
	f := mapCLIService(t)
	p := f.project(t, "map-output")
	worker := f.worker(t, p, "Builder")
	var corrupt atomic.Bool
	corrupt.Store(true)
	entered := make(chan struct{})
	var block atomic.Bool
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if block.Load() && r.Method == "GET" && strings.Contains(r.URL.Path, "/map/entries/") {
			close(entered)
			<-r.Context().Done()
			return
		}
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/map/entries") && corrupt.CompareAndSwap(true, false) {
			record := httptest.NewRecorder()
			f.handler.ServeHTTP(record, r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(record.Code)
			_, _ = io.WriteString(w, "{")
			return
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer service.Close()
	path := mutationProfiles(t, f, service.URL, map[string][2]string{"chosen": {p, worker}})
	file := mapCLIFile(t, map[string]any{"kind": "workstream", "title": "Output"})
	args := []string{"map", "create", "--file", file, "--key", "same-key"}
	code, out, err := mutationInvoke(t, path, "chosen", args...)
	if code == 0 || out != "" || !strings.Contains(err, `"outcome_unknown":true`) {
		t.Fatal(code, out, err)
	}
	before := mapLedgerCounts(t, f)
	var stderr bytes.Buffer
	for _, output := range []io.Writer{failedMutationOutput{}, shortMapOutput{}} {
		stderr.Reset()
		code = cli.RunContext(t.Context(), append([]string{"--profiles-file", path, "--profile", "chosen"}, args...), nil, output, &stderr)
		if code != cli.ExitConfig || !strings.Contains(stderr.String(), "output_failed") || !strings.Contains(stderr.String(), `"outcome_unknown":true`) {
			t.Fatal(code, stderr.String())
		}
	}
	var receipt client.ProjectMapReceipt
	code, out, err = mutationInvoke(t, path, "chosen", args...)
	if code != 0 || err != "" || json.Unmarshal([]byte(out), &receipt) != nil || !reflect.DeepEqual(before, mapLedgerCounts(t, f)) {
		t.Fatal("same-key output recovery changed effects", code, out, err)
	}
	block.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	var stdout bytes.Buffer
	stderr.Reset()
	go func() {
		done <- cli.RunContext(ctx, []string{"--profiles-file", path, "--profile", "chosen", "map", "read", receipt.ID}, nil, &stdout, &stderr)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("map read did not start")
	}
	cancel()
	select {
	case code = <-done:
	case <-time.After(time.Second):
		t.Fatal("map read cancellation blocked")
	}
	if code != cli.ExitCancelled || stdout.Len() != 0 || !reflect.DeepEqual(before, mapLedgerCounts(t, f)) {
		t.Fatal("cancel changed map or returned data", code, stdout.String(), stderr.String())
	}
}

func TestProjectMapCommandsSectionAndPosition(t *testing.T) {
	f := mapCLIService(t)
	p := f.project(t, "section-cli")
	worker := f.worker(t, p, "Builder")
	service := httptest.NewServer(f.handler)
	defer service.Close()
	path := mutationProfiles(t, f, service.URL, map[string][2]string{"chosen": {p, worker}})
	content := map[string]any{"kind": "section", "title": "Narrative", "description": "## Literal **Markdown** <tag>", "position": 27}
	file := mapCLIFile(t, content)
	code, out, diagnostic := mutationInvoke(t, path, "chosen", "map", "create", "--file", file, "--key", "section-cli")
	var receipt client.ProjectMapReceipt
	if code != 0 || diagnostic != "" || json.Unmarshal([]byte(out), &receipt) != nil {
		t.Fatal(code, out, diagnostic)
	}
	code, out, diagnostic = mutationInvoke(t, path, "chosen", "map", "read", receipt.ID)
	var current client.ProjectMapEntry
	if code != 0 || diagnostic != "" || json.Unmarshal([]byte(out), &current) != nil || current.Position != 27 || current.Kind != "section" || current.Description != content["description"] {
		t.Fatal(code, out, diagnostic)
	}
	code, out, diagnostic = mutationInvoke(t, path, "chosen", "map", "list", "--kind", "section")
	var page client.Page[client.ProjectMapSummary]
	if code != 0 || diagnostic != "" || json.Unmarshal([]byte(out), &page) != nil || len(page.Items) != 1 || page.Items[0].ID != receipt.ID {
		t.Fatal(code, out, diagnostic)
	}
	for _, position := range []any{nil, -1, 1000001} {
		content["position"] = position
		bad := mapCLIFile(t, content)
		code, out, diagnostic = mutationInvoke(t, filepath.Join(t.TempDir(), "missing-profiles"), "chosen", "map", "create", "--file", bad, "--key", "invalid-section")
		if code != cli.ExitUsage || out != "" || !strings.Contains(diagnostic, "invalid_map_file") {
			t.Fatal(code, out, diagnostic)
		}
	}
}
