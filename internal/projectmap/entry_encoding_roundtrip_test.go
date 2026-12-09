package projectmap_test

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestMapLargeEntriesRoundTripAcrossSQLiteEncodings(t *testing.T) {
	for _, encoding := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			f := setupImportEncoding(t, encoding)
			doc := importDocument()
			large := strings.Repeat("<", 7000) + "界🙂"
			doc.Entries[0].Entry.Description = large
			doc.Entries[0].Entry.Position = 10
			f.applyImport(f.previewImport(doc), "create-large-entry")
			mapping := f.importRecord(1).Mappings[0]
			var raw string
			var storedBytes int
			if err := f.store.DB().QueryRow(`SELECT state_json,length(CAST(state_json AS BLOB)) FROM project_map_entries WHERE project_id=? AND id=?`, f.project, mapping.EntryID).Scan(&raw, &storedBytes); err != nil {
				t.Fatal(err)
			}
			const oldSQLBound = (64 << 10) + 2048
			if len(raw) > oldSQLBound || (storedBytes > oldSQLBound) != (encoding != "UTF-8") {
				t.Fatalf("fixture did not cross former SQL limit: UTF-8=%d, SQLite=%d", len(raw), storedBytes)
			}
			target := f.base() + "/" + mapping.EntryID
			response := f.call(http.MethodGet, target, f.admin, "", nil)
			expect(t, response, http.StatusOK)
			var live projectmap.Entry
			decode(t, response, &live)
			if live.Description != large {
				t.Fatal("live entry body changed")
			}
			// A changed source snapshot traverses the existing entry mapping.
			doc.Source.Snapshot = "retained-large-entry"
			doc.Entries[0].ExpectedRevision = 1
			preview := f.previewImport(doc)
			if !preview.Ready || len(preview.Plan) != 1 || preview.Plan[0].Action != "unchanged" || preview.Plan[0].EntryID != mapping.EntryID {
				t.Fatalf("large retained entry did not produce one ready, unchanged mapping: ready=%t plan=%+v", preview.Ready, preview.Plan)
			}
			// Move the one imported entry through the first page and tied/later
			// keyset paths, with large bodies at every position.
			tied := []string{mapping.EntryID}
			for i, position := range []int64{10, 20} {
				v := doc.Entries[0].Entry
				v.Position = position
				w := f.call(http.MethodPost, f.base(), f.admin, "editorial-large-"+string(rune('a'+i)), v)
				expect(t, w, http.StatusCreated)
				var created projectmap.Receipt
				decode(t, w, &created)
				if position == 10 {
					tied = append(tied, created.ID)
				}
			}
			sort.Strings(tied)
			editorial := "/api/v1/projects/" + f.project + "/map/editorial?limit=1"
			for i := 0; i < 3; i++ {
				w := f.call(http.MethodGet, editorial, f.admin, "", nil)
				expect(t, w, http.StatusOK)
				var page projectmap.Page[projectmap.Entry]
				decode(t, w, &page)
				if len(page.Items) != 1 || page.Items[0].Description != large || page.HasMore != (i < 2) {
					t.Fatalf("unexpected editorial page %d, items=%d, more=%t", i, len(page.Items), page.HasMore)
				}
				if i < 2 && page.Items[0].ID != tied[i] || i == 2 && page.Items[0].Position != 20 {
					t.Fatalf("wrong editorial ordering on page %d: %s", i, page.Items[0].ID)
				}
				editorial = "/api/v1/projects/" + f.project + "/map/editorial?limit=1&cursor=" + url.QueryEscape(page.Cursor)
			}
			next := doc.Entries[0].Entry
			next.State = "revision two"
			w := f.call(http.MethodPut, target, f.admin, "large-update", map[string]any{"expected_revision": 1, "entry": next})
			expect(t, w, http.StatusOK)
			readRevision := func() projectmap.Revision {
				t.Helper()
				response := f.call(http.MethodGet, target+"/history/2", f.admin, "", nil)
				expect(t, response, http.StatusOK)
				var revision projectmap.Revision
				decode(t, response, &revision)
				if revision.State.Description != large || revision.State.State != next.State || revision.Revision != 2 {
					t.Fatal("captured revision changed")
				}
				return revision
			}
			revision := readRevision()
			if err := f.validate(); err != nil {
				t.Fatal("snapshot rejected the large entry", err)
			}
			convertImportToLegacyIdentityLayout(t, f.store, "4")
			if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("v4 import backfill rejected the large captured entry", err)
			}
			if err := f.validate(); err != nil {
				t.Fatal("upgraded snapshot rejected the large entry", err)
			}
			readRevision()
			for _, column := range []string{"actor_id", "created_at"} {
				if _, err := f.store.DB().ExecContext(t.Context(), "UPDATE project_map_entry_history SET "+column+"=? WHERE project_id=? AND entry_id=? AND revision=2", strings.Repeat("x", 1<<20), f.project, mapping.EntryID); err != nil {
					t.Fatal(err)
				}
				bad := f.call(http.MethodGet, target+"/history/2", f.admin, "", nil)
				expect(t, bad, http.StatusServiceUnavailable)
				if !strings.Contains(bad.Body.String(), `"code":"storage_unavailable"`) {
					t.Fatal("bad metadata did not yield a safe error", bad.Body.String())
				}
				original := revision.ActorID
				if column == "created_at" {
					original = revision.CreatedAt
				}
				if _, err := f.store.DB().ExecContext(t.Context(), "UPDATE project_map_entry_history SET "+column+"=? WHERE project_id=? AND entry_id=? AND revision=2", original, f.project, mapping.EntryID); err != nil {
					t.Fatal(err)
				}
				restored := readRevision()
				if restored.ActorID != revision.ActorID || restored.CreatedAt != revision.CreatedAt {
					t.Fatal("captured revision metadata changed")
				}
			}
		})
	}
}
