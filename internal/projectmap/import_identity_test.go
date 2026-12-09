package projectmap_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/projectmap"
)

func convertImportToLegacyIdentityLayout(t *testing.T, store *core.Store, version string) {
	t.Helper()
	drops := `DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures;
 DROP TABLE project_map_import_first_captures;
 DROP TABLE project_map_import_source_proofs;
 DROP TABLE project_map_import_approval_history;`
	switch version {
	case "3":
		drops += " DROP TABLE project_map_import_membership; DROP TABLE project_map_import_approvals; DROP TABLE project_map_import_identities;"
	case "4":
		drops += " DROP TABLE project_map_import_membership; DROP TABLE project_map_import_approvals;"
	case "6":
		// v6 already owns identities, approvals, and membership.
	default:
		t.Fatalf("unexpected identity fixture version %q", version)
	}
	if _, err := store.DB().ExecContext(t.Context(), drops+`
 DROP INDEX project_map_entries_editorial_order;
 CREATE INDEX project_map_entries_editorial_order ON project_map_entries(project_id,archived,COALESCE(json_extract(state_json,'$.position'),0),id);
 UPDATE metadata SET value=? WHERE key='schema:project_map'`, version); err != nil {
		t.Fatal(err)
	}
}

func TestMapImportApprovalMigrationPreservesProjectIDBoundaries(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	mapProject := strings.Repeat("m", 128)
	unrelatedProject := strings.Repeat("q", 512)
	if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO projects(id,name,github_repository_id,repository)
		VALUES(?, 'Map project', 3, 'owner/map'), (?, 'Unrelated legacy project', 4, 'owner/legacy')`, mapProject, unrelatedProject); err != nil {
		t.Fatal(err)
	}
	f.project, f.worker = mapProject, ""
	w := f.call(http.MethodPost, "/api/v1/projects/"+mapProject+"/workers", f.admin, "map-worker", map[string]string{"name": "map-worker"})
	expect(t, w, http.StatusOK)
	var worker struct {
		ID string `json:"id"`
	}
	decode(t, w, &worker)
	f.worker = worker.ID
	doc := importDocument()
	doc.Source.RepositoryID = 3
	doc.Source.Key = strings.Repeat("s", 128)
	f.applyImport(f.previewImport(doc), "map-import")
	convertImportToLegacyIdentityLayout(t, f.store, "4")
	if err := f.validate(); err != nil {
		t.Fatal("bounded Project Map v4 in a store with a long opaque project ID:", err)
	}
	if err := projectmap.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal("bounded Project Map migration:", err)
	}
	if err := f.validate(); err != nil {
		t.Fatal("migrated Project Map:", err)
	}
	var exists bool
	if err := f.store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=?)`, unrelatedProject).Scan(&exists); err != nil || !exists {
		t.Fatalf("legacy project identity was not retained: %v", err)
	}
}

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
	convertImportToLegacyIdentityLayout(t, f.store, "3")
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
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "identity-fixture")
	doc.Source.Snapshot = "later"
	f.applyImport(f.previewImport(doc), "identity-fixture-later")
	original := f.importState()
	var retained string
	if err := f.store.DB().QueryRow(`SELECT record_json FROM project_map_import_history WHERE revision=2`).Scan(&retained); err != nil {
		t.Fatal(err)
	}
	convertImportToLegacyIdentityLayout(t, f.store, "3")
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_history SET record_json='{}' WHERE revision=2`); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	schemaBefore := f.importSchemaState(t)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("invalid history unexpectedly migrated")
	}
	if !reflect.DeepEqual(before, f.importState()) || !reflect.DeepEqual(schemaBefore, f.importSchemaState(t)) {
		t.Fatal("failed migration changed predecessor schema or data")
	}
	if _, err := f.store.DB().Exec(`UPDATE project_map_import_history SET record_json=? WHERE revision=2`, retained); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("repaired predecessor did not migrate", err)
	}
	if !reflect.DeepEqual(original, f.importState()) {
		t.Fatal("retried migration did not reconstruct the exact inventory")
	}
}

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

// A predecessor legitimately omitted this item after updating it. Restoring
// an older catalog pointer with intact foreign keys must not restore approval.
func TestMapImportOmittedApprovalBackfillRejectsStaleLiveBinding(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	item := doc.Entries[0]
	item.SourceKey = "omitted-track"
	item.Entry.Title = "First approved track"
	doc.Entries = append(doc.Entries, item)
	f.applyImport(f.previewImport(doc), "approval-first")
	original := f.importRecord(1).Mappings[1]
	item.ExpectedRevision = original.EntryRevision
	item.Entry.Title = "Second approved track"
	doc.Entries[1] = item
	doc.Source.Snapshot = "updated"
	f.applyImport(f.previewImport(doc), "approval-second")
	latest := f.importRecord(2).Mappings[1]
	doc.Entries = doc.Entries[:1]
	doc.Source.Snapshot = "omitted"
	f.applyImport(f.previewImport(doc), "approval-omission")
	convertImportToLegacyIdentityLayout(t, f.store, "4")
	if err := f.validate(); err != nil {
		t.Fatal("valid v4 snapshot", err)
	}
	setLive := func(m projectmap.ImportMapping) {
		t.Helper()
		if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_items SET entry_revision=?,source_revision=? WHERE project_id=? AND source_key=? AND item_key=?`, m.EntryRevision, m.SourceRevision, f.project, doc.Source.Key, item.SourceKey); err != nil {
			t.Fatal(err)
		}
	}
	setLive(original)
	stale := f.importState()
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("migration blessed stale live approval")
	}
	if !reflect.DeepEqual(stale, f.importState()) {
		t.Fatal("failed migration wrote version or inventory rows")
	}
	setLive(latest)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("intact predecessor migration", err)
	}
	doc.Source.Snapshot = "returned"
	item.ExpectedRevision = latest.EntryRevision
	doc.Entries = []projectmap.ImportItem{item}
	preview := f.previewImport(doc)
	if !preview.Ready || preview.Plan[0].EntryID != latest.EntryID || preview.Plan[0].Action != "unchanged" {
		t.Fatal(preview)
	}
	setLive(original)
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "stale-omitted-pointer", projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256}), http.StatusServiceUnavailable)
	if err := f.validate(); err == nil {
		t.Fatal("snapshot accepted stale live approval")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("rejected operation changed state")
	}
	setLive(latest)
	if receipt := f.applyImport(preview, "reapproved-track"); receipt.Revision != 4 || receipt.Unchanged != 1 {
		t.Fatal(receipt)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_approvals SET source_revision=? WHERE project_id=? AND source_key=? AND item_key=?`, latest.SourceRevision, f.project, doc.Source.Key, item.SourceKey); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err == nil {
		t.Fatal("snapshot accepted stale independent approval")
	}
}

func TestMapImportApprovalMigrationRefusesHistoryGap(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	for _, snapshot := range []string{"original", "second", "third"} {
		doc.Source.Snapshot = snapshot
		f.applyImport(f.previewImport(doc), snapshot)
	}
	convertImportToLegacyIdentityLayout(t, f.store, "4")
	if _, err := f.store.DB().Exec(`DELETE FROM project_map_import_history WHERE revision=2`); err != nil {
		t.Fatal(err)
	}
	before, schemaBefore := f.importState(), f.importSchemaState(t)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("gapped v4 source history unexpectedly migrated")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("migration refusal changed predecessor data")
	}
	if !reflect.DeepEqual(schemaBefore, f.importSchemaState(t)) {
		t.Fatal("migration refusal changed predecessor schema")
	}
}

func TestMapImportApprovalMigrationChecksPointerAndCapturedContent(t *testing.T) {
	for _, damage := range []string{"stale-pointer", "unmatched-capture"} {
		t.Run(damage, func(t *testing.T) {
			f := setup(t)
			doc := importDocument()
			omitted := doc.Entries[0]
			omitted.SourceKey = "retained-omission"
			omitted.Entry.Title = "Retained source title"
			doc.Entries = append(doc.Entries, omitted)
			f.applyImport(f.previewImport(doc), "approved-initial")
			first := f.importRecord(1)
			doc.Entries = doc.Entries[:1]
			doc.Source.Snapshot = "subsequent omission"
			f.applyImport(f.previewImport(doc), "approved-next")
			encode := func(record projectmap.ImportRecord) string {
				t.Helper()
				raw, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			}
			firstRaw, latestRaw := encode(first), encode(f.importRecord(2))
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := f.store.DB().ExecContext(t.Context(), q, args...); err != nil {
					t.Fatal(err)
				}
			}
			convertImportToLegacyIdentityLayout(t, f.store, "4")
			switch damage {
			case "stale-pointer":
				exec(`UPDATE project_map_import_sources SET revision=1,record_json=? WHERE project_id=? AND source_key=?`, firstRaw, f.project, doc.Source.Key)
			case "unmatched-capture":
				first.Document.Entries[1].Entry.Title = "Does not match retained entry history"
				exec(`UPDATE project_map_import_history SET record_json=? WHERE project_id=? AND source_key=? AND revision=1`, encode(first), f.project, doc.Source.Key)
			}
			before := f.importState()
			if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
				t.Fatal("migration accepted inconsistent predecessor history")
			}
			if !reflect.DeepEqual(before, f.importState()) {
				t.Fatal("refusal changed predecessor state or advanced schema")
			}
			exec(`UPDATE project_map_import_sources SET revision=2,record_json=? WHERE project_id=? AND source_key=?`, latestRaw, f.project, doc.Source.Key)
			exec(`UPDATE project_map_import_history SET record_json=? WHERE project_id=? AND source_key=? AND revision=1`, firstRaw, f.project, doc.Source.Key)
			if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("repaired predecessor did not migrate", err)
			}
			if err := f.validate(); err != nil {
				t.Fatal("repaired predecessor snapshot failed", err)
			}
		})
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

func TestMapImportApprovalMigrationRefusesInvalidRetainedDocumentAndBinding(t *testing.T) {
	for _, damage := range []string{"duplicate-document", "foreign-repository", "foreign-worker"} {
		t.Run(damage, func(t *testing.T) {
			f := setup(t)
			doc := importDocument()
			f.applyImport(f.previewImport(doc), "valid-initial")
			first := f.importRecord(1)
			doc.Source.Snapshot = "different provenance only"
			f.applyImport(f.previewImport(doc), "valid-later")
			latest := f.importRecord(2)
			if latest.Mappings[0].EntryRevision != first.Mappings[0].EntryRevision {
				t.Fatal("expected a provenance-only source revision")
			}
			selected := f.worker
			f.worker = ""
			w := f.call("POST", "/api/v1/projects/"+f.other+"/workers", f.admin, "foreign-worker", map[string]string{"name": "other"})
			f.worker = selected
			expect(t, w, 200)
			var foreign struct{ ID string }
			decode(t, w, &foreign)
			writeLatest := func(record projectmap.ImportRecord) {
				t.Helper()
				raw, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				for _, q := range []struct {
					query string
					args  []any
				}{
					{`UPDATE project_map_import_history SET record_json=?,worker_id=? WHERE project_id=? AND source_key=? AND revision=2`, []any{string(raw), record.WorkerID, f.project, doc.Source.Key}},
					{`UPDATE project_map_import_sources SET record_json=? WHERE project_id=? AND source_key=?`, []any{string(raw), f.project, doc.Source.Key}},
				} {
					result, err := f.store.DB().ExecContext(t.Context(), q.query, q.args...)
					if err != nil {
						t.Fatal(err)
					}
					if n, err := result.RowsAffected(); err != nil || n != 1 {
						t.Fatalf("fixture changed %d rows: %v", n, err)
					}
				}
			}
			convertImportToLegacyIdentityLayout(t, f.store, "4")
			corrupt := latest
			switch damage {
			case "duplicate-document":
				corrupt.Document = first.Document
			case "foreign-repository":
				corrupt.Document.Source.RepositoryID = 2
			case "foreign-worker":
				corrupt.WorkerID = foreign.ID
			}
			writeLatest(corrupt)
			before := f.importState()
			if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
				t.Fatal("migration accepted invalid retained history")
			}
			if !reflect.DeepEqual(before, f.importState()) {
				t.Fatal("migration failure changed predecessor data")
			}
			writeLatest(latest)
			if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("valid predecessor refused", err)
			}
			if err := f.validate(); err != nil {
				t.Fatal("restored predecessor snapshot failed", err)
			}
		})
	}
}

// v6 derives an independent witness from the original first appearance, not
// the latest source document or live catalog. Retention never changes it.
func TestMapImportMembershipBackfillAndMissingCatalog(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	omitted := doc.Entries[0]
	omitted.SourceKey = "omitted-track"
	doc.Entries = append(doc.Entries, omitted)
	f.applyImport(f.previewImport(doc), "membership-first")
	initial := f.importRecord(1).Mappings[1]
	doc.Entries = doc.Entries[:1]
	doc.Source.Snapshot = "omitted-from-current"
	f.applyImport(f.previewImport(doc), "membership-second")
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures; DROP TABLE project_map_import_source_proofs; DROP TABLE project_map_import_approval_history; DROP TABLE project_map_import_membership; DROP INDEX project_map_entries_editorial_order; CREATE INDEX project_map_entries_editorial_order ON project_map_entries(project_id,archived,COALESCE(json_extract(state_json,'$.position'),0),id); UPDATE metadata SET value='5' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	after := f.importState()
	delete(before, "metadata")
	delete(after, "metadata")
	delete(after, "project_map_import_membership")
	delete(after, "project_map_import_approval_history")
	delete(after, "project_map_import_source_proofs")
	delete(after, "project_map_import_first_captures")
	delete(after, "project_map_import_initial_captures")
	delete(after, "project_map_import_latest_occurrences")
	if !reflect.DeepEqual(before, after) {
		t.Fatal("v6 rewrote predecessor rows")
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	var id string
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT entry_id,source_revision FROM project_map_import_membership WHERE project_id=? AND source_key=? AND item_key=?`, f.project, doc.Source.Key, omitted.SourceKey).Scan(&id, &revision); err != nil || id != initial.EntryID || revision != 1 {
		t.Fatalf("incorrect first membership %q/%d: %v", id, revision, err)
	}

	selected := doc
	selected.Source.Snapshot = "returning"
	selected.Entries = []projectmap.ImportItem{omitted}
	ready := f.previewImport(selected)
	if !ready.Ready || ready.Plan[0].EntryID != initial.EntryID {
		t.Fatal(ready)
	}
	for _, table := range []string{"project_map_import_items", "project_map_import_approvals", "project_map_import_identities"} {
		if _, err := f.store.DB().Exec(`DELETE FROM `+table+` WHERE project_id=? AND source_key=? AND item_key=?`, f.project, doc.Source.Key, omitted.SourceKey); err != nil {
			t.Fatal(err)
		}
	}
	state := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", selected), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "missing-catalog", projectmap.ImportApplyRequest{Document: ready.Document, PreviewSHA256: ready.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(state, f.importState()) {
		t.Fatal("returning item changed durable state")
	}
	if err := f.validate(); err == nil {
		t.Fatal("snapshot accepted incomplete catalogs")
	}

	selected.Entries[0].SourceKey = "genuinely-new-track"
	selected.Source.Snapshot = "genuinely-new"
	if receipt := f.applyImport(f.previewImport(selected), "genuinely-new"); receipt.Created != 1 {
		t.Fatal(receipt)
	}
}

