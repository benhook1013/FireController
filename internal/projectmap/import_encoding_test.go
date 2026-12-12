package projectmap_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/projectmap"
)

func setupImportEncoding(t *testing.T, encoding string) *fixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "firecontroller.sqlite")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath // Keep a Windows drive letter in the path.
	}
	u := url.URL{Scheme: "file", Path: uriPath}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	_, initErr := db.ExecContext(t.Context(), "PRAGMA encoding='"+encoding+"'; CREATE TABLE fixture_encoding(x); DROP TABLE fixture_encoding")
	if closeErr := db.Close(); initErr != nil || closeErr != nil {
		t.Fatalf("initialize fixture encoding: %v, %v", initErr, closeErr)
	}
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := jobs.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, dir: dir, store: store, admin: strings.TrimSpace(string(token))}
	f.mount()
	f.project = f.newProject("one")
	w := f.call(http.MethodPost, "/api/v1/projects/"+f.project+"/workers", f.admin, "worker", map[string]string{"name": "worker"})
	expect(t, w, http.StatusOK)
	var worker struct {
		ID string `json:"id"`
	}
	decode(t, w, &worker)
	f.worker = worker.ID
	return f
}

func largeMapImportDocument(t *testing.T, entryCount int) projectmap.ImportDocument {
	t.Helper()
	doc := importDocument()
	template := doc.Entries[0]
	template.Entry.Title = "Selected track"
	doc.Entries = nil
	for i := 0; i < entryCount; i++ {
		item := template
		item.SourceKey = fmt.Sprintf("track-%02d", i)
		doc.Entries = append(doc.Entries, item)
	}
	data, err := json.Marshal(projectmap.ImportApplyRequest{Document: doc, PreviewSHA256: strings.Repeat("0", 64)})
	if err != nil {
		t.Fatal(err)
	}
	perEntry := (projectmap.MaxImportBytes - 256 - len(data)) / len(doc.Entries)
	description := strings.Repeat("x", min(perEntry, 8<<10))
	for i := range doc.Entries {
		doc.Entries[i].Entry.Description = description
		if extra := perEntry - len(description); extra > 0 {
			doc.Entries[i].Entry.Where = strings.Repeat("x", extra)
		}
	}
	return doc
}

func checkLargeMapImportEncoding(t *testing.T, f *fixture, doc projectmap.ImportDocument, encoding string) string {
	t.Helper()
	var storedEncoding, raw string
	var storedBytes int
	err := f.store.DB().QueryRow(`SELECT (SELECT encoding FROM pragma_encoding),record_json,length(CAST(record_json AS BLOB))
	FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=1`, f.project, doc.Source.Key).Scan(&storedEncoding, &raw, &storedBytes)
	if err != nil || storedEncoding != encoding || len(raw) <= projectmap.MaxImportRecordBytes/2 || len(raw) > projectmap.MaxImportRecordBytes ||
		(storedBytes > projectmap.MaxImportRecordBytes) != (encoding != "UTF-8") {
		t.Fatalf("fixture encoding %s Go bytes %d stored bytes %d: %v", storedEncoding, len(raw), storedBytes, err)
	}
	return raw
}

func TestMapImportRetainedEncodingRoundTrip(t *testing.T) {
	for _, encoding := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			f := setupImportEncoding(t, encoding)
			doc := largeMapImportDocument(t, 32)
			receipt := f.applyImport(f.previewImport(doc), "first-large-import")
			if receipt.Revision != 1 || receipt.Created != len(doc.Entries) {
				t.Fatal(receipt)
			}

			raw := checkLargeMapImportEncoding(t, f, doc, encoding)
			before, err := json.Marshal(f.importRecord(1))
			if err != nil || string(before) != raw {
				t.Fatal("public read changed the retained record", err)
			}
			convertImportToLegacyIdentityLayout(t, f.store, "4")
			if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal("v4 retained record rejected during migration", err)
			}
			history := f.call("GET", f.importPath()+"s/"+doc.Source.Key+"/history", f.admin, "", nil)
			expect(t, history, http.StatusOK)
			var page projectmap.Page[projectmap.ImportHistorySummary]
			decode(t, history, &page)
			if page.HasMore || len(page.Items) != 1 || page.Items[0].Revision != 1 {
				t.Fatal("retained history did not round-trip", page)
			}
			after, err := json.Marshal(f.importRecord(1))
			if err != nil || string(after) != raw {
				t.Fatal("migration changed the retained record", err)
			}
			if err := f.validate(); err != nil {
				t.Fatal("snapshot validation did not preserve retained proof", err)
			}
		})
	}
}

