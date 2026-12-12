package mcpadapter

import (
	"encoding/json"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestActingWorkerSelection(t *testing.T) {
	cleaned, worker, err := selectedConnectorArgument(json.RawMessage(`{"as_worker":"worker_b","limit":2}`), "as_worker", false)
	if err != nil || worker != "worker_b" || string(cleaned) != `{"limit":2}` {
		t.Fatalf("strip as_worker: %q %q %v", cleaned, worker, err)
	}
	if cleaned, worker, err := selectedConnectorArgument(json.RawMessage(`{"limit":2}`), "as_worker", false); err != nil || worker != "" || string(cleaned) != `{"limit":2}` {
		t.Fatalf("absent optional selector: %q %q %v", cleaned, worker, err)
	}
	if _, _, err := selectedConnectorArgument(json.RawMessage(`{"AS_WORKER":"x"}`), "as_worker", false); err == nil {
		t.Fatal("case-folded selector accepted")
	}

	several := &connectorRequest{binding: core.ConnectorBinding{ProjectID: "p", WorkerID: "worker_a", Workers: []string{"worker_a", "worker_b"}}}
	if _, err := selectConnectorWorker(several, ""); err == nil {
		t.Fatal("ambiguous call without as_worker accepted")
	}
	if _, err := selectConnectorWorker(several, "worker_c"); err == nil {
		t.Fatal("ungranted worker accepted")
	}
	call, err := selectConnectorWorker(several, "worker_b")
	if err != nil || call.binding.WorkerID != "worker_b" || call.identity.WorkerID != "worker_b" || several.binding.WorkerID != "worker_a" {
		t.Fatalf("select worker_b: %+v %v", call, err)
	}
	single := &connectorRequest{binding: core.ConnectorBinding{ProjectID: "p", WorkerID: "worker_a", Workers: []string{"worker_a"}}}
	if call, err := selectConnectorWorker(single, ""); err != nil || call.binding.WorkerID != "worker_a" {
		t.Fatalf("single worker default: %v", err)
	}
	if _, err := selectConnectorWorker(single, "worker_b"); err == nil {
		t.Fatal("mismatched as_worker accepted for a single-worker binding")
	}
}