func TestMapImportMembershipRefusesInconsistentCatalogDuringUpgrade(t *testing.T) {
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
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures; DROP TABLE project_map_import_source_proofs; DROP TABLE project_map_import_approval_history; DROP TABLE project_map_import_membership;
		DROP INDEX project_map_entries_editorial_order; CREATE INDEX project_map_entries_editorial_order ON project_map_entries(project_id,archived,COALESCE(json_extract(state_json,'$.position'),0),id); UPDATE metadata SET value='5' WHERE key='schema:project_map';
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

func TestMapV11UpgradeRefusesMissingSourceProof(t *testing.T) {
	for _, tc := range []struct {
		name            string
		missingRevision int64
	}{
		{"intact", 0},
		{"missing-first-proof", 1},
		{"missing-second-proof-after-staging", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			doc := importDocument()
			returning := doc.Entries[0]
			returning.SourceKey = "returning-track"
			doc.Entries = append(doc.Entries, returning)
			f.applyImport(f.previewImport(doc), "v11-source")
			doc.Source.Snapshot = "last-approval-before-omission"
			f.applyImport(f.previewImport(doc), "v11-latest-approval")
			mapping := f.importRecord(2).Mappings[1]
			if mapping.SourceKey != returning.SourceKey || mapping.SourceRevision != 2 {
				t.Fatalf("fixture did not approve the returning item in revision 2: %+v", mapping)
			}
			doc.Source.Snapshot = "head-without-returning-item"
			doc.Entries = doc.Entries[:1]
			f.applyImport(f.previewImport(doc), "v11-omit")
			db := f.store.DB()
			if _, err := db.ExecContext(t.Context(), `DROP TABLE project_map_import_latest_occurrences;
 UPDATE metadata SET value='11' WHERE key='schema:project_map'`); err != nil {
				t.Fatal(err)
			}
			if tc.missingRevision != 0 {
				const key = `WHERE project_id=? AND source_key=? AND revision=?`
				var proof string
				if err := db.QueryRowContext(t.Context(), `SELECT record_sha256 FROM project_map_import_source_proofs `+key,
					f.project, doc.Source.Key, tc.missingRevision).Scan(&proof); err != nil {
					t.Fatal(err)
				}
				result, err := db.ExecContext(t.Context(), `DELETE FROM project_map_import_source_proofs `+key,
					f.project, doc.Source.Key, tc.missingRevision)
				if err != nil {
					t.Fatal(err)
				}
				if rows, err := result.RowsAffected(); err != nil || rows != 1 {
					t.Fatalf("expected exactly one removed v11 source proof, got %d: %v", rows, err)
				}
				// Revision 1 stages occurrence witnesses before a missing revision 2
				// proof aborts, so comparing the entire state also tests rollback.
				before := f.importState()
				err = projectmap.EnsureSchema(t.Context(), f.store)
				var domain *core.Error
				if !errors.As(err, &domain) || domain.Code != "storage_unavailable" {
					t.Fatalf("wanted storage_unavailable for missing retained proof: %v", err)
				}
				if !reflect.DeepEqual(before, f.importState()) {
					t.Fatal("failed upgrade changed the predecessor database")
				}
				if _, err := db.ExecContext(t.Context(), `INSERT INTO project_map_import_source_proofs(project_id,source_key,revision,record_sha256) VALUES(?,?,?,?)`,
					f.project, doc.Source.Key, tc.missingRevision, proof); err != nil {
					t.Fatal(err)
				}
			}
			if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatalf("intact v11 fixture must upgrade: %v", err)
			}
			var occurrence int64
			if err := db.QueryRowContext(t.Context(), `SELECT source_revision FROM project_map_import_latest_occurrences WHERE project_id=? AND source_key=? AND item_key=?`,
				f.project, doc.Source.Key, returning.SourceKey).Scan(&occurrence); err != nil || occurrence != mapping.SourceRevision {
				t.Fatalf("upgrade did not seed returning item's revision %d: got %d, %v", mapping.SourceRevision, occurrence, err)
			}
			doc.Source.Snapshot = "preview-return"
			doc.Entries = []projectmap.ImportItem{returning}
			preview := f.previewImport(doc)
			if !preview.Ready || len(preview.Plan) != 1 || preview.Plan[0].EntryID != mapping.EntryID || preview.Plan[0].Action != "unchanged" {
				t.Fatalf("upgraded catalog did not recognize returning item: %+v", preview)
			}
		})
	}
}

