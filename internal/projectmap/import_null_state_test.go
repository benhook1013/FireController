package projectmap_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
)

func TestMapImportMissingLatestHistoryReturnsSafeUnavailableWithoutWrites(t *testing.T) {
	f := setup(t)
	first := f.previewImport(importDocument())
	f.applyImport(first, "import-original")
	next := first.Document
	next.Source.Snapshot = "snapshot-two"
	f.applyImport(f.previewImport(next), "import-next-source")
	latest := f.importRecord(0)
	if latest.Revision != 2 {
		t.Fatal("fixture needs independently retained older history")
	}
	path := f.importPath() + "s/selected-history"
	firstPageRequest := path + "/history?limit=1"
	var firstPage projectmap.Page[projectmap.ImportHistorySummary]
	w := f.call("GET", firstPageRequest, f.admin, "", nil)
	expect(t, w, 200)
	decode(t, w, &firstPage)
	if len(firstPage.Items) != 1 || firstPage.Items[0].Revision != latest.Revision || !firstPage.HasMore || firstPage.Cursor == "" {
		t.Fatal(firstPage)
	}
	nextPageRequest := firstPageRequest + "&cursor=" + url.QueryEscape(firstPage.Cursor)
	w = f.call("GET", nextPageRequest, f.admin, "", nil)
	expect(t, w, 200)
	var nextPage projectmap.Page[projectmap.ImportHistorySummary]
	decode(t, w, &nextPage)
	if len(nextPage.Items) != 1 || nextPage.Items[0].Revision != 1 || nextPage.HasMore || nextPage.Cursor != "" {
		t.Fatal(nextPage)
	}
	// Prepare a valid, unused apply before damaging storage, so both write
	// planning and preview must consult the retained source pointer.
	next.Source.Snapshot = "snapshot-three"
	prepared := f.previewImport(next)
	// Simulate damaged retained storage; normal writes enforce the history
	// foreign keys. Restore enforcement before exercising any HTTP request.
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	result, deleteErr := conn.ExecContext(t.Context(), `DELETE FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=?`, f.project, latest.SourceKey, latest.Revision)
	_, restoreErr := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`)
	closeErr := conn.Close()
	if deleteErr != nil || restoreErr != nil || closeErr != nil {
		t.Fatal("damage fixture and restore foreign-key enforcement", deleteErr, restoreErr, closeErr)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		t.Fatal("fixture must remove exactly the latest history record", rows, err)
	}
	before := f.importState()
	for _, request := range []struct {
		name, method, path, key string
		body                    any
	}{
		{"latest", "GET", path, "", nil},
		{"history-first", "GET", firstPageRequest, "", nil},
		{"history-continuation", "GET", nextPageRequest, "", nil},
		{"preview", "POST", f.importPath() + "/preview", "", prepared.Document},
		{"apply", "POST", f.importPath(), "import-after-corruption", projectmap.ImportApplyRequest{Document: prepared.Document, PreviewSHA256: prepared.PreviewSHA256}},
	} {
		t.Run(request.name, func(t *testing.T) {
			w := f.call(request.method, request.path, f.admin, request.key, request.body)
			want := fmt.Sprintf("{\"error\":{\"code\":\"storage_unavailable\",\"message\":\"Stored project-map state is unavailable.\"},\"request_id\":%q}\n", w.Header().Get("X-Request-ID"))
			if w.Code != 503 || w.Header().Get("X-Request-ID") == "" || w.Body.String() != want {
				t.Errorf("missing retained history lost safe classification: status%d body%s", w.Code, w.Body.String())
			}
			if !reflect.DeepEqual(before, f.importStateFor(t)) {
				t.Fatal("failed request changed retained rows, receipts or events")
			}
		})
	}
	var failure *core.Error
	if err := f.validate(); !errors.As(err, &failure) || failure.Code != "storage_unavailable" || failure.Status != 503 {
		t.Errorf("snapshot corruption lost domain classification: %v", err)
	}
	expect(t, f.call("GET", path+"/history/1", f.admin, "", nil), 200)
	expect(t, f.call("GET", path+"/history/99", f.admin, "", nil), 404)
	expect(t, f.call("GET", f.importPath()+"s/unknown-source", f.admin, "", nil), 404)
	expect(t, f.call("GET", f.importPath()+"s/unknown-source/history", f.admin, "", nil), 404)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("failed reads/planning or validation changed retained rows, receipts or events")
	}
}

func TestMapImportHistoryRejectsGapsAcrossPages(t *testing.T) {
	for _, missing := range []int64{1, 2} {
		t.Run(fmt.Sprintf("revision-%d", missing), func(t *testing.T) {
			f := setup(t)
			doc := importDocument()
			for rev := 1; rev <= 3; rev++ {
				doc.Source.Snapshot = fmt.Sprintf("snapshot-%d", rev)
				receipt := f.applyImport(f.previewImport(doc), fmt.Sprintf("history-%d", rev))
				if receipt.Revision != int64(rev) {
					t.Fatal(receipt)
				}
			}
			path := f.importPath() + "s/selected-history/history"
			firstPage := path + "?limit=1"
			readFirst := func() string {
				w := f.call("GET", firstPage, f.admin, "", nil)
				expect(t, w, 200)
				var first projectmap.Page[projectmap.ImportHistorySummary]
				decode(t, w, &first)
				if len(first.Items) != 1 || first.Items[0].Revision != 3 || !first.HasMore || first.Cursor == "" {
					t.Fatal(first)
				}
				return firstPage + "&cursor=" + url.QueryEscape(first.Cursor)
			}
			continuation := readFirst()

			// The source pointer and its newest history row remain intact.
			// This fixture simulates retained storage loss, not a normal write.
			if result, err := f.store.DB().ExecContext(t.Context(), `DELETE FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=?`, f.project, doc.Source.Key, missing); err != nil {
				t.Fatal(err)
			} else if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatal(n, err)
			}
			before := f.importState()
			expectUnavailable := func(p string) {
				w := f.call("GET", p, f.admin, "", nil)
				if w.Code != 503 || !strings.Contains(w.Body.String(), `"code":"storage_unavailable"`) {
					t.Errorf("gapped history at %s: %d %s", p, w.Code, w.Body.String())
				}
			}
			// The default page reaches both kinds of gap. The one-item page
			// validates only revision 3 and its single lookahead, revision 2.
			expectUnavailable(path)
			if missing == 1 {
				expectUnavailable(readFirst())
			} else {
				expectUnavailable(firstPage)
			}
			expectUnavailable(continuation)
			// An explicit retained revision remains usable and a missing
			// explicit revision retains its ordinary scoped 404.
			expect(t, f.call("GET", path+"/3", f.admin, "", nil), 200)
			expect(t, f.call("GET", fmt.Sprintf("%s/%d", path, missing), f.admin, "", nil), 404)
			if !reflect.DeepEqual(before, f.importState()) {
				t.Fatal("history reads changed durable state")
			}
		})
	}
}

func TestMapImportStoredNullRecordReturnsSafeUnavailableWithoutWrites(t *testing.T) {
	for _, mode := range []string{"current_pointer_mismatch", "oversized_current", "oversized_historical"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			first := f.previewImport(importDocument())
			f.applyImport(first, "import-original")
			next := first.Document
			next.Source.Snapshot = "snapshot-two"
			f.applyImport(f.previewImport(next), "import-next-source")
			if err := f.validate(); err != nil {
				t.Fatal("valid retained fixture", err)
			}
			latest := f.importRecord(0)
			if latest.Revision != 2 {
				t.Fatal("fixture needs independently retained older revision")
			}
			path := f.importPath() + "s/selected-history"
			goodPath := path + "/history/1"
			if mode == "current_pointer_mismatch" {
				latest.Document.Source.Snapshot = "pointer-does-not-match-history"
				raw, err := json.Marshal(latest)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_sources SET record_json=? WHERE project_id=? AND source_key=?`, string(raw), f.project, latest.SourceKey); err != nil {
					t.Fatal(err)
				}
				goodPath = path + "/history/2"
			} else {
				damaged := latest
				revision := int64(2)
				if mode == "oversized_historical" {
					damaged = f.importRecord(1)
					revision = 1
					path += "/history/1"
					goodPath = f.importPath() + "s/selected-history"
				}
				// Valid JSON and fewer than the byte-limit number of Unicode
				// characters: SQLite must apply its BLOB byte admission bound.
				damaged.Document.Source.Scope = strings.Repeat("界", projectmap.MaxImportRecordBytes/3)
				raw, err := json.Marshal(damaged)
				if err != nil || len(raw) <= projectmap.MaxImportRecordBytes || utf8.RuneCount(raw) >= projectmap.MaxImportRecordBytes {
					t.Fatal("fixture must distinguish byte/character bounds", err)
				}
				if _, err = f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_history SET record_json=? WHERE project_id=? AND source_key=? AND revision=?`, string(raw), f.project, latest.SourceKey, revision); err != nil {
					t.Fatal(err)
				}
				if mode == "oversized_current" {
					if _, err = f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_sources SET record_json=? WHERE project_id=? AND source_key=?`, string(raw), f.project, latest.SourceKey); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := f.importState()
			w := f.call("GET", path, f.admin, "", nil)
			want := fmt.Sprintf("{\"error\":{\"code\":\"storage_unavailable\",\"message\":\"Stored project-map state is unavailable.\"},\"request_id\":%q}\n", w.Header().Get("X-Request-ID"))
			if w.Code != 503 || w.Header().Get("X-Request-ID") == "" || w.Body.String() != want {
				t.Errorf("stored corruption lost safe domain classification: status%d body%s", w.Code, w.Body.String())
			}
			var failure *core.Error
			if err := f.validate(); !errors.As(err, &failure) || failure.Code != "storage_unavailable" || failure.Status != 503 {
				t.Errorf("snapshot corruption lost domain classification: %v", err)
			}
			expect(t, f.call("GET", goodPath, f.admin, "", nil), 200)
			expect(t, f.call("GET", f.importPath()+"s/selected-history/history/99", f.admin, "", nil), 404)
			expect(t, f.call("GET", f.importPath()+"s/unknown-source", f.admin, "", nil), 404)
			if !reflect.DeepEqual(before, f.importState()) {
				t.Fatal("failed reads/snapshot validation changed retained rows, receipts or events")
			}
		})
	}
}

