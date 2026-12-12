package projectmap_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
)

func TestMapImportOmittedBindingMustMatchApprovedRevision(t *testing.T) {
	f := setup(t)
	initial := importDocument()
	omitted := initial.Entries[0]
	omitted.SourceKey = "omitted-track"
	omitted.Entry.Title = "Originally approved track"
	initial.Entries = append(initial.Entries, omitted)
	f.applyImport(f.previewImport(initial), "approved-pair")
	approved := f.importRecord(1).Mappings[1]
	selected := importDocument()
	selected.Source.Snapshot = "temporarily omitted"
	f.applyImport(f.previewImport(selected), "omit-approved-track")
	selected.Source.Snapshot = "return approved track"
	selected.Entries = []projectmap.ImportItem{omitted}
	fresh := f.previewImport(selected)
	if !fresh.Ready || fresh.Plan[0].Action != "unchanged" || fresh.Plan[0].EntryID != approved.EntryID {
		t.Fatal(fresh)
	}
	// Simulate damaged stored metadata after a legitimate manual edit.
	// Preview and apply may not invent provenance for the opened revision.
	modified := omitted.Entry
	modified.Title = "Manually updated track"
	expect(t, f.replace(approved.EntryID, "manual-rename", approved.EntryRevision, modified), http.StatusOK)
	selected.Entries[0].Entry = modified
	conflict := f.previewImport(selected)
	if conflict.Ready || conflict.Plan[0].Reason != "entry_changed" {
		t.Fatal(conflict)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_items SET entry_revision=? WHERE project_id=? AND source_key=? AND item_key=?`, approved.EntryRevision+1, f.project, selected.Source.Key, omitted.SourceKey); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", selected), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "damaged-binding", projectmap.ImportApplyRequest{Document: fresh.Document, PreviewSHA256: fresh.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("invalid binding changed retained rows, receipts, or events")
	}
}

func TestMapImportApprovalMigrationRefusesHistoryGap(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	for _, snapshot := range []string{"original", "second", "third"} {
		doc.Source.Snapshot = snapshot
		f.applyImport(f.previewImport(doc), snapshot)
	}
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_approval_history; DROP TABLE project_map_import_membership; DROP TABLE project_map_import_approvals; UPDATE metadata SET value='4' WHERE key='schema:project_map'; DELETE FROM project_map_import_history WHERE revision=2`); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("gapped v4 source history unexpectedly migrated")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("migration refusal changed predecessor schema or data")
	}
}

func TestMapImportSnapshotRejectsOmittedItemWithoutCatalog(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	omitted := doc.Entries[0]
	omitted.SourceKey = "prior-catalog-item"
	omitted.Entry.Title = "Item retained only in prior source document"
	doc.Entries = append(doc.Entries, omitted)
	f.applyImport(f.previewImport(doc), "snapshot-catalog-initial")
	doc.Entries = doc.Entries[:1]
	doc.Source.Snapshot = "approved omission"
	f.applyImport(f.previewImport(doc), "snapshot-catalog-omission")
	if err := f.validate(); err != nil {
		t.Fatal("valid omitted-item inventory rejected", err)
	}
	// Backup inventory calls this validator before recovered state can be used.
	// Model a damaged archived database, without exercising any live mutation.
	for _, table := range []string{"project_map_import_approvals", "project_map_import_items", "project_map_import_identities"} {
		if _, err := f.store.DB().ExecContext(t.Context(), "DELETE FROM "+table+" WHERE project_id=? AND source_key=? AND item_key=?", f.project, doc.Source.Key, omitted.SourceKey); err != nil {
			t.Fatal(err)
		}
	}
	before := f.importState()
	if err := f.validate(); err == nil {
		t.Fatal("backup validation accepted missing historical-item catalog")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("snapshot validation modified the damaged inventory")
	}
}

func TestMapImportMembershipRefusesMissingSourceProofDuringUpgrade(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "first")
	doc.Source.Snapshot = "retained-revision-two"
	f.applyImport(f.previewImport(doc), "second")
	if _, err := f.store.DB().Exec(`UPDATE project_map_import_membership SET source_revision=2`); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err == nil {
		t.Fatal("accepted a retained but non-first witness")
	}
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_approval_history; DROP TABLE project_map_import_membership;
		UPDATE metadata SET value='5' WHERE key='schema:project_map';
		DELETE FROM project_map_import_items;`); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("upgraded a database with inconsistent retained catalog")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("failed upgrade changed the predecessor database")
	}
}

func TestMappedImportRequiresExactCurrentImmutableState(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "mapped-current-original")
	binding := f.importRecord(1).Mappings[0]
	doc.Entries[0].Entry.Title = "A valid manual title"
	expect(t, f.replace(binding.EntryID, "mapped-current-manual", binding.EntryRevision, doc.Entries[0].Entry), http.StatusOK)
	doc.Entries[0].ExpectedRevision = binding.EntryRevision + 1
	doc.Source.Snapshot = "capture manual revision"
	preview := f.previewImport(doc)
	if !preview.Ready || preview.Plan[0].Action != "unchanged" {
		t.Fatal(preview)
	}
	_, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_entry_history SET state_json=json_set(state_json,'$.title','Other retained title') WHERE project_id=? AND entry_id=? AND revision=?`, f.project, binding.EntryID, doc.Entries[0].ExpectedRevision)
	if err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "mapped-current-invalid", projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("corrupt history changed the import inventory")
	}
}
