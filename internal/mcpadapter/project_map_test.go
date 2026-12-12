package mcpadapter_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/profile"
	"github.com/benhook1013/FireController/internal/projectmap"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func mapSDKFixture(t *testing.T) *mutationAPI {
	t.Helper()
	f := mutationFixture(t)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	projectmap.Register(mux, f.store)
	f.handler = mux
	return f
}
func mapSDKCounts(t *testing.T, f *mutationAPI) []int {
	t.Helper()
	var counts []int
	for _, table := range []string{"events", "receipts"} {
		var n int
		if err := f.store.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		counts = append(counts, n)
	}
	return counts
}
func TestProjectMapToolsInvalidBeforeCredentialOrHTTP(t *testing.T) {
	var hits atomic.Int64
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer service.Close()
	identity := localContext()
	identity.ServerURL = service.URL
	session := connect(t, adapter(t, profiles(t, map[string]profile.Context{"chosen": identity}, "missing-private-token"), "chosen"), "")
	for _, test := range []struct{ name, raw string }{
		{"map_entry_create", `{"idempotency_key":"k","entry":null}`}, {"map_entry_create", `{"idempotency_key":"k","entry":{"kind":"workstream","title":"x","Title":"alias"}}`}, {"map_entry_create", `{"idempotency_key":"k","entry":{"kind":"workstream","title":"x","archived":null}}`}, {"map_entry_create", `{"idempotency_key":"k","entry":{"kind":"workstream","title":"x","phases":[{"id":"p","name":"n","state":null}]}}`}, {"map_entry_create", `{"idempotency_key":"k","entry":{"kind":"workstream","title":"\ud800"}}`}, {"map_entry_create", `{"idempotency_key":"k","entry":{"kind":"workstream","title":"x","links":[{"label":"x","url":"javascript:bad"}]}}`}, {"map_entry_create", `{"idempotency_key":"k","entry":{"kind":"workstream","title":"x","title":"y"}}`},
		{"map_entry_replace", `{"idempotency_key":"k","entry_id":"id","expected_revision":0,"entry":{"kind":"workstream","title":"x"}}`}, {"map_entry_replace", `{"idempotency_key":"k","entry_id":"id","expected_revision":9223372036854775807,"entry":{"kind":"workstream","title":"x"}}`},
		{"map_entry_list", `{"limit":0}`}, {"map_entry_list", `{"kind":"phase"}`}, {"map_entry_list", `{"archived":"false"}`}, {"map_entry_list", `{"archived":null}`}, {"map_entry_list", `{"cursor":" padded"}`}, {"map_entry_read", `{"entry_id":"../foreign"}`}, {"map_entry_history", `{"entry_id":"id","worker_id":"other"}`}, {"map_entry_revision_read", `{"entry_id":"id","revision":0}`},
		{"job_workstream_read", `{"job_id":"id","project_id":"other"}`}, {"job_workstream_replace", `{"job_id":"id","idempotency_key":"k","expected_revision":0}`}, {"job_workstream_replace", `{"job_id":"id","idempotency_key":"k","expected_revision":null,"workstream_id":""}`}, {"job_workstream_replace", `{"job_id":"id","idempotency_key":"k","expected_revision":9223372036854775807,"workstream_id":""}`}, {"job_workstream_replace", `{"job_id":"id","idempotency_key":"k","expected_revision":0,"workstream_id":null}`}, {"job_workstream_history", `{"job_id":"id","cursor":""}`},
	} {
		diagnosticResult(t, call(t, session, test.name, json.RawMessage(test.raw)), "invalid_arguments", false)
	}
	if hits.Load() != 0 {
		t.Fatal("invalid map tool used credentials/network", hits.Load())
	}
}
func TestProjectMapToolsCancellationDoesNotWriteOrBlockReuse(t *testing.T) {
	f := mapSDKFixture(t)
	entered := make(chan struct{})
	var block atomic.Bool
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if block.Load() && strings.HasSuffix(r.URL.Path, "/map/entries") {
			close(entered)
			<-r.Context().Done()
			return
		}
		f.handler.ServeHTTP(w, r)
	}))
	defer service.Close()
	session := connect(t, f.adapter(t, service.URL, f.sender), "")
	before := mapSDKCounts(t, f)
	block.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	var err error
	go func() {
		_, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "map_entry_list", Arguments: map[string]any{}})
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("map SDK read did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SDK cancellation blocked")
	}
	if err == nil || !reflect.DeepEqual(before, mapSDKCounts(t, f)) {
		t.Fatal("cancelled read returned success or changed ledger", err)
	}
	block.Store(false)
	var page client.Page[client.ProjectMapSummary]
	decodeResult(t, call(t, session, "map_entry_list", map[string]any{}), &page)
	if page.Items == nil || len(page.Items) != 0 || !reflect.DeepEqual(before, mapSDKCounts(t, f)) {
		t.Fatal("SDK reuse changed state", page)
	}
}