func TestMapImportOversizedCapturedEntryHistoryReturnsSafeUnavailableWithoutWrites(t *testing.T) {
	f := setup(t)
	f.applyImport(f.previewImport(importDocument()), "import-captured-entry")
	imported := f.importRecord(0)
	id := imported.Mappings[0].EntryID
	original := f.read(id)
	next := imported.Document.Entries[0].Entry
	next.Description = "Current editable map content stays available."
	expect(t, f.replace(id, "manual-entry-update", 1, next), 200)
	// Only the captured old entry is oversized; current map/import reads are
	// still valid. Full inspection must classify its bounded NULL projection.
	original.Description = strings.Repeat("界", 32000)
	raw, err := json.Marshal(original)
	if err != nil || len(raw) <= 96000 || utf8.RuneCount(raw) >= 64<<10 {
		t.Fatal("fixture must distinguish byte/character bounds", err)
	}
	if _, err = f.store.DB().ExecContext(t.Context(), `UPDATE project_map_entry_history SET state_json=? WHERE project_id=? AND entry_id=? AND revision=1`, string(raw), f.project, id); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	var failure *core.Error
	if err := f.validate(); !errors.As(err, &failure) || failure.Code != "storage_unavailable" || failure.Status != 503 {
		t.Errorf("captured entry snapshot lost domain classification: %v", err)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	err = projectmap.ValidateImportSnapshotForTest(t.Context(), tx)
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if !errors.As(err, &failure) || failure.Code != "storage_unavailable" || failure.Status != 503 {
		t.Errorf("direct import snapshot check did not classify captured projection: %v", err)
	}
	w := f.call("GET", f.base()+"/"+id+"/history/1", f.reader, "", nil)
	want := fmt.Sprintf("{\"error\":{\"code\":\"storage_unavailable\",\"message\":\"Stored project-map state is unavailable.\"},\"request_id\":%q}\n", w.Header().Get("X-Request-ID"))
	if w.Code != 503 || w.Body.String() != want {
		t.Errorf("captured entry read lost safe response: status%d body%s", w.Code, w.Body.String())
	}
	expect(t, f.call("GET", f.base()+"/"+id, f.reader, "", nil), 200)
	expect(t, f.call("GET", f.importPath()+"s/selected-history", f.admin, "", nil), 200)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("inspection/read changed retained entry/import rows, receipts or events")
	}
}

