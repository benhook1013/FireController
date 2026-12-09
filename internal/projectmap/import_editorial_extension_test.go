package projectmap_test

import (
	"net/http"
	"reflect"
	"strconv"
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestMapImportExtendsIntactEditorialHistory(t *testing.T) {
	for _, kind := range []string{"workstream", "section"} {
		t.Run(kind, func(t *testing.T) {
			testMapImportExtendsIntactEditorialHistory(t, kind)
		})
	}
}

func testMapImportExtendsIntactEditorialHistory(t *testing.T, kind string) {
	t.Helper()
	f := setup(t)
	doc := importDocument()
	if kind == "section" {
		doc.Entries[0].Entry = projectmap.Editable{Kind: kind, Title: "Selected section"}
	}
	f.applyImport(f.previewImport(doc), "editorial-extension-create")
	initial := f.importRecord(1)
	id := initial.Mappings[0].EntryID

	next := doc.Entries[0].Entry
	next.Title = "First editorial revision"
	expect(t, f.replace(id, "editorial-extension-edit-one", 1, next), http.StatusOK)
	next.Title = "Second editorial revision"
	expect(t, f.replace(id, "editorial-extension-edit-two", 2, next), http.StatusOK)
	readRevision := func(number int64) projectmap.Revision {
		t.Helper()
		w := f.call(http.MethodGet, f.base()+"/"+id+"/history/"+strconv.FormatInt(number, 10), f.reader, "", nil)
		expect(t, w, http.StatusOK)
		var revision projectmap.Revision
		decode(t, w, &revision)
		return revision
	}
	original := []projectmap.Revision{readRevision(2), readRevision(3)}
	for i, title := range []string{"First editorial revision", "Second editorial revision"} {
		if got := original[i]; got.Revision != int64(2+i) || got.State.Kind != kind || got.State.Title != title || got.ActorID == "" {
			t.Fatalf("fixture did not retain revision %d and its attribution: %+v", 2+i, got)
		}
	}
	next.Title = "Approved import update"
	doc.Source.Snapshot = "extend editorial revision"
	doc.Entries[0].ExpectedRevision, doc.Entries[0].Entry = 3, next
	preview := f.previewImport(doc)
	if !preview.Ready || len(preview.Plan) != 1 || preview.Plan[0].Action != "update" {
		t.Fatalf("intact editorial history did not permit an update: %+v", preview)
	}
	if receipt := f.applyImport(preview, "editorial-extension-apply"); receipt.Updated != 1 || receipt.Revision != 2 {
		t.Fatalf("unexpected advance: %+v", receipt)
	}
	record := f.importRecord(2)
	if got := record.Mappings[0]; got.EntryID != id || got.EntryRevision != 4 {
		t.Fatalf("update did not extend the same entry: %+v", got)
	}
	if got := readRevision(4); got.State.Title != next.Title {
		t.Fatalf("revision 4 title = %q, want approved title %q", got.State.Title, next.Title)
	}
	for _, want := range original {
		if retained := readRevision(want.Revision); !reflect.DeepEqual(retained, want) {
			t.Fatalf("import changed revision %d: got %+v, want %+v", want.Revision, retained, want)
		}
	}
	if err := f.validate(); err != nil {
		t.Fatalf("ordinary snapshot rejected the extended history: %v", err)
	}
}

func TestMapImportKeepsMixedCreationReceiptsAndSourceChain(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "mixed-guard-create-first")
	first := f.importRecord(1).Mappings[0]

	doc.Source.Snapshot = "guarded edit and new item"
	doc.Entries[0].ExpectedRevision = 1
	doc.Entries[0].Entry.Title = "Updated original track"
	newItem := doc.Entries[0]
	newItem.SourceKey = "second-track"
	newItem.ExpectedRevision = 0
	newItem.Entry.Title = "New second track"
	doc.Entries = append(doc.Entries, newItem)
	second := f.applyImport(f.previewImport(doc), "mixed-guard-edit-and-create")
	if second.Revision != 2 || second.Updated != 1 || second.Created != 1 || second.Unchanged != 0 {
		t.Fatalf("mixed legitimate receipt lost creation or edit count: %+v", second)
	}

	doc.Source.Snapshot = "keep approved identities"
	doc.Entries[0].ExpectedRevision = 2
	doc.Entries[1].ExpectedRevision = 1
	third := f.applyImport(f.previewImport(doc), "mixed-guard-capture")
	if third.Revision != 3 || third.Updated != 0 || third.Created != 0 || third.Unchanged != 2 {
		t.Fatalf("intact source chain did not admit the later provenance capture: %+v", third)
	}
	current := f.importRecord(third.Revision)
	previous := f.importRecord(second.Revision)
	if len(current.Mappings) != 2 || len(previous.Mappings) != 2 ||
		current.Mappings[0].EntryID != first.EntryID || current.Mappings[0].EntryRevision != 2 ||
		current.Mappings[1].EntryID != previous.Mappings[1].EntryID || current.Mappings[1].EntryRevision != 1 {
		t.Fatalf("source chain did not preserve exact captured entry identities: %+v", current.Mappings)
	}
}
