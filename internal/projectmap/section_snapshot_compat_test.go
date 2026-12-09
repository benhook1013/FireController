package projectmap_test

import (
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestMapSnapshotKeepsNonUniqueSectionLookupAndRepeatedTitles(t *testing.T) {
	f := setup(t)
	lookups := map[string]string{
		"section_title_lookup": `CREATE INDEX section_title_lookup ON project_map_entries(project_id,title)`,
		"import_source_lookup": `CREATE INDEX import_source_lookup ON project_map_import_sources(source_key)`,
	}
	for _, lookup := range lookups {
		if _, err := f.store.DB().ExecContext(t.Context(), lookup); err != nil {
			t.Fatal(err)
		}
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("ordinary lookup should survive current startup validation", err)
	}
	for name, want := range lookups {
		var got string
		if err := f.store.DB().QueryRowContext(t.Context(), `SELECT sql FROM sqlite_schema WHERE type='index' AND name=?`, name).Scan(&got); err != nil || got != want {
			t.Fatalf("startup changed ordinary index %s: got %q, want %q (%v)", name, got, want, err)
		}
	}
	section := projectmap.Editable{Kind: "section", Title: "Shared title"}
	first := f.create("section-first", section)
	second := f.create("section-second", section)
	if first.ID == "" || second.ID == "" || first.ID == second.ID {
		t.Fatalf("different create keys should retain different section IDs: %q and %q", first.ID, second.ID)
	}
	if err := f.validate(); err != nil {
		t.Fatal("ordinary lookup and duplicate titles should survive snapshot validation", err)
	}
	for _, receipt := range []projectmap.Receipt{first, second} {
		entry := f.read(receipt.ID)
		if entry.ID != receipt.ID || entry.Kind != section.Kind || entry.Title != section.Title {
			t.Fatalf("snapshot should retain section %q with the shared title: %+v", receipt.ID, entry)
		}
	}
}
