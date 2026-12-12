package mcpadapter_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/profile"
)

func TestReviewRoundsMCPArgumentsBeforeCredentials(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()
	binding := localContext()
	binding.ServerURL = server.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": binding}, "missing-rounds-credential"), "chosen")
	listed, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range listed.Tools {
		if tool.Name != "review_rounds_configure" {
			continue
		}
		found = true
		raw, _ := json.Marshal(tool.InputSchema)
		if !strings.Contains(string(raw), `"enum":["grant","close","taper"]`) || !strings.Contains(string(raw), `"taper":{"maximum":1000,"minimum":1,"type":"integer"}`) {
			t.Fatal("discovery omitted the bounded taper action", string(raw))
		}
	}
	if !found {
		t.Fatal("round controls missing from discovery")
	}
	cases := map[string][]string{
		"review_rounds_read":      {`{}`, `null`, `[]`, `{"pull_number":2,"channel":"other"}`, `{"pull_number":2,"channel":"cli","project_id":"other"}`, `{"pull_number":2,"channel":"cli","minimum":0}`, `{"pull_number":2,"channel":"cli","channel":"hosted"}`},
		"review_rounds_configure": {`{}`, `{"pull_number":2,"channel":"cli","expected_revision":0,"idempotency_key":"once","action":"grant","maximum":3}`, `{"pull_number":2,"channel":"cli","expected_revision":0,"idempotency_key":"once","action":"grant","minimum":4,"maximum":3}`, `{"pull_number":2,"channel":"cli","expected_revision":0,"idempotency_key":"once","action":"close","minimum":0}`, `{"pull_number":2,"channel":"cli","expected_revision":null,"idempotency_key":"once","action":"close"}`},
	}
	for _, suffix := range []string{``, `,"taper":0`, `,"taper":1001`, `,"taper":null`, `,"taper":2,"minimum":0`, `,"taper":2,"maximum":8`, `,"taper":2,"taper":3`} {
		cases["review_rounds_configure"] = append(cases["review_rounds_configure"], `{"pull_number":2,"channel":"cli","expected_revision":1,"idempotency_key":"once","action":"taper"`+suffix+`}`)
	}
	cases["review_rounds_configure"] = append(cases["review_rounds_configure"], `{"pull_number":2,"channel":"cli","expected_revision":1,"idempotency_key":"once","action":"close","taper":2}`, `{"pull_number":2,"channel":"cli","expected_revision":1,"idempotency_key":"once","action":"grant","minimum":0,"maximum":8,"taper":2}`)
	cases["review_rounds_configure"] = append(cases["review_rounds_configure"],
		`{"pull_number":2,"channel":"cli","expected_revision":1,"idempotency_key":"once","action":"close","minimum":null}`,
		`{"pull_number":2,"channel":"cli","expected_revision":1,"idempotency_key":"once","action":"grant","minimum":0,"maximum":3,"taper":null}`,
		`{"pull_number":2,"channel":"cli","expected_revision":1,"idempotency_key":"once","action":"taper","taper":2,"maximum":null}`)
	for name, rows := range cases {
		for _, raw := range rows {
			diagnosticResult(t, call(t, session, name, json.RawMessage(raw)), "invalid_arguments", false)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid round arguments loaded credentials or contacted service")
	}
}

func TestReviewRoundsMCPExplicitGrantAndTaperWire(t *testing.T) {
	binding := localContext()
	var posts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/instance" {
			_ = json.NewEncoder(w).Encode(map[string]string{"instance_id": binding.InstanceID})
			return
		}
		posts.Add(1)
		var input client.ConfigureReviewRoundControlRequest
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.ExpectedRevision == nil || r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/"+binding.ProjectID+"/reviews/rounds/2/cli" || r.Header.Get("X-FC-Worker") != binding.WorkerID {
			t.Error("round control lost bound target or revision")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch input.Action {
		case "grant":
			if r.Header.Get("Idempotency-Key") != "grant-once" || *input.ExpectedRevision != 1 || input.Minimum == nil || *input.Minimum != 2 || input.Maximum == nil || *input.Maximum != 5 || input.Taper != nil {
				t.Error("grant changed its exact fields")
			}
			_ = json.NewEncoder(w).Encode(client.ReviewRoundControlReceipt{PullNumber: 2, Channel: "cli", Revision: 2, Epoch: 1, Outcome: "granted"})
		case "taper":
			if r.Header.Get("Idempotency-Key") != "taper-once" || *input.ExpectedRevision != 2 || input.Taper == nil || *input.Taper != 1 || input.Minimum != nil || input.Maximum != nil {
				t.Error("taper changed its exact fields")
			}
			_ = json.NewEncoder(w).Encode(client.ReviewRoundControlReceipt{PullNumber: 2, Channel: "cli", Revision: 3, Epoch: 1, Outcome: "taper_updated"})
		default:
			t.Error("unexpected action", input.Action)
		}
	}))
	defer server.Close()
	bound := binding
	bound.ServerURL = server.URL
	session := reviewControlsStdio(t, profiles(t, map[string]profile.Context{"chosen": bound}, credential(t)), "chosen")
	var receipt client.ReviewRoundControlReceipt
	decodeResult(t, call(t, session, "review_rounds_configure", map[string]any{"pull_number": 2, "channel": "cli", "expected_revision": 1, "idempotency_key": "grant-once", "action": "grant", "minimum": 2, "maximum": 5}), &receipt)
	if receipt != (client.ReviewRoundControlReceipt{PullNumber: 2, Channel: "cli", Revision: 2, Epoch: 1, Outcome: "granted"}) {
		t.Fatal(receipt)
	}
	decodeResult(t, call(t, session, "review_rounds_configure", map[string]any{"pull_number": 2, "channel": "cli", "expected_revision": 2, "idempotency_key": "taper-once", "action": "taper", "taper": 1}), &receipt)
	if posts.Load() != 2 || receipt != (client.ReviewRoundControlReceipt{PullNumber: 2, Channel: "cli", Revision: 3, Epoch: 1, Outcome: "taper_updated"}) {
		t.Fatal(receipt)
	}
}