func TestMapImportReusesLargeCurrentUTF16Record(t *testing.T) {
	for _, encoding := range []string{"UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			f := setupImportEncoding(t, encoding)
			// Keep the retained body above the UTF-16 storage boundary without
			// multiplying the per-entry recapture work under the race detector.
			const entryCount = 16
			doc := largeMapImportDocument(t, entryCount)
			receipt := f.applyImport(f.previewImport(doc), "first-current-utf16")
			if receipt.Revision != 1 || receipt.Created != len(doc.Entries) {
				t.Fatal(receipt)
			}
			checkLargeMapImportEncoding(t, f, doc, encoding)
			original := f.importRecord(1)
			if len(original.Mappings) != entryCount {
				t.Fatal("fixture must retain all original mappings")
			}

			doc.Source.Snapshot = "snapshot-two"
			preview := f.previewImport(doc)
			if !preview.Ready || preview.Conflicts != 0 || len(preview.Plan) != len(original.Mappings) {
				t.Fatalf("existing UTF-16 source did not preview cleanly: ready=%t conflicts=%d plan=%d", preview.Ready, preview.Conflicts, len(preview.Plan))
			}
			for i, mapping := range original.Mappings {
				item := preview.Plan[i]
				if item.Action != "unchanged" || item.SourceKey != mapping.SourceKey || item.EntryID != mapping.EntryID || item.CurrentRevision != mapping.EntryRevision {
					t.Fatalf("preview changed mapping %d: %+v, original %+v", i, item, mapping)
				}
			}
			receipt = f.applyImport(preview, "second-current-utf16")
			if receipt.Revision != 2 || receipt.Created != 0 || receipt.Updated != 0 || receipt.Unchanged != len(original.Mappings) {
				t.Fatal(receipt)
			}

			want := slices.Clone(original.Mappings)
			for i := range want {
				want[i].SourceRevision = 2
			}
			retained := f.importRecord(2)
			if retained.Document.Source.Snapshot != doc.Source.Snapshot || !reflect.DeepEqual(retained.Mappings, want) {
				t.Fatal("second import did not retain all entry identities and revisions")
			}
			if !reflect.DeepEqual(f.importRecord(1), original) {
				t.Fatal("second import changed the original UTF-16 capture")
			}
		})
	}
}

func TestMapImportRecapturesEditedEntryInUTF16(t *testing.T) {
	for _, encoding := range []string{"UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			f := setupImportEncoding(t, encoding)
			f.token = f.grant("utf16-editor", "read", "write")
			doc := importDocument()
			f.applyImport(f.previewImport(doc), "utf16-edit-initial")
			mapped := f.importRecord(1).Mappings[0]
			edited := doc.Entries[0].Entry
			edited.Title = "UTF-16 editorial update"
			expect(t, f.replace(mapped.EntryID, "utf16-edit", 1, edited), http.StatusOK)
			doc.Entries[0].ExpectedRevision, doc.Entries[0].Entry = 2, edited
			doc.Source.Snapshot = "utf16-edit-first-capture"
			capture := f.previewImport(doc)
			if !capture.Ready || len(capture.Plan) != 1 || capture.Plan[0].Action != "unchanged" {
				t.Fatalf("edited entry did not qualify for capture: %+v", capture.Plan)
			}
			if receipt := f.applyImport(capture, "utf16-edit-capture"); receipt.Revision != 2 || receipt.Unchanged != 1 {
				t.Fatal(receipt)
			}
			var storedBytes int
			var firstSourceRevision int64
			if err := f.store.DB().QueryRowContext(t.Context(), `SELECT octet_length(entry_id),source_revision
 FROM project_map_import_first_captures WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=2`,
				f.project, doc.Source.Key, mapped.SourceKey).Scan(&storedBytes, &firstSourceRevision); err != nil || storedBytes != 84 || firstSourceRevision != 2 {
				t.Fatalf("edited UTF-16 capture witness: bytes=%d sourceRevision=%d err=%v", storedBytes, firstSourceRevision, err)
			}
			doc.Source.Snapshot = "utf16-edit-recapture-preview"
			again := f.previewImport(doc)
			if !again.Ready || len(again.Plan) != 1 || again.Plan[0].Action != "unchanged" ||
				again.Plan[0].EntryID != mapped.EntryID || again.Plan[0].CurrentRevision != 2 {
				t.Fatalf("retained edited entry did not preview unchanged: %+v", again.Plan)
			}
			if receipt := f.applyImport(again, "utf16-edit-recapture"); receipt.Revision != 3 || receipt.Created != 0 || receipt.Updated != 0 || receipt.Unchanged != 1 {
				t.Fatal(receipt)
			}
			if err := f.store.DB().QueryRowContext(t.Context(), `SELECT source_revision
 FROM project_map_import_first_captures WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=2`,
				f.project, doc.Source.Key, mapped.SourceKey).Scan(&firstSourceRevision); err != nil || firstSourceRevision != 2 {
				t.Fatalf("recapture changed the original witness: sourceRevision=%d err=%v", firstSourceRevision, err)
			}
		})
	}
}

func TestMapImportMembershipMalformedIDIsNotAnAbsentBinding(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "import-with-membership")
	bound := f.importRecord(1).Mappings[0]
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_membership SET entry_id=? WHERE project_id=? AND source_key=? AND item_key=?`,
		bound.EntryID+"0", f.project, doc.Source.Key, doc.Entries[0].SourceKey); err != nil {
		t.Fatal(err)
	}
	doc.Source.Snapshot = "second"
	before := f.importState()
	got := f.call(http.MethodPost, f.importPath()+"/preview", f.admin, "", doc)
	expect(t, got, http.StatusServiceUnavailable)
	if !strings.Contains(got.Body.String(), `"code":"storage_unavailable"`) || !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("discarded malformed binding or changed retained data", got.Body.String())
	}
}
