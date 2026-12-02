package projectmap_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestMapImportIdentitySurvivesOmissionAndMigration(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	omitted := doc.Entries[0]
	omitted.SourceKey = "omitted-track"
	omitted.Entry.Title = "Previously imported track"
	doc.Entries = append(doc.Entries, omitted)
	f.applyImport(f.previewImport(doc), "identity-first")
	original := f.importRecord(1)
	latestDoc := doc
	latestDoc.Entries = latestDoc.Entries[:1]
	latestDoc.Source.Snapshot = "only-first-track"
	f.applyImport(f.previewImport(latestDoc), "identity-second")

	// Reconstruct the exact additive predecessor layout; approved history
	// and live mappings are not rewritten by this fixture conversion.
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_identities; UPDATE metadata SET value='3' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	var retained string
	if err := f.store.DB().QueryRow(`SELECT entry_id FROM project_map_import_identities WHERE item_key=?`, omitted.SourceKey).Scan(&retained); err != nil || retained != original.Mappings[1].EntryID {
		t.Fatalf("historical identity lost during upgrade: %q %v", retained, err)
	}
	// A genuinely new item remains creatable even after a source has history.
	newItem := omitted
	newItem.SourceKey = "new-track"
	withNew := latestDoc
	withNew.Entries = append(append([]projectmap.ImportItem(nil), latestDoc.Entries...), newItem)
	withNew.Source.Snapshot = "new-track-added"
	if receipt := f.applyImport(f.previewImport(withNew), "identity-new"); receipt.Created != 1 {
		t.Fatal(receipt)
	}
	selected := latestDoc
	selected.Entries = []projectmap.ImportItem{omitted}
	selected.Source.Snapshot = "include-omitted-track"
	ready := f.previewImport(selected)
	if !ready.Ready || ready.Plan[0].Action != "unchanged" {
		t.Fatal(ready)
	}
	// Simulate an incomplete stored live mapping, not an external request.
	if _, err := f.store.DB().Exec(`DELETE FROM project_map_import_items WHERE item_key=?`, omitted.SourceKey); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", selected), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "identity-missing-binding", projectmap.ImportApplyRequest{Document: ready.Document, PreviewSHA256: ready.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("missing live mapping was replaced or changed durable state")
	}
}

func TestMapImportIdentityMigrationRollsBackOnInvalidHistory(t *testing.T) {
	f := setup(t)
	f.applyImport(f.previewImport(importDocument()), "identity-fixture")
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_identities; UPDATE metadata SET value='3' WHERE key='schema:project_map'; UPDATE project_map_import_history SET record_json='{}'`); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("invalid history unexpectedly migrated")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("failed migration changed predecessor schema or data")
	}
}
