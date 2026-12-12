package reviewexec

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/mcpadapter"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestActionsDiagnosticActualSDKCLIWorkerRead(t *testing.T) {
	f, _, reader := diagnosticSetup(t)
	session, path := actionsTransportHarness(t, f, reader)
	before := actionsTransportNativeCounts(t, f)
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "actions_liveness_read", Arguments: map[string]any{"age_hours": 24, "limit": 1}})
	if err != nil || result.IsError {
		t.Fatal(result, err)
	}
	raw, _ := json.Marshal(result.StructuredContent)
	var observed client.ActionsDiagnostic
	if err := json.Unmarshal(raw, &observed); err != nil || observed.ProjectID != attemptProject || observed.RepositoryID != 801 || observed.Aged != 2 || observed.Omitted != 1 || len(observed.Runs) != 1 || observed.Runs[0].RunAttempt != 2 {
		t.Fatal(string(raw), err)
	}
	var out, diag bytes.Buffer
	code := cli.RunContext(t.Context(), []string{"--profiles-file", path, "--profile", "chosen", "reviews", "actions-liveness"}, nil, &out, &diag)
	var command client.ActionsDiagnostic
	if code != 0 || diag.Len() != 0 || json.Unmarshal(out.Bytes(), &command) != nil || command.ProjectID != observed.ProjectID || command.Scanned != 2 || command.AgeHours != 24 || command.Limit != 10 || command.Omitted != 0 {
		t.Fatal(code, out.String(), diag.String())
	}
	actionsTransportRejectsMalformed(t, session, "actions_liveness_read")
	if reader.scans.Load() != 2 || reader.calls.Load() != 0 || actionsTransportNativeCounts(t, f) != before || before[2] != 0 || before[3] != 0 {
		t.Fatal("explicit read retried, expanded provider work or wrote native state", reader.scans.Load(), reader.calls.Load())
	}
}

// actionsTransportHarness serves the engine over HTTP and returns an SDK
// session plus a CLI profiles path bound to a read-only diagnostic worker.
// Real SDK and CLI requests traverse the typed client, authenticated HTTP,
// SQLite authorization and existing source workers. Only the upstream provider
// is controlled; this does not claim a packaged/live GitHub qualification.
func actionsTransportHarness(t *testing.T, f *attemptFixture, reader TargetReader) (*mcp.ClientSession, string) {
	t.Helper()
	if _, err := f.store.DB().Exec(`INSERT INTO workers(id,project_id,name) VALUES('diagnostic-reader',?,'Reader')`, attemptProject); err != nil {
		t.Fatal(err)
	}
	stop, done := refreshStart(t, f, reader)
	t.Cleanup(func() { refreshStop(t, stop, done) })
	mux := http.NewServeMux()
	f.e.Register(mux)
	mux.HandleFunc("GET /api/v1/instance", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": f.store.InstanceID()})
	})
	service := httptest.NewServer(mux)
	t.Cleanup(service.Close)
	dir := t.TempDir()
	credential := filepath.Join(dir, "credential")
	if err := os.WriteFile(credential, []byte(f.reader), 0600); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"version": 1, "profiles": map[string]any{"chosen": map[string]string{"server_url": service.URL, "instance_id": f.store.InstanceID(), "project_id": attemptProject, "worker_id": "diagnostic-reader", "credential_file": credential}}})
	path := filepath.Join(dir, "profiles.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	adapter, err := mcpadapter.New([]string{"--profiles-file", path, "--profile", "chosen"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b := mcp.NewInMemoryTransports()
	server, err := adapter.Connect(t.Context(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	sdk := mcp.NewClient(&mcp.Implementation{Name: "actions-diagnostic-test", Version: "1"}, nil)
	session, err := sdk.Connect(t.Context(), b, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, path
}

// actionsTransportRejectsMalformed proves the tool refuses strict-input violations.
func actionsTransportRejectsMalformed(t *testing.T, session *mcp.ClientSession, tool string) {
	t.Helper()
	for _, raw := range []string{`{"limit":null}`, `{"limit":0}`, `{"age_hours":721}`, `{"repository":"foreign/repo"}`, `{"limit":1,"limit":2}`} {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: json.RawMessage(raw)})
		if err != nil || !result.IsError {
			t.Fatal(raw, result, err)
		}
	}
}

// actionsTransportNativeCounts returns the counters a read must never change.
func actionsTransportNativeCounts(t *testing.T, f *attemptFixture) [4]int {
	return [4]int{attemptCount(t, f.store, `SELECT count(*) FROM events`), attemptCount(t, f.store, `SELECT count(*) FROM receipts`), attemptCount(t, f.store, `SELECT count(*) FROM review_operations`), attemptCount(t, f.store, `SELECT count(*) FROM review_source_refreshes`)}
}
