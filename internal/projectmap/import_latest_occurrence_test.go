package projectmap_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestMapImportLatestOccurrenceTracksAcceptedSourceRevisions(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	check := func(source, item string, want int64) {
		t.Helper()
		var revision int64
		err := f.store.DB().QueryRowContext(ctx, `SELECT source_revision FROM project_map_import_latest_occurrences
 WHERE project_id=? AND source_key=? AND item_key=?`, f.project, source, item).Scan(&revision)
		if err != nil || revision != want {
			t.Fatalf("latest occurrence %s/%s: got %d want %d: %v", source, item, revision, want, err)
		}
	}
	doc := importDocument()
	a := doc.Entries[0]
	b := a
	b.SourceKey = "track-two"
	b.Entry.Title = "Second selected track"
	doc.Entries = append(doc.Entries, b)
	first := f.previewImport(doc)
	firstReceipt := f.applyImport(first, "latest-first")
	if firstReceipt.Revision != 1 {
		t.Fatal(firstReceipt)
	}
	old := f.importRecord(1)
	check(doc.Source.Key, a.SourceKey, 1)
	check(doc.Source.Key, b.SourceKey, 1)

	recapture := first.Document
	recapture.Source.Snapshot = "provenance-only"
	recapture.Entries = append([]projectmap.ImportItem(nil), recapture.Entries[:1]...)
	second := f.previewImport(recapture)
	secondReceipt := f.applyImport(second, "latest-second")
	if secondReceipt.Revision != 2 || secondReceipt.Unchanged != 1 || secondReceipt.Updated != 0 {
		t.Fatal(secondReceipt)
	}
	head := f.importRecord(0)
	if head.Mappings[0].EntryRevision != old.Mappings[0].EntryRevision {
		t.Fatalf("recapture changed entry revision: %+v", head.Mappings[0])
	}
	// Omitting an item does not erase its independent historical witness.
	check(doc.Source.Key, a.SourceKey, 2)
	check(doc.Source.Key, b.SourceKey, 1)
	if replay := f.applyImport(first, "latest-first"); replay != firstReceipt {
		t.Fatal(replay)
	}
	unchanged := f.applyImport(f.previewImport(recapture), "latest-noop")
	if unchanged.Revision != 2 || unchanged.Outcome != "unchanged" {
		t.Fatal(unchanged)
	}
	check(doc.Source.Key, a.SourceKey, 2)
	check(doc.Source.Key, b.SourceKey, 1)
	if got := f.importRecord(1); !reflect.DeepEqual(got, old) {
		t.Fatal("historical reads must remain available after later accepted occurrences")
	}

	next := recapture
	next.Source.Snapshot = "previously-omitted-item"
	next.Entries = []projectmap.ImportItem{first.Document.Entries[1]}
	nextReceipt := f.applyImport(f.previewImport(next), "latest-third")
	if nextReceipt.Revision != 3 || nextReceipt.Updated != 0 || nextReceipt.Unchanged != 1 {
		t.Fatal(nextReceipt)
	}
	check(doc.Source.Key, a.SourceKey, 2)
	check(doc.Source.Key, b.SourceKey, 3)

	reintroduce := recapture
	reintroduce.Source.Snapshot = "new-preview-for-omitted-item"
	if preview := f.previewImport(reintroduce); !preview.Ready {
		t.Fatal("valid omitted item should be ready to reintroduce")
	}
	// In this disposable fixture only, match all of the older approval
	// pointers to revision 1. Canonical source history and v12 occurrence
	// still prove revision 2. Apply's separate revision gate is irrelevant
	// here: the mounted preview itself must not report this as ready.
	tx, err := f.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`DELETE FROM project_map_import_approval_history
 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=2`,
		`UPDATE project_map_import_items SET source_revision=1
 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=2`,
		`UPDATE project_map_import_approvals SET source_revision=1
 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=2`,
	} {
		result, err := tx.ExecContext(ctx, statement, f.project, doc.Source.Key, a.SourceKey)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("expected exactly one stale approval pointer or row: count=%d err=%v", n, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check(doc.Source.Key, a.SourceKey, 2)
	response := f.call("POST", f.importPath()+"/preview", f.admin, "", reintroduce)
	expect(t, response, http.StatusServiceUnavailable)
	var failure struct{ Error struct{ Code string } }
	decode(t, response, &failure)
	if failure.Error.Code != "storage_unavailable" {
		t.Fatalf("unexpected preview refusal: %q", failure.Error.Code)
	}
}
