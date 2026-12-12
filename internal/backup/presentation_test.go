package backup

import (
	"net/http"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/presentation"
)

func presentationRestoreFixture(t *testing.T) *restoreFixture {
	t.Helper()
	f := newRestoreFixture(t)
	seedPresentationRestore(t, f)
	return f
}

func seedPresentationRestore(t *testing.T, f *restoreFixture) {
	t.Helper()
	if err := presentation.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	presentation.Register(f.handler.(*http.ServeMux), f.store)
	path := "/api/v1/projects/" + f.project + "/presentation"
	f.request(t, "PUT", path, map[string]any{"expected_revision": 0, "presentation": map[string]any{"name": "First project name", "brand_name": "Private brand", "worker_order": []string{f.worker}, "suggested_max_pr_files": 80, "headings": map[string]string{"map": "Private roadmap"}, "review_groups": []map[string]any{{"title": "Private release", "pull_numbers": []int64{2, 4}}}}})
	f.request(t, "PUT", path, map[string]any{"expected_revision": 1, "presentation": map[string]any{"name": "Current project name", "worker_order": []string{f.worker}}})
}

func TestPresentationBundleRejectsResealedBindingCorruption(t *testing.T) {
	f := presentationRestoreFixture(t)
	bundle := restoreBundle(t, f)
	mutateBundleSQL(t, bundle.Path, `UPDATE projects SET name='Changed outside presentation'`)
	assertCurrentSummaryInventoryRefused(t, bundle, true)
}