func TestMapImportApprovalHistoryMigrationKeepsExactApprovals(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	item := doc.Entries[0]
	item.SourceKey = "returning-track"
	item.Entry.Title = "Original approved title"
	doc.Entries = append(doc.Entries, item)
	f.applyImport(f.previewImport(doc), "approval-history-first")
	old := f.importRecord(1).Mappings[1]
	item.ExpectedRevision = old.EntryRevision
	item.Entry.Title = "Updated approved title"
	doc.Entries[1] = item
	doc.Source.Snapshot = "approved update"
	f.applyImport(f.previewImport(doc), "approval-history-update")
	approved := f.importRecord(2).Mappings[1]
	doc.Entries = doc.Entries[:1]
	doc.Source.Snapshot = "omitted from latest import"
	f.applyImport(f.previewImport(doc), "approval-history-omission")

	convertImportToLegacyIdentityLayout(t, f.store, "6")
	before := f.importState()
	if err := f.validate(); err != nil {
		t.Fatal("canonical v6 predecessor refused", err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("v6 migration must not reinsert existing membership", err)
	}
	after := f.importState()
	delete(before, "metadata")
	delete(after, "metadata")
	delete(after, "project_map_import_approval_history")
	delete(after, "project_map_import_source_proofs")
	delete(after, "project_map_import_first_captures")
	delete(after, "project_map_import_initial_captures")
	delete(after, "project_map_import_latest_occurrences")
	if !reflect.DeepEqual(before, after) {
		t.Fatal("migration rewrote predecessor history or inventory")
	}
	for _, want := range []projectmap.ImportMapping{old, approved} {
		var id string
		var revision int64
		err := f.store.DB().QueryRow(`SELECT entry_id,entry_revision FROM project_map_import_approval_history WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=?`, f.project, doc.Source.Key, item.SourceKey, want.SourceRevision).Scan(&id, &revision)
		if err != nil || id != want.EntryID || revision != want.EntryRevision {
			t.Fatalf("source revision %d lost its precise approval: %q/%d, %v", want.SourceRevision, id, revision, err)
		}
	}
	if err := f.validate(); err != nil {
		t.Fatal("exact projected v7 history rejected", err)
	}

	item.ExpectedRevision = approved.EntryRevision
	doc.Entries = []projectmap.ImportItem{item}
	doc.Source.Snapshot = "returning with current approval"
	preview := f.previewImport(doc)
	if !preview.Ready || preview.Plan[0].Action != "unchanged" || preview.Plan[0].EntryID != approved.EntryID {
		t.Fatal(preview)
	}
	if receipt := f.applyImport(preview, "approval-history-return"); receipt.Revision != 4 || receipt.Unchanged != 1 {
		t.Fatal(receipt)
	}
	if err := f.validate(); err != nil {
		t.Fatal("new transactional projection did not match source history", err)
	}
}

func TestMapImportMigrationPreservesSourceLifetimeBeyondOneDocument(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	template := doc.Entries[0]
	for generation := 0; generation < 2; generation++ {
		doc.Source.Snapshot = fmt.Sprintf("generation-%d", generation)
		doc.Entries = nil
		for n := 0; n < 51; n++ {
			item := template
			item.SourceKey = fmt.Sprintf("track-%d-%02d", generation, n)
			item.Entry.Title = item.SourceKey
			doc.Entries = append(doc.Entries, item)
		}
		if got := f.applyImport(f.previewImport(doc), doc.Source.Snapshot); got.Revision != int64(generation+1) {
			t.Fatal(got)
		}
	}
	first := f.importRecord(1)
	convertImportToLegacyIdentityLayout(t, f.store, "6")
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM project_map_import_approval_history WHERE project_id=? AND source_key=?`, f.project, doc.Source.Key).Scan(&count); err != nil || count != 102 {
		t.Fatalf("migration lost lifetime approvals: %d, %v", count, err)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	// Reopen a v8 layout without the v9 derived approval indexes.
	// Two disjoint generations exceed the per-document limit but remain
	// part of this source's membership inventory after upgrading.
	if _, err := f.store.DB().ExecContext(t.Context(), `DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures; DROP TABLE project_map_import_source_proofs;
		DROP INDEX project_map_approval_source_revision;
		DROP INDEX project_map_approval_entry_revision;
		DROP INDEX project_map_latest_approval_source_revision;
		DROP INDEX project_map_import_item_source_revision;
		UPDATE metadata SET value='8' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("v8 upgrade lost indexed lifetime approval history:", err)
	}
	for _, name := range []string{"project_map_approval_source_revision", "project_map_approval_entry_revision", "project_map_latest_approval_source_revision"} {
		var present bool
		if err := f.store.DB().QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND name=?)`, name).Scan(&present); err != nil || !present {
			t.Fatalf("v8 upgrade did not install approval index %s: %v", name, err)
		}
	}
	if err := f.validate(); err != nil {
		t.Fatal("upgraded indexed lifetime approval history failed validation:", err)
	}
	doc.Source.Snapshot = "first-track-returns"
	doc.Entries = first.Document.Entries[:1]
	preview := f.previewImport(doc)
	if !preview.Ready || preview.Plan[0].Action != "unchanged" || preview.Plan[0].EntryID != first.Mappings[0].EntryID {
		t.Fatal(preview)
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

func TestImportRequiresExactLiveCaptureTimestamps(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "capture-timestamp-initial")
	m := f.importRecord(1).Mappings[0]
	doc.Source.Snapshot = "follow-up approval"
	original := f.previewImport(doc)
	if !original.Ready || original.Plan[0].Action != "unchanged" {
		t.Fatal(original)
	}
	db := f.store.DB()
	var stamp string
	if err := db.QueryRowContext(t.Context(), `SELECT created_at FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=?`, f.project, m.EntryID, m.EntryRevision).Scan(&stamp); err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		t.Fatal(err)
	}
	// The history row is independently canonical, but no longer agrees with the live row.
	other := at.Add(time.Hour).Format(time.RFC3339Nano)
	if _, err := db.ExecContext(t.Context(), `UPDATE project_map_entry_history SET created_at=?, state_json=json_set(state_json,'$.created_at',?,'$.updated_at',?) WHERE project_id=? AND entry_id=? AND revision=?`, other, other, other, f.project, m.EntryID, m.EntryRevision); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), 503)
	expect(t, f.call("POST", f.importPath(), f.admin, "capture-timestamp-refusal", projectmap.ImportApplyRequest{Document: original.Document, PreviewSHA256: original.PreviewSHA256}), 503)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("invalid capture changed state")
	}
}

func TestMapImportV6ApprovalMigrationChecksCapturedRowMetadata(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "v6-captured-metadata-fixture")
	doc.Source.Snapshot = "second-approved-capture"
	doc.Entries[0].ExpectedRevision = 1
	doc.Entries[0].Entry.Title = "Later imported title"
	f.applyImport(f.previewImport(doc), "v6-captured-metadata-second")
	m := f.importRecord(2).Mappings[0]
	entryPath := "/api/v1/projects/" + f.project + "/map/entries/" + m.EntryID
	expect(t, f.call("PATCH", entryPath, f.admin, "later-manual-title", map[string]any{"expected_revision": 2, "changes": map[string]any{"title": "Later legitimate manual title"}}), 200)
	db := f.store.DB()
	var stamp string
	if err := db.QueryRowContext(t.Context(), `SELECT created_at FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=?`, f.project, m.EntryID, m.EntryRevision).Scan(&stamp); err != nil {
		t.Fatal(err)
	}
	update := func(value string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `UPDATE project_map_entry_history SET created_at=? WHERE project_id=? AND entry_id=? AND revision=?`, value, f.project, m.EntryID, m.EntryRevision); err != nil {
			t.Fatal(err)
		}
	}
	convertImportToLegacyIdentityLayout(t, f.store, "6")
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		t.Fatal(err)
	}
	update(at.Add(time.Hour).Format(time.RFC3339Nano))
	before := f.importState()
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("v6 migration accepted a row timestamp inconsistent with captured state")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("invalid capture changed predecessor")
	}
	update(stamp)
	var original string
	if err := db.QueryRowContext(t.Context(), `SELECT state_json FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=?`,
		f.project, m.EntryID, m.EntryRevision).Scan(&original); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE project_map_entry_history SET state_json=json_set(state_json,'$.created_at',?)
		WHERE project_id=? AND entry_id=? AND revision=?`, at.Add(-time.Hour).Format(time.RFC3339Nano), f.project, m.EntryID, m.EntryRevision); err != nil {
		t.Fatal(err)
	}
	before = f.importState()
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil || !reflect.DeepEqual(before, f.importState()) {
		t.Fatalf("v6 migration accepted changed original creation time or wrote partial state: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE project_map_entry_history SET state_json=? WHERE project_id=? AND entry_id=? AND revision=?`,
		original, f.project, m.EntryID, m.EntryRevision); err != nil {
		t.Fatal(err)
	}
	var liveRaw, firstRaw string
	var liveTitle string
	if err := db.QueryRow(`SELECT title,state_json FROM project_map_entries WHERE project_id=? AND id=?`, f.project, m.EntryID).Scan(&liveTitle, &liveRaw); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT state_json FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=1`, f.project, m.EntryID).Scan(&firstRaw); err != nil {
		t.Fatal(err)
	}
	writeLive := func(revision int, title, raw string) {
		t.Helper()
		if _, err := db.Exec(`UPDATE project_map_entries SET revision=?,title=?,state_json=? WHERE project_id=? AND id=?`, revision, title, raw, f.project, m.EntryID); err != nil {
			t.Fatal(err)
		}
	}
	assertRefused := func(label string) {
		t.Helper()
		before := f.importState()
		if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil || !reflect.DeepEqual(f.importState(), before) {
			t.Fatalf("v6 migration accepted %s or changed predecessor: %v", label, err)
		}
	}
	const corruptTitle = "Different unrecorded title"
	writeLive(3, corruptTitle, strings.Replace(liveRaw, liveTitle, corruptTitle, 1))
	assertRefused("live title that disagrees with its same-revision capture")
	var first projectmap.Entry
	if err := json.Unmarshal([]byte(firstRaw), &first); err != nil {
		t.Fatal(err)
	}
	writeLive(1, first.Title, firstRaw)
	assertRefused("coherent live revision behind the retained approval")
	// A coherent, legitimately newer manual revision remains valid.
	writeLive(3, liveTitle, liveRaw)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("repaired capture failed migration", err)
	}
}

// Exact published pre-section migrations. Start at authentic v2, rather than
// deleting metadata from a v3 schema and calling that an upgrade fixture.
var preSectionMigrations = [][]string{{
	`CREATE TABLE project_map_entries (
 project_id TEXT NOT NULL,
 id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('workstream','return_point')),
 title TEXT NOT NULL,
 state TEXT NOT NULL,
 archived INTEGER NOT NULL CHECK(archived IN (0,1)),
 revision INTEGER NOT NULL CHECK(revision>=1),
 state_json TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 );`,
	`CREATE INDEX project_map_entries_order ON project_map_entries(project_id,archived,id);`,
	`CREATE INDEX project_map_entries_kind_order ON project_map_entries(project_id,archived,kind,id);`,
	`CREATE TABLE project_map_entry_history (
 project_id TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 state_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,entry_id,revision),
 FOREIGN KEY(project_id,entry_id) REFERENCES project_map_entries(project_id,id) ON DELETE CASCADE
 );`,
	`CREATE TABLE job_workstreams (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 workstream_id TEXT,
 workstream_title TEXT NOT NULL,
 PRIMARY KEY(project_id,job_id),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,workstream_id) REFERENCES project_map_entries(project_id,id)
 );`,
	`CREATE TABLE job_workstream_history (
 project_id TEXT NOT NULL,
 job_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 workstream_id TEXT,
 workstream_title TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 job_revision INTEGER NOT NULL CHECK(job_revision>=1),
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,job_id,revision),
 FOREIGN KEY(project_id,job_id) REFERENCES jobs(project_id,id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,workstream_id) REFERENCES project_map_entries(project_id,id)
 );`,
}, {
	`CREATE TABLE project_map_import_sources (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 record_json TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key),
 FOREIGN KEY(project_id) REFERENCES projects(id) ON DELETE CASCADE
 );
 CREATE TABLE project_map_import_history (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>=1),
 actor_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 record_json TEXT NOT NULL,
 created_at TEXT NOT NULL,
 PRIMARY KEY(project_id,source_key,revision),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE
 );
 CREATE TABLE project_map_import_items (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=1),
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 FOREIGN KEY(project_id,source_key) REFERENCES project_map_import_sources(project_id,source_key) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision)
 );`}}

func TestMapSectionMigrationCopiesRetainedColumnsByName(t *testing.T) {
	f := setupWithMapSchema(t, func(ctx context.Context, s *core.Store) error {
		first := append([]string(nil), preSectionMigrations[0]...)
		first[0] = strings.Replace(first[0], " title TEXT NOT NULL,\n state TEXT NOT NULL,", " state TEXT NOT NULL,\n title TEXT NOT NULL,", 1)
		return s.EnsureSchema(ctx, "project_map", first, preSectionMigrations[1])
	})
	entry := workstream()
	entry.Title, entry.State = "Planning", "active"
	created := f.create("pre-section-named-columns", entry)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	w := f.call("GET", f.base()+"/"+created.ID, f.reader, "", nil)
	expect(t, w, 200)
	var current projectmap.Entry
	decode(t, w, &current)
	if current.Title != entry.Title || current.State != entry.State {
		t.Fatalf("rebuild changed semantic column values: %q, %q", current.Title, current.State)
	}
}

func TestMapSectionMigrationPreservesVersionTwoRowsAndRestarts(t *testing.T) {
	f := setupWithMapSchema(t, func(ctx context.Context, s *core.Store) error {
		return s.EnsureSchema(ctx, "project_map", preSectionMigrations...)
	})
	// Use the current writer to seed historical import rows, then strip its
	// additive approval and identity tables before running the genuine predecessor migration.
	if _, err := f.store.DB().Exec(projectmap.ImportIdentitySchemaSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(projectmap.ImportApprovalSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(projectmap.ImportMembershipSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(projectmap.ImportApprovalHistorySchemaSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(projectmap.ImportSourceProofSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	// The current writer checks for any retained first-capture witness,
	// even when starting a new source. This temporary table is removed
	// before validating the v2 layout.
	if _, err := f.store.DB().Exec(projectmap.ImportFirstCaptureSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(projectmap.ImportInitialCaptureSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(projectmap.ImportApprovalRevisionIndexSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{
		projectmap.ImportLatestOccurrenceSchemaSQL(),
		projectmap.ImportLatestOccurrenceSourceRevisionIndexSchemaSQL(),
		projectmap.ImportMembershipSourceRevisionIndexSchemaSQL(),
	} {
		if _, err := f.store.DB().Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	doc := importDocument()
	preview := f.previewImport(doc)
	receipt := f.applyImport(preview, "pre-section-import")
	var predecessorPrincipal string
	if err := f.store.DB().QueryRow(`SELECT principal_id FROM credentials WHERE is_admin=1`).Scan(&predecessorPrincipal); err != nil {
		t.Fatal(err)
	}
	// Rebuild the predecessor's literal preview wire contract independently
	// of the current preview handler, without a source revision field.
	predecessorPreview, err := json.Marshal(struct {
		Domain    string          `json:"domain"`
		Instance  string          `json:"instance"`
		Project   string          `json:"project"`
		Principal string          `json:"principal"`
		Worker    string          `json:"worker"`
		Document  json.RawMessage `json:"document"`
	}{"firecontroller.map-import.preview/v1", f.store.InstanceID(), f.project, predecessorPrincipal, f.worker, predecessorImportDocument(false)})
	if err != nil {
		t.Fatal(err)
	}
	originalPreview := preview
	originalPreview.PreviewSHA256 = fmt.Sprintf("%x", sha256.Sum256(predecessorPreview))
	// The v2 writer at 37d4e7dc keyed the receipt on the normalized
	// document (plus the core worker binding), not the preview wrapper.
	// Seed that retained wire row independently of the current writer.
	const predecessorResponse = `{"source_key":"selected-history","revision":1,"outcome":"imported","created":1,"updated":0,"unchanged":0}`
	legacyRequest, err := json.Marshal(struct {
		Request json.RawMessage
		Worker  string
	}{predecessorImportDocument(false), f.worker})
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.store.DB().ExecContext(t.Context(), `UPDATE receipts SET fingerprint=?,response_json=?
		WHERE operation='map.import.apply' AND key='pre-section-import'`, fmt.Sprintf("%x", sha256.Sum256(legacyRequest)), predecessorResponse)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("predecessor receipt fixture count=%d: %v", n, err)
	}
	var expectedReceipt projectmap.ImportReceipt
	if err := json.Unmarshal([]byte(predecessorResponse), &expectedReceipt); err != nil || expectedReceipt != receipt {
		t.Fatalf("predecessor wire response changed: %+v / %+v: %v", expectedReceipt, receipt, err)
	}
	// The historical read verifies the exact retained proof without
	// requiring the current-head index on latest approvals.
	record := f.importRecord(receipt.Revision)
	if record.Revision != 1 || len(record.Mappings) != 1 {
		t.Fatalf("unexpected predecessor mapping: %+v", record)
	}
	id := record.Mappings[0].EntryID
	v := doc.Entries[0].Entry
	v.Title = "Manual retained edit"
	expect(t, f.replace(id, "pre-section-edit", 1, v), 200)
	w := f.call("POST", "/api/v1/projects/"+f.project+"/jobs", f.token, "linked-job", map[string]string{"title": "Linked job", "brief": "Unchanged"})
	expect(t, w, 201)
	var job struct {
		ID string `json:"id"`
	}
	decode(t, w, &job)
	expect(t, f.call("PUT", "/api/v1/projects/"+f.project+"/jobs/"+job.ID+"/workstream", f.token, "pre-section-link", map[string]any{"expected_revision": 0, "workstream_id": id}), 200)
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures; DROP TABLE project_map_import_source_proofs; DROP TABLE project_map_import_approval_history; DROP TABLE project_map_import_membership; DROP TABLE project_map_import_approvals; DROP TABLE project_map_import_identities`); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err != nil {
		t.Fatal("snapshot refused authentic v2 history without later proof tables", err)
	}

	before := f.importState()
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	after := f.importState()
	// Metadata advances; all application rows retain their exact values/JSON.
	delete(before, "metadata")
	delete(after, "metadata")
	delete(after, "project_map_import_identities")
	delete(after, "project_map_import_approvals")
	delete(after, "project_map_import_membership")
	delete(after, "project_map_import_approval_history")
	delete(after, "project_map_import_source_proofs")
	delete(after, "project_map_import_first_captures")
	delete(after, "project_map_import_initial_captures")
	delete(after, "project_map_import_latest_occurrences")
	if !reflect.DeepEqual(before, after) {
		t.Fatal("section migration changed retained data")
	}
	var version string
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&version); err != nil || version != "12" {
		t.Fatal(version, err)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.DB().Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Fatal("migration broke FK graph")
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	unchanged := f.importState()
	if err = projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unchanged, f.importState()) {
		t.Fatal("repeated startup was not inert")
	}
	if err = f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := core.Open(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	f.store = reopened
	f.mount()
	if err = projectmap.EnsureSchema(t.Context(), reopened); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unchanged, f.importState()) {
		t.Fatal("restart changed data")
	}
	if replayed := f.applyImport(originalPreview, "pre-section-import"); replayed != receipt {
		t.Fatalf("original v2-layout receipt changed across restart: got %+v want %+v", replayed, receipt)
	}
	if !reflect.DeepEqual(unchanged, f.importState()) {
		t.Fatal("original source receipt replay wrote new state")
	}
	section := projectmap.Editable{Kind: "section", Title: "Added after upgrade", Description: "Markdown **text**"}
	f.create("section-after-migration", section)
}