func TestMapImportSnapshotRequiresActorOnlyForWrittenRevisions(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "actor-first")
	id := f.importRecord(1).Mappings[0].EntryID
	next := doc.Entries[0].Entry
	next.Description = "Manual edit by the project writer."
	expect(t, f.call("PUT", f.base()+"/"+id, f.token, "actor-manual", map[string]any{"expected_revision": 1, "entry": next}), 200)
	doc.Source.Snapshot = "actor-provenance"
	doc.Entries[0].ExpectedRevision = 2
	doc.Entries[0].Entry = next
	if receipt := f.applyImport(f.previewImport(doc), "actor-provenance"); receipt.Updated != 0 || receipt.Unchanged != 1 {
		t.Fatalf("expected provenance-only import: %+v", receipt)
	}
	doc.Source.Snapshot = "actor-update"
	doc.Entries[0].Entry.Description = "Later change written by the import."
	if receipt := f.applyImport(f.previewImport(doc), "actor-update"); receipt.Updated != 1 {
		t.Fatalf("expected import-written replacement: %+v", receipt)
	}
	if err := f.validate(); err != nil {
		t.Fatalf("provenance-only import should preserve a different entry author: %v", err)
	}
	// Replay the legitimate v4 history through the migration as well as
	// snapshot validation. The manual actor on the provenance-only capture
	// must not prevent reconstructing its approval.
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_approval_history; DROP TABLE project_map_import_membership; DROP TABLE project_map_import_approvals; UPDATE metadata SET value='4' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatalf("legitimate provenance and guarded update failed to migrate: %v", err)
	}
	if err := f.validate(); err != nil {
		t.Fatalf("migrated provenance and guarded update failed snapshot validation: %v", err)
	}
	var writer string
	if err := f.store.DB().QueryRow(`SELECT actor_id FROM project_map_entry_history WHERE entry_id=? AND revision=2`, id).Scan(&writer); err != nil {
		t.Fatal(err)
	}
	for _, revision := range []int{1, 3} {
		var original string
		if err := f.store.DB().QueryRow(`SELECT actor_id FROM project_map_entry_history WHERE entry_id=? AND revision=?`, id, revision).Scan(&original); err != nil || original == writer {
			t.Fatalf("fixture missing distinct author on revision %d: %v", revision, err)
		}
		if _, err := f.store.DB().Exec(`UPDATE project_map_entry_history SET actor_id=? WHERE entry_id=? AND revision=?`, writer, id, revision); err != nil {
			t.Fatal(err)
		}
		var failure *core.Error
		if err := f.validate(); !errors.As(err, &failure) || failure.Code != "storage_unavailable" {
			t.Errorf("inconsistent import attribution on revision %d: %v", revision, err)
		}
		if _, err := f.store.DB().Exec(`UPDATE project_map_entry_history SET actor_id=? WHERE entry_id=? AND revision=?`, original, id, revision); err != nil {
			t.Fatal(err)
		}
	}
}
