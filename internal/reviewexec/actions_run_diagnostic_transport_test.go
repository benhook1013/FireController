package reviewexec

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/cli"
	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Real SDK and CLI requests traverse the typed client, authenticated HTTP,
// SQLite authorization and existing source workers. Only the upstream provider
// is controlled; this does not claim a packaged/live GitHub qualification.
func TestActionsRunDiagnosticActualSDKCLIWorkerRead(t *testing.T) {
	f, _, reader := runDiagnosticSetup(t)
	session, path := actionsTransportHarness(t, f, reader)
	before := actionsTransportNativeCounts(t, f)
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "actions_run_read", Arguments: map[string]any{"run_id": 50, "run_attempt": 2, "limit": 1}})
	if err != nil || result.IsError {
		t.Fatal(result, err)
	}
	raw, _ := json.Marshal(result.StructuredContent)
	var observed client.ActionsRunDiagnostic
	if err := json.Unmarshal(raw, &observed); err != nil || observed.ProjectID != attemptProject || observed.RepositoryID != 801 || observed.Total != 3 || observed.Omitted != 2 || len(observed.Jobs) != 1 || observed.Run.RunAttempt != 2 {
		t.Fatal(string(raw), err)
	}
	var out, diag bytes.Buffer
	code := cli.RunContext(t.Context(), []string{"--profiles-file", path, "--profile", "chosen", "reviews", "actions-run", "--run", "50", "--attempt", "2"}, nil, &out, &diag)
	var command client.ActionsRunDiagnostic
	if code != 0 || diag.Len() != 0 || json.Unmarshal(out.Bytes(), &command) != nil || command.ProjectID != observed.ProjectID || command.Total != 3 || command.Pending != 1 || command.Running != 1 || command.Completed != 1 || command.Limit != 10 || command.Omitted != 0 {
		t.Fatal(code, out.String(), diag.String())
	}
	actionsTransportRejectsMalformed(t, session, "actions_run_read")
	if reader.runCalls.Load() != 2 || reader.scans.Load() != 0 || reader.calls.Load() != 0 || actionsTransportNativeCounts(t, f) != before || before[2] != 0 || before[3] != 0 {
		t.Fatal("explicit read retried, expanded provider work or wrote native state", reader.runCalls.Load(), reader.calls.Load())
	}
}