func TestMapSectionMigrationFailureRollsBackVersionTwo(t *testing.T) {
	f := setupWithMapSchema(t, func(ctx context.Context, s *core.Store) error {
		return s.EnsureSchema(ctx, "project_map", preSectionMigrations...)
	})
	original := f.create("before-failure", workstream())
	// A corrupt old row must fail the new CHECK on reinsert. Dropped tables,
	// cascades, temp copies and metadata must all roll back together.
	if _, err := f.store.DB().Exec(`PRAGMA ignore_check_constraints=ON; UPDATE project_map_entries SET kind='invalid' WHERE id=?; PRAGMA ignore_check_constraints=OFF`, original.ID); err != nil {
		t.Fatal(err)
	}
	before, schemaBefore := f.importState(), f.importSchemaState(t)
	if _, ok := schemaBefore["index:project_map_entries_kind_order"]; !ok {
		t.Fatal("v2 rollback fixture must retain its kind/order index")
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("invalid old data migrated")
	}
	if !reflect.DeepEqual(schemaBefore, f.importSchemaState(t)) {
		t.Fatal("failed migration changed predecessor schema definitions")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("failed migration changed old data")
	}
	var ddl string
	if err := f.store.DB().QueryRow(`SELECT sql FROM sqlite_schema WHERE name='project_map_entries'`).Scan(&ddl); err != nil || strings.Contains(ddl, "'section'") {
		t.Fatal("failed migration changed old schema", err)
	}
	// Repair the deliberately corrupt fixture, then retry the same migration.
	if _, err := f.store.DB().Exec(`UPDATE project_map_entries SET kind='workstream' WHERE id=?`, original.ID); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestReturningImportRejectsMissingApprovalSourceHistory(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	other := doc.Entries[0]
	other.SourceKey = "omitted-approval"
	other.Entry.Title = "Omitted after approval"
	doc.Entries = append(doc.Entries, other)
	f.applyImport(f.previewImport(doc), "source-binding-first")
	doc.Source.Snapshot = "omission"
	doc.Entries = doc.Entries[:1]
	f.applyImport(f.previewImport(doc), "source-binding-next")
	doc.Source.Snapshot = "return"
	doc.Entries = append(doc.Entries, other)
	if preview := f.previewImport(doc); !preview.Ready || preview.Plan[1].Action != "unchanged" {
		t.Fatal(preview)
	}
	// A present archived row with changed bytes cannot borrow the exact
	// first/latest binding from the independently stored indexes.
	var canonical string
	if err := f.store.DB().QueryRow(`SELECT record_json FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=1`, f.project, doc.Source.Key).Scan(&canonical); err != nil {
		t.Fatal(err)
	}
	var changed projectmap.ImportRecord
	if err := json.Unmarshal([]byte(canonical), &changed); err != nil {
		t.Fatal(err)
	}
	changed.Document.Source.Snapshot = "different archived snapshot"
	changedCanonical, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projectmap.DecodeImportRecordForTest(string(changedCanonical)); err != nil || string(changedCanonical) == canonical {
		t.Fatalf("fixture must change the raw record but still satisfy its canonical decoder: %v", err)
	}
	for _, damage := range []string{`{}`, canonical + " ", string(changedCanonical)} {
		if _, err := f.store.DB().Exec(`UPDATE project_map_import_history SET record_json=? WHERE project_id=? AND source_key=? AND revision=1`, damage, f.project, doc.Source.Key); err != nil {
			t.Fatal(err)
		}
		expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), 503)
		if err := f.validate(); err == nil {
			t.Fatal("damaged source record accepted by snapshot inspection")
		}
	}
	if _, err := f.store.DB().Exec(`UPDATE project_map_import_history SET record_json=? WHERE project_id=? AND source_key=? AND revision=1`, canonical, f.project, doc.Source.Key); err != nil {
		t.Fatal(err)
	}
	if preview := f.previewImport(doc); !preview.Ready {
		t.Fatal("restored original bytes did not restore approval", preview)
	}
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	result, err := conn.ExecContext(t.Context(), `DELETE FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=1`, f.project, doc.Source.Key)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = conn.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), 503)
}

