package projectmap_test

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestMapV10FirstCaptureBackfillPreservesWriterAndManualAttribution(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			f := setup(t)
			doc := importDocument()
			f.applyImport(f.previewImport(doc), "first-capture-entry")
			id := f.importRecord(1).Mappings[0].EntryID
			doc.Entries[0].Entry.Title = "Retained edit"
			doc.Entries[0].ExpectedRevision = 1
			if manual {
				expect(t, f.replace(id, "ordinary-editor", 1, doc.Entries[0].Entry), http.StatusOK)
				doc.Entries[0].ExpectedRevision = 2
			}
			doc.Source.Snapshot = "first capture"
			f.applyImport(f.previewImport(doc), "first-capture-import")
			doc.Entries[0].ExpectedRevision = 2
			doc.Source.Snapshot = "later recapture"
			f.applyImport(f.previewImport(doc), "later-recapture")
			db := f.store.DB()
			var author string
			if err := db.QueryRow(`SELECT actor_id FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=2`, f.project, id).Scan(&author); err != nil {
				t.Fatal(err)
			}
			if (author != f.importRecord(2).ActorID) != manual {
				t.Fatal("editor fixture did not distinguish the author")
			}

			// Recover the canonical v9 layout without changing any of its
			// source, proof, approval or entry rows.
			if _, err := db.Exec(`DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures;
			 UPDATE metadata SET value='9' WHERE key='schema:project_map'`); err != nil {
				t.Fatal(err)
			}
			before := f.importState()
			if err := f.validate(); err != nil {
				t.Fatal("v9 snapshot refused", err)
			}
			if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("v9 startup migration refused", err)
			}
			after := f.importState()
			delete(after, "project_map_import_first_captures")
			delete(after, "project_map_import_initial_captures")
			delete(after, "project_map_import_latest_occurrences")
			delete(after, "metadata")
			delete(before, "metadata")
			if !reflect.DeepEqual(before, after) {
				t.Fatal("migration rewrote v9 retained facts")
			}
			assertWitness := func() {
				t.Helper()
				var revision, count int
				if err := db.QueryRow(`SELECT source_revision FROM project_map_import_first_captures WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=2`,
					f.project, doc.Source.Key, doc.Entries[0].SourceKey).Scan(&revision); err != nil || revision != 2 {
					t.Fatalf("later approval changed the original witness: revision=%d err=%v", revision, err)
				}
				if err := db.QueryRow(`SELECT count(*) FROM project_map_import_first_captures WHERE project_id=? AND source_key=?`, f.project, doc.Source.Key).Scan(&count); err != nil || count != 1 {
					t.Fatalf("unnecessary recapture rows: count=%d err=%v", count, err)
				}
			}
			assertWitness()
			if err := f.validate(); err != nil {
				t.Fatal("new snapshot refused", err)
			}
			doc.Source.Snapshot = "after migration"
			if preview := f.previewImport(doc); !preview.Ready || preview.Plan[0].Action != "unchanged" {
				t.Fatal(preview)
			} else {
				f.applyImport(preview, "approved-after-migration")
			}
			assertWitness()
			if err := f.validate(); err != nil {
				t.Fatal("snapshot refused genuine input after recapture", err)
			}
		})
	}
}

func TestMapV10FirstCaptureSourceIndexInstalledOnLegacyStartup(t *testing.T) {
	for _, version := range []string{"10", "11"} {
		t.Run(version, func(t *testing.T) {
			f := setup(t)
			db := f.store.DB()
			if _, err := db.ExecContext(t.Context(), `DROP TABLE project_map_import_latest_occurrences;
      UPDATE metadata SET value=? WHERE key='schema:project_map'`, version); err != nil {
				t.Fatal(err)
			}
			if version == "10" {
				if _, err := db.ExecContext(t.Context(), `DROP INDEX project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.ExecContext(t.Context(), "DROP INDEX project_map_first_capture_source_revision"); err != nil {
				t.Fatal(err)
			}
			if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("startup could not rebuild a derived index", err)
			}
			var actual, stamp string
			if err := db.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_schema WHERE type='index' AND name='project_map_first_capture_source_revision'").Scan(&actual); err != nil ||
				!projectmap.SchemaDefinitionsMatch(actual, projectmap.ImportFirstCaptureSourceRevisionIndexSchemaSQL()) {
				t.Fatalf("startup installed wrong index: %q, %v", actual, err)
			}
			if err := db.QueryRowContext(t.Context(), "SELECT value FROM metadata WHERE key='schema:project_map'").Scan(&stamp); err != nil || stamp != "12" {
				t.Fatalf("startup installed wrong schema version: %q, %v", stamp, err)
			}
			if _, err := db.ExecContext(t.Context(), `DROP INDEX project_map_first_capture_source_revision;
     CREATE INDEX project_map_first_capture_source_revision ON project_map_import_first_captures(project_id,source_revision,source_key)`); err != nil {
				t.Fatal(err)
			}
			if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
				t.Fatal("startup accepted a different key order")
			}
		})
	}
}
