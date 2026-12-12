package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

func TestProjectMapPartialCLIExplicitPatchWithoutHiddenRead(t *testing.T) {
	var calls atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": wireInstance})
			return
		}
		calls.Add(1)
		var input map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&input) != nil || len(input) != 2 || string(input["expected_revision"]) != "1" || string(input["changes"]) != `{"next":"Next milestone"}` || r.Method != http.MethodPatch || r.URL.Path != "/api/v1/projects/"+wireProject+"/map/entries/entry-one" || r.Header.Get("X-FC-Worker") != wireWorker || r.Header.Get("Idempotency-Key") != "update" {
			t.Error("partial update performed a hidden read or changed bound patch", input)
		}
		_ = json.NewEncoder(w).Encode(client.ProjectMapReceipt{ID: "entry-one", Revision: 2, Outcome: "updated"})
	}))
	defer service.Close()
	profile := wireCLIProfile(t, service.URL)
	invalid := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalid, []byte(`{"state":null}`), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := mutationInvoke(t, profile, "chosen", "map", "update", "entry-one", "--file", invalid, "--expect-revision", "1", "--key", "bad")
	if code == 0 || stdout != "" || !strings.Contains(stderr, "invalid_map_file") || calls.Load() != 0 {
		t.Fatal(code, stdout, stderr)
	}
	partial := mapCLIFile(t, map[string]any{"next": "Next milestone"})
	code, stdout, stderr = mutationInvoke(t, profile, "chosen", "map", "update", "entry-one", "--file", partial, "--expect-revision", "1", "--key", "update")
	var receipt client.ProjectMapReceipt
	if code != 0 || stderr != "" || json.Unmarshal([]byte(stdout), &receipt) != nil || receipt.ID != "entry-one" || receipt.Revision != 2 || receipt.Outcome != "updated" || strings.Contains(stdout, "Next milestone") || calls.Load() != 1 {
		t.Fatal(code, stdout, stderr)
	}
}