func TestEditorialMigrationKeepsUnrelatedMalformedArchiveLocal(t *testing.T) {
	f := setupWithMapSchema(t, func(ctx context.Context, s *core.Store) error {
		return s.EnsureSchema(ctx, "project_map", preSectionMigrations...)
	})
	broken := workstream()
	broken.Title = "Damaged archive"
	broken.Archived = true
	badID := f.create("archived-before-editorial", broken).ID
	good := workstream()
	good.Title = "Readable map"
	goodID := f.create("good-before-editorial", good).ID
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_entries SET state_json='{' WHERE project_id=? AND id=?`, f.project, badID); err != nil {
		t.Fatal(err)
	}
	if got := f.read(goodID); got.Title != good.Title {
		t.Fatal(got)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("unrelated damaged archive blocked upgrade", err)
	}
	if got := f.read(goodID); got.Title != good.Title {
		t.Fatal(got)
	}
	expect(t, f.call("GET", f.base()+"/"+badID, f.token, "", nil), 503)
	if err := f.validate(); err == nil {
		t.Fatal("backup accepted damaged retained JSON")
	}
}

func TestMapV1ProtectsSurvivingEditorialIndexName(t *testing.T) {
	for _, owner := range []string{"absent", "legacy-map", "unrelated"} {
		t.Run(owner, func(t *testing.T) {
			f := setupWithMapSchema(t, func(ctx context.Context, s *core.Store) error {
				return s.EnsureSchema(ctx, "project_map", preSectionMigrations[:1]...)
			})
			var ddl string
			switch owner {
			case "legacy-map":
				ddl = `CREATE INDEX project_map_entries_editorial_order ON project_map_entries(project_id,archived,COALESCE(json_extract(state_json,'$.position'),0),id)`
			case "unrelated":
				ddl = `CREATE INDEX Project_Map_Entries_Editorial_Order ON jobs(project_id,id)`
			}
			if ddl != "" {
				if _, err := f.store.DB().ExecContext(t.Context(), ddl); err != nil {
					t.Fatal(err)
				}
			}
			before, schemaBefore := f.importState(), f.importSchemaState(t)
			err := projectmap.EnsureSchema(t.Context(), f.store)
			if owner == "unrelated" {
				var refusal *core.Error
				if !errors.As(err, &refusal) || refusal.Code != "schema_invalid" {
					t.Fatalf("startup did not reject the surviving index owner: %v", err)
				}
				if !reflect.DeepEqual(before, f.importState()) || !reflect.DeepEqual(schemaBefore, f.importSchemaState(t)) {
					t.Fatal("rejected startup changed retained rows or indexes")
				}
				return
			}
			if err != nil {
				t.Fatalf("compatible predecessor did not migrate: %v", err)
			}
			var version string
			if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&version); err != nil || version != "12" {
				t.Fatalf("compatible predecessor did not reach v12: version=%q err=%v", version, err)
			}
		})
	}
}

func TestMapV7CannotStampIncompatibleSectionTable(t *testing.T) {
	f := setupWithMapSchema(t, func(ctx context.Context, s *core.Store) error {
		return s.EnsureSchema(ctx, "project_map", preSectionMigrations...)
	})
	db := f.store.DB()
	for _, ddl := range []string{
		projectmap.ImportIdentitySchemaSQL(), projectmap.ImportApprovalSchemaSQL(),
		projectmap.ImportMembershipSchemaSQL(), projectmap.ImportApprovalHistorySchemaSQL(),
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE metadata SET value='7' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	var failure *core.Error
	if err := projectmap.EnsureSchema(t.Context(), f.store); !errors.As(err, &failure) ||
		failure.Code != "schema_invalid" || !strings.Contains(failure.Message, "section table") {
		t.Fatalf("migration did not reject the old two-kind table: %v", err)
	}
	var version, proofTables int
	if err := db.QueryRow(`SELECT CAST(value AS INTEGER),
		(SELECT count(*) FROM sqlite_schema WHERE name='project_map_import_source_proofs')
		FROM metadata WHERE key='schema:project_map'`).Scan(&version, &proofTables); err != nil || version != 7 || proofTables != 0 {
		t.Fatalf("invalid predecessor was changed: version=%d proof tables=%d err=%v", version, proofTables, err)
	}
}
