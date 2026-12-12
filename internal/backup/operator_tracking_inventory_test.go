package backup

import (
	"net/http"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/opvars"
	"github.com/benhook1013/FireController/internal/tracking"
)

func TestPresentOperatorAndTrackingInventoryRoundTrip(t *testing.T) {
	f := newRestoreFixture(t)
	ctx := t.Context()
	if err := opvars.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := tracking.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO operator_variable_history(project_id,key,revision,value,actor_id,created_at)
 VALUES (?,'region',1,'west','fixture-actor','2025-03-01T00:00:00Z')`, f.project); err != nil {
		t.Fatal(err)
	}
	const milestoneKey, milestoneTitle, milestoneDescription = "roundtrip", "Retained milestone", "Restore keeps the payload, not just the tracking schema."
	tracking.Register(f.handler.(*http.ServeMux), f.store)
	f.request(t, http.MethodPut, "/api/v1/projects/"+f.project+"/tracking/milestones/"+milestoneKey, map[string]any{
		"expected_revision": 0,
		"milestone":         map[string]any{"title": milestoneTitle, "description": milestoneDescription, "position": 7},
	})
	bundle := restoreBundle(t, f)
	untouched := restoreTree(t, bundle.Path)
	target := filepath.Join(t.TempDir(), "restored")
	if _, err := Inspect(ctx, bundle.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(ctx, bundle.Path, target); err != nil {
		t.Fatal(err)
	}
	if got := generationRead(t, target, `SELECT project_id,key,revision,value FROM operator_variable_history`); !reflect.DeepEqual(got, [][]any{{f.project, "region", int64(1), "west"}}) {
		t.Fatalf("restored operator history = %v", got)
	}
	for _, table := range []string{"tracking_milestones", "tracking_milestone_history"} {
		key := "key"
		if table == "tracking_milestone_history" {
			key = "milestone_key"
		}
		got := generationRead(t, target, `SELECT project_id,`+key+`,revision,json_extract(record_json,'$.title'),json_extract(record_json,'$.description'),json_extract(record_json,'$.position') FROM `+table)
		want := [][]any{{f.project, milestoneKey, int64(1), milestoneTitle, milestoneDescription, int64(7)}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("restored %s = %v", table, got)
		}
	}
	if got := generationRead(t, target, `SELECT key,value FROM metadata WHERE key IN ('schema:operator_variables','schema:project_tracking') ORDER BY key`); !reflect.DeepEqual(got, [][]any{{"schema:operator_variables", "1"}, {"schema:project_tracking", "1"}}) {
		t.Fatalf("restored domain stamps = %v", got)
	}
	if !reflect.DeepEqual(untouched, restoreTree(t, bundle.Path)) {
		t.Fatal("inspection or restore changed the retained bundle")
	}
}
