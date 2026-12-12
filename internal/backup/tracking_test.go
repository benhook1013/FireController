package backup

import (
	"net/http"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/tracking"
)

func trackingRestoreFixture(t *testing.T) *restoreFixture {
	t.Helper()
	f := newRestoreFixture(t)
	seedTrackingRestore(t, f)
	return f
}

func seedTrackingRestore(t *testing.T, f *restoreFixture) {
	t.Helper()
	if err := tracking.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	tracking.Register(f.handler.(*http.ServeMux), f.store)
	path := "/api/v1/projects/" + f.project + "/tracking"
	f.request(t, "PUT", path+"/milestones/v1", map[string]any{"milestone": map[string]any{"title": "First release"}})
	f.request(t, "PUT", path+"/items/P", map[string]any{"item": map[string]any{"title": "Parent", "milestone": "v1"}})
	f.request(t, "PUT", path+"/items/P.1", map[string]any{"item": map[string]any{"title": "Child", "parent": "P", "milestone": "v1"}})
	f.request(t, "POST", path+"/items/P.1/links", map[string]any{"add": []map[string]string{{"type": "pr", "ref": "12", "role": "delivers"}, {"type": "item", "ref": "P", "role": "related"}}})
	f.request(t, "PATCH", path+"/items/P.1", map[string]any{"changes": map[string]any{"status": "done"}})
}

func TestTrackingBundleRejectsInconsistentRetainedState(t *testing.T) {
	f := trackingRestoreFixture(t)
	copyBundle := historyInventoryBundleCopies(restoreBundle(t, f))
	for _, change := range []string{
		`DELETE FROM tracking_item_history WHERE revision=1`,
		`DELETE FROM tracking_item_links WHERE target_type='pr'`,
		`DROP INDEX tracking_items_parent`,
	} {
		t.Run(change, func(t *testing.T) {
			bundle := copyBundle(t)
			mutateBundleSQL(t, bundle.Path, change)
			_, err := Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
		})
	}
}