func TestProjectMapToolsSectionPositionAndDiscovery(t *testing.T) {
	f := mapSDKFixture(t)
	service := httptest.NewServer(f.handler)
	defer service.Close()
	identity := profile.Context{Profile: "chosen", ServerURL: service.URL, InstanceID: f.store.InstanceID(), ProjectID: f.project, WorkerID: f.sender}
	session := connect(t, adapter(t, profiles(t, map[string]profile.Context{"chosen": identity}, f.credential), "chosen"), "")
	entry := map[string]any{"kind": "section", "title": "Narrative", "description": "# Markdown <literal>", "position": json.Number("42.0")}
	var receipt client.ProjectMapReceipt
	decodeResult(t, call(t, session, "map_entry_create", map[string]any{"idempotency_key": "section-sdk", "entry": entry}), &receipt)
	entry["position"] = 42
	var replay client.ProjectMapReceipt
	decodeResult(t, call(t, session, "map_entry_create", map[string]any{"idempotency_key": "section-sdk", "entry": entry}), &replay)
	if replay != receipt {
		t.Fatal("equivalent integral position changed the receipt", receipt, replay)
	}
	var current client.ProjectMapEntry
	decodeResult(t, call(t, session, "map_entry_read", map[string]any{"entry_id": receipt.ID}), &current)
	if current.Kind != "section" || current.Position != 42 || current.Description != entry["description"] {
		t.Fatal(current)
	}
	var page client.Page[client.ProjectMapSummary]
	decodeResult(t, call(t, session, "map_entry_list", map[string]any{"kind": "section"}), &page)
	if len(page.Items) != 1 || page.Items[0].ID != receipt.ID {
		t.Fatal(page)
	}
	entry["title"] = "Upcoming milestones"
	entry["position"] = json.Number("80e-1")
	var sectionUpdated client.ProjectMapReceipt
	decodeResult(t, call(t, session, "map_entry_replace", map[string]any{"idempotency_key": "sdk-section-rename", "entry_id": receipt.ID, "expected_revision": 1, "entry": entry}), &sectionUpdated)
	var positioned client.ProjectMapEntry
	decodeResult(t, call(t, session, "map_entry_read", map[string]any{"entry_id": receipt.ID}), &positioned)
	if sectionUpdated.ID != receipt.ID || positioned.Revision != 2 || positioned.Position != 8 || positioned.Title != "Upcoming milestones" {
		t.Fatal(sectionUpdated, positioned)
	}
	tools, err := allDiscoveredTools(t, session)
	if err != nil {
		t.Fatal(err)
	}
	var found int
	for _, tool := range tools.Tools {
		if tool.Name == "map_entry_create" || tool.Name == "map_entry_replace" || tool.Name == "map_entry_list" {
			raw, _ := json.Marshal(tool.InputSchema)
			var schema struct {
				Properties map[string]json.RawMessage
			}
			if err := json.Unmarshal(raw, &schema); err != nil {
				t.Fatal(err)
			}
			if tool.Name == "map_entry_create" || tool.Name == "map_entry_replace" {
				if err := json.Unmarshal(schema.Properties["entry"], &schema); err != nil {
					t.Fatal(err)
				}
				var entryKind struct{ Description string }
				if err := json.Unmarshal(schema.Properties["kind"], &entryKind); err != nil ||
					!strings.Contains(entryKind.Description, "A section has empty where, next, trigger and phases") ||
					!strings.Contains(entryKind.Description, "A return point may use a nonempty trigger") {
					t.Fatalf("%s entry kind restrictions missing from discovery: %s", tool.Name, raw)
				}
				var pos struct {
					Type             string
					Minimum, Maximum *int
				}
				if err := json.Unmarshal(schema.Properties["position"], &pos); err != nil || pos.Type != "integer" || pos.Minimum == nil || *pos.Minimum != 0 || pos.Maximum == nil || *pos.Maximum != 1000000 {
					t.Fatalf("%s position schema = %s", tool.Name, raw)
				}
			}
			var kind struct{ Enum []string }
			if err := json.Unmarshal(schema.Properties["kind"], &kind); err != nil || !slices.Contains(kind.Enum, "section") {
				t.Fatalf("%s section schema = %s", tool.Name, raw)
			}
			found++
		}
	}
	if found != 3 {
		t.Fatal(found)
	}
	before := mapSDKCounts(t, f)
	for _, raw := range []string{`{"idempotency_key":"bad","entry":{"kind":"section","title":"x","position":null}}`, `{"idempotency_key":"bad","entry":{"kind":"section","title":"x","position":1000001}}`, `{"idempotency_key":"bad","entry":{"kind":"section","title":"x","trigger":"wrong"}}`} {
		diagnosticResult(t, call(t, session, "map_entry_create", json.RawMessage(raw)), "invalid_arguments", false)
	}
	if !reflect.DeepEqual(before, mapSDKCounts(t, f)) {
		t.Fatal("invalid tool invocation mutated state")
	}
}
