package projectmap_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestMapImportRawPreviewAcceptsOriginal(t *testing.T) {
	f := setup(t)
	original, err := json.Marshal(importDocument())
	if err != nil {
		t.Fatal(err)
	}
	expect(t, f.raw("POST", f.importPath()+"/preview", f.admin, "", original), http.StatusOK)
}

func TestMapImportStrictInputAuthorityAndNormalizedWireBounds(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	original, _ := json.Marshal(doc)
	before := f.importState()
	changes := map[string]string{
		"duplicate":                 strings.TrimSuffix(string(original), "}") + `,"version":1}`,
		"unknown":                   strings.TrimSuffix(string(original), "}") + `,"extra":true}`,
		"case_alias":                strings.Replace(string(original), `"version":`, `"Version":`, 1),
		"inference_null":            strings.Replace(string(original), `"inferred":true`, `"inferred":null`, 1),
		"provenance_unknown":        strings.Replace(string(original), `"inferred":true`, `"inferred":true,"extra":true`, 1),
		"inference_missing":         strings.Replace(string(original), `"inferred":true,`, "", 1),
		"confidence_null":           strings.Replace(string(original), `"confidence":"medium"`, `"confidence":null`, 1),
		"expected_revision_null":    strings.Replace(string(original), `"expected_revision":0`, `"expected_revision":null`, 1),
		"expected_revision_missing": strings.Replace(string(original), `"expected_revision":0,`, "", 1),
		"missing_snapshot":          strings.Replace(string(original), `"snapshot":"snapshot-one",`, "", 1),
		"null_scope":                strings.Replace(string(original), `"scope":"Two deliberately selected sources"`, `"scope":null`, 1),
		"lone_unicode":              strings.Replace(string(original), `Private inferred proposal`, `\ud800`, 1),
	}
	for name, raw := range changes {
		t.Run(name, func(t *testing.T) {
			if raw == string(original) {
				t.Fatal("mutation did not change the input")
			}
			expect(t, f.raw("POST", f.importPath()+"/preview", f.admin, "", []byte(raw)), http.StatusBadRequest)
		})
	}
	for name, change := range map[string]func(*projectmap.ImportDocument){
		"entry_exceeds_encoded_bound": func(d *projectmap.ImportDocument) {
			d.Entries[0].Entry.Description = strings.Repeat("<", 8192)
			d.Entries[0].Entry.Where = strings.Repeat("<", 4096)
		},
		"blank_snapshot":      func(d *projectmap.ImportDocument) { d.Source.Snapshot = " \t " },
		"blank_scope":         func(d *projectmap.ImportDocument) { d.Source.Scope = "\n " },
		"unknown_source_kind": func(d *projectmap.ImportDocument) { d.Source.Kind = "provider" },
		"source_key":          func(d *projectmap.ImportDocument) { d.Source.Key = "unicode-雪" },
		"item_key":            func(d *projectmap.ImportDocument) { d.Entries[0].SourceKey = "bad/key" },
		"confidence":          func(d *projectmap.ImportDocument) { d.Entries[0].Provenance.Confidence = "certain" },
		"uncertainty_size":    func(d *projectmap.ImportDocument) { d.Entries[0].Provenance.Uncertainty = strings.Repeat("a", 4097) },
		"unsafe_reference": func(d *projectmap.ImportDocument) {
			d.Entries[0].Provenance.References = []string{"file:///private/source"}
		},
		"credential_reference": func(d *projectmap.ImportDocument) {
			d.Entries[0].Provenance.References = []string{"https://user:secret@example.invalid/"}
		},
		"reference_count": func(d *projectmap.ImportDocument) {
			d.Entries[0].Provenance.References = make([]string, 21)
			for n := range d.Entries[0].Provenance.References {
				d.Entries[0].Provenance.References[n] = fmt.Sprintf("https://example.com/reference/%d", n)
			}
		},
		"duplicate_item": func(d *projectmap.ImportDocument) { d.Entries = append(d.Entries, d.Entries[0]) },
		"utc_lower_year": func(d *projectmap.ImportDocument) { d.Source.CollectedAt = "0001-01-01T00:30:00+01:00" },
		"utc_upper_year": func(d *projectmap.ImportDocument) { d.Source.CollectedAt = "9999-12-31T23:30:00-01:00" },
	} {
		t.Run(name, func(t *testing.T) {
			d := importDocument()
			change(&d)
			expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", d), 400)
			if name == "reference_count" {
				d.Entries[0].Provenance.References = d.Entries[0].Provenance.References[:20]
				expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", d), 200)
			}
		})
	}
	for _, token := range []string{"", f.reader, f.token} {
		status := 403
		if token == "" {
			status = 401
		}
		expect(t, f.call("POST", f.importPath()+"/preview", token, "", doc), status)
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("invalid previews or unauthorized inputs changed state")
	}
	// Defaults preserve explicitly recorded inference, while absent confidence
	// and absent/null references remain safe unknown/empty provenance.
	defaultRaw := strings.Replace(string(original), `"confidence":"medium",`, "", 1)
	defaultRaw = strings.Replace(defaultRaw, `"references":["https://example.invalid/source#section"]`, `"references":null`, 1)
	normalized, err := projectmap.DecodeImportDocument([]byte(defaultRaw))
	if err != nil || normalized.Entries[0].Provenance.Confidence != "unknown" || normalized.Entries[0].Provenance.References == nil || !normalized.Entries[0].Provenance.Inferred {
		t.Fatal("safe defaults", err)
	}
	// Both the raw preview and its canonical document fit. Only adding
	// the future apply envelope makes the canonical request oversized.
	large, err := projectmap.NormalizeImportDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	item := large.Entries[0]
	large.Entries = nil
	for n := 0; n < 11; n++ {
		item.SourceKey = fmt.Sprintf("item-%d", n)
		item.Provenance.Uncertainty = strings.Repeat("<", 4096)
		if n == 10 {
			item.Provenance.Uncertainty = ""
		}
		large.Entries = append(large.Entries, item)
	}
	marshal := func(v any) []byte {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	last := &large.Entries[10].Provenance
	remaining := projectmap.MaxImportBytes - len(marshal(large))
	if remaining < 128 || remaining > 6*4096 {
		t.Fatalf("invalid padding budget: %d bytes", remaining)
	}
	last.Uncertainty = strings.Repeat("<", remaining/6) + strings.Repeat("x", remaining%6)
	canonical := marshal(large)
	raw := []byte(strings.ReplaceAll(string(canonical), "\\u003c", "<"))
	envelope := marshal(projectmap.ImportApplyRequest{Document: large, PreviewSHA256: strings.Repeat("0", sha256.Size*2)})
	if len(raw) > projectmap.MaxImportBytes || len(canonical) != projectmap.MaxImportBytes || len(envelope) <= projectmap.MaxImportBytes {
		t.Fatalf("invalid boundary fixture: raw=%d canonical=%d envelope=%d", len(raw), len(canonical), len(envelope))
	}
	expect(t, f.raw("POST", f.importPath()+"/preview", f.admin, "", raw), 400)
	last.Uncertainty = last.Uncertainty[:len(last.Uncertainty)-32]
	preview := f.previewImport(large)
	if !preview.Ready {
		t.Fatal("nearby valid input rejected")
	}
	if r := f.applyImport(preview, "nearby-valid"); r.Created != len(large.Entries) {
		t.Fatal(r)
	}
}
func TestMapImportHashBindsActualWorkerAndPrincipal(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	preview := f.previewImport(doc)
	// Create another legitimate identity in each changed scope, so this tests
	// the preview binding instead of merely failing a missing/foreign header.
	w := f.call("POST", "/api/v1/projects/"+f.project+"/workers", f.admin, "other-worker", map[string]string{"name": "other"})
	expect(t, w, 200)
	var otherWorker struct {
		ID string `json:"id"`
	}
	decode(t, w, &otherWorker)
	request := projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256}
	assertPreviewMismatch := func(w *httptest.ResponseRecorder) {
		t.Helper()
		expect(t, w, http.StatusConflict)
		var failure struct {
			Error core.Error `json:"error"`
		}
		decode(t, w, &failure)
		if failure.Error.Code != "import_preview_mismatch" {
			t.Fatalf("refusal happened outside the preview binding: %+v", failure.Error)
		}
	}
	oldWorker := f.worker
	f.worker = otherWorker.ID
	assertPreviewMismatch(f.call("POST", f.importPath(), f.admin, "changed-worker", request))
	f.worker = oldWorker
	sum := sha256.Sum256([]byte(f.token))
	if _, err := f.store.DB().Exec(`UPDATE credentials SET is_admin=1 WHERE token_sha256=?`, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	assertPreviewMismatch(f.call("POST", f.importPath(), f.token, "changed-principal", request))
	// This case changes the destination (project and bound worker) together.
	// TestImportFingerprintIsolatesProjectAndInstance varies only project.
	f.worker = ""
	w = f.call("POST", "/api/v1/projects/"+f.other+"/workers", f.admin, "other-project-worker", map[string]string{"name": "other"})
	expect(t, w, 200)
	decode(t, w, &otherWorker)
	f.worker = otherWorker.ID
	assertPreviewMismatch(f.call("POST", "/api/v1/projects/"+f.other+"/map/import", f.admin, "changed-destination", request))
	f.worker = oldWorker
	// Even an explicitly write-enabled cookie cannot use administrator import.
	const selector = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	login := "/api/v1/projects/" + f.project + "/browser-session"
	w = f.call("POST", login, f.admin, "", map[string]any{"session_id": selector, "allow_writes": true})
	expect(t, w, 200)
	var connected struct {
		AllowWrites bool `json:"allow_writes"`
	}
	decode(t, w, &connected)
	if !connected.AllowWrites {
		t.Fatal("administrator cookie must have a write allowance for this refusal proof")
	}
	raw, _ := json.Marshal(doc)
	r := httptest.NewRequest("POST", f.importPath()+"/preview", strings.NewReader(string(raw)))
	r.Header.Set("X-FC-Browser-Session", selector)
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	r.Header.Set("X-FC-Worker", f.worker)
	r.Header.Set("Origin", "http://"+r.Host)
	for _, c := range w.Result().Cookies() {
		r.AddCookie(c)
	}
	out := httptest.NewRecorder()
	f.mux.ServeHTTP(out, r)
	expect(t, out, http.StatusForbidden)
	var failure struct {
		Error core.Error `json:"error"`
	}
	decode(t, out, &failure)
	if failure.Error.Code != "forbidden" || failure.Error.Message != "The browser session does not permit this operation." {
		t.Fatalf("unexpected refusal boundary: %+v", failure.Error)
	}

}
func TestMapImportHTTPPreviewHashBindsInstanceAlone(t *testing.T) {
	f := setup(t)
	prior := f.previewImport(importDocument())
	if !prior.Ready || prior.PreviewSHA256 == "" {
		t.Fatal("fixture should yield an applicable preview")
	}
	// Change only the identity of this synthetic instance, preserving its
	// project, principal, worker and unapplied source. Reopen the HTTP server.
	instance := core.NewID("instance")
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE metadata SET value=? WHERE key='instance_id'`, instance); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if store.InstanceID() != instance {
		t.Fatal("test server did not load the new instance identity")
	}
	f.store = store
	f.mount()
	request := projectmap.ImportApplyRequest{Document: prior.Document, PreviewSHA256: prior.PreviewSHA256}
	rejected := f.call("POST", f.importPath(), f.admin, "other-instance-preview", request)
	expect(t, rejected, http.StatusConflict)
	if !strings.Contains(rejected.Body.String(), `"code":"import_preview_mismatch"`) {
		t.Fatal(rejected.Body.String())
	}
	current := f.previewImport(prior.Document)
	if receipt := f.applyImport(current, "matching-instance-preview"); receipt.Revision != 1 || receipt.Created != 1 {
		t.Fatal(receipt)
	}
}

func TestMapImportMigratesActualVersionOneWithoutChangingExistingMap(t *testing.T) {
	f := setupWithMapSchema(t, func(ctx context.Context, s *core.Store) error {
		return s.EnsureSchema(ctx, "project_map", preSectionMigrations[:1]...)
	})
	created := f.create("before-upgrade", workstream())
	before := f.read(created.ID)
	if err := f.validate(); err != nil {
		t.Fatal("v1 snapshot invalid", err)
	}
	if err := projectmap.EnsureSchema(context.Background(), f.store); err != nil {
		t.Fatal(err)
	}
	var version string
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&version); err != nil || version != "12" {
		t.Fatal("migration version", version, err)
	}
	if !reflect.DeepEqual(before, f.read(created.ID)) {
		t.Fatal("v1 migration changed map data")
	}
	receipt := f.create("before-upgrade", workstream())
	if receipt != created {
		t.Fatal("migration lost old receipt")
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	f.applyImport(f.previewImport(importDocument()), "after-upgrade")
	if err := f.validate(); err != nil {
		t.Fatal("new v2 source invalid", err)
	}
}

func TestMapImportConcurrentNewKeysCreateOnlyOneSourceMapping(t *testing.T) {
	synctest.Test(t, testMapImportConcurrentNewKeysCreateOnlyOneSourceMapping)
}

func testMapImportConcurrentNewKeysCreateOnlyOneSourceMapping(t *testing.T) {
	f := setup(t)
	preview := f.previewImport(importDocument())
	held, release := make(chan struct{}), make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- f.store.BackgroundWrite(t.Context(), func(ctx context.Context, _ *sql.Tx) error {
			close(held)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-held:
	case err := <-holderDone:
		t.Fatalf("could not hold write admission: %v", err)
	}
	var wait sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 2)
	for n := 0; n < 2; n++ {
		wait.Add(1)
		go func(n int) {
			defer wait.Done()
			results <- f.call("POST", f.importPath(), f.admin, fmt.Sprintf("concurrent-import-%d", n), projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256})
		}(n)
	}
	// Neither request can commit while the fixture owns admission. Wait
	// until both requests are blocked before releasing their shared writer.
	synctest.Wait()
	if len(results) != 0 {
		close(release)
		t.Fatal("an import returned while the writer was held")
	}
	close(release)
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}
	wait.Wait()
	close(results)
	created := 0
	unchanged := 0
	for result := range results {
		expect(t, result, 200)
		var receipt projectmap.ImportReceipt
		decode(t, result, &receipt)
		created += receipt.Created
		unchanged += receipt.Unchanged
		if receipt.Revision != 1 {
			t.Fatal(receipt)
		}
	}
	if created != 1 || unchanged != 1 {
		t.Fatal("concurrent imports duplicated mapped entry")
	}
	var entries, mappings, matching int
	if err := f.store.DB().QueryRow(`SELECT
		(SELECT count(*) FROM project_map_entries WHERE project_id=?1),
		(SELECT count(*) FROM project_map_import_items WHERE project_id=?1),
		(SELECT count(*) FROM project_map_import_items i JOIN project_map_entries e
		 ON e.project_id=i.project_id AND e.id=i.entry_id WHERE i.project_id=?1)`, f.project).Scan(&entries, &mappings, &matching); err != nil || entries != 1 || mappings != 1 || matching != 1 {
		t.Fatalf("wanted one physical entry and its mapping: entries=%d mappings=%d matching=%d err=%v", entries, mappings, matching, err)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMapImportPreviewBindsSourceRevisionAndKeepsOriginalReplay(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	doc.Entries[0].Entry.Position = 17
	first := f.previewImport(doc)
	if first.Document.Entries[0].Entry.Position != 17 {
		t.Fatal("preview lost position")
	}
	receipt := f.applyImport(first, "original-positioned-import")
	record := f.importRecord(0)
	if receipt.Revision != 1 || f.read(record.Mappings[0].EntryID).Position != 17 {
		t.Fatal("apply lost position", receipt)
	}

	olderDoc := importDocument()
	olderDoc.Source.Snapshot = "older preview"
	olderDoc.Entries[0].Entry.Position = 17
	newerDoc := importDocument()
	newerDoc.Source.Snapshot = "newer provenance"
	newerDoc.Entries[0].Entry.Position = 17
	older := f.previewImport(olderDoc)
	newer := f.previewImport(newerDoc)
	if next := f.applyImport(newer, "newer-provenance"); next.Revision != 2 || next.Created != 0 || next.Updated != 0 {
		t.Fatal("provenance-only refresh changed map content", next)
	}
	rejected := f.call("POST", f.importPath(), f.admin, "stale-source-preview", projectmap.ImportApplyRequest{Document: older.Document, PreviewSHA256: older.PreviewSHA256})
	expect(t, rejected, 409)
	if !strings.Contains(rejected.Body.String(), "import_preview_mismatch") {
		t.Fatal(rejected.Body.String())
	}
	if f.importRecord(0).Document.Source.Snapshot != newerDoc.Source.Snapshot || f.applyImport(first, "original-positioned-import") != receipt {
		t.Fatal("stale preview changed history or broke original replay")
	}
}

func TestMapImportReturningDocumentChecksExactPriorRevision(t *testing.T) {
	f := setup(t)
	a := importDocument()
	f.applyImport(f.previewImport(a), "returning-document-a")
	firstRevision := f.previewImport(a)
	b := importDocument()
	b.Source.Snapshot = "intervening ordinary source revision"
	if second := f.applyImport(f.previewImport(b), "returning-document-b"); second.Revision != 2 {
		t.Fatal("intervening source revision did not advance", second)
	}
	prior := f.previewImport(a)
	if third := f.applyImport(prior, "returning-document-a-again"); third.Revision != 3 {
		t.Fatal("returning document did not record a new source revision", third)
	}
	if unchanged := f.applyImport(prior, "returning-document-immediate-prior"); unchanged.Revision != 3 || unchanged.Outcome != "unchanged" {
		t.Fatal("immediately prior matching preview did not converge", unchanged)
	}
	retained := f.importState()
	stale := f.call("POST", f.importPath(), f.admin, "returning-document-stale-prior", projectmap.ImportApplyRequest{
		Document: firstRevision.Document, PreviewSHA256: firstRevision.PreviewSHA256,
	})
	expect(t, stale, http.StatusConflict)
	if !strings.Contains(stale.Body.String(), "import_preview_mismatch") || !reflect.DeepEqual(retained, f.importState()) {
		t.Fatal("an older ordinary preview changed the retained source", stale.Body.String())
	}
}

func TestMapImportPreviewNormalizesOnlyValidOffsets(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	for _, suffix := range []string{"+00:60", "+24:00", "-12:60"} {
		doc.Source.CollectedAt = "2026-10-17T12:00:00" + suffix
		expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusBadRequest)
	}
	doc.Source.CollectedAt = "0001-01-01T00:30:00+01:00"
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusBadRequest)
	doc.Source.CollectedAt = "2026-10-17T12:00:00+01:00"
	valid := f.previewImport(doc)
	doc.Source.CollectedAt = "2026-10-17T11:00:00Z"
	equivalent := f.previewImport(doc)
	if !valid.Ready || valid.Document.Source.CollectedAt != doc.Source.CollectedAt || valid.PreviewSHA256 != equivalent.PreviewSHA256 {
		t.Fatalf("valid offset did not normalize to equivalent approved instant: %+v", valid)
	}
}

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
			second := f.call("GET", continuation, f.admin, "", nil)
			expect(t, second, 200)
			var secondPage projectmap.Page[projectmap.ImportHistorySummary]
			decode(t, second, &secondPage)
			if len(secondPage.Items) != 1 || secondPage.Items[0].Revision != 2 || !secondPage.HasMore || secondPage.Cursor == "" {
				t.Fatal(secondPage)
			}
			belowTwo := firstPage + "&cursor=" + url.QueryEscape(secondPage.Cursor)

			// The source pointer and its newest history row remain intact.
			// This fixture simulates retained storage loss, not a normal write.
			conn, err := f.store.DB().Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`); err != nil {
				conn.Close()
				t.Fatal(err)
			}
			result, deleteErr := conn.ExecContext(t.Context(), `DELETE FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision=?`, f.project, doc.Source.Key, missing)
			_, restoreErr := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`)
			closeErr := conn.Close()
			if deleteErr != nil || restoreErr != nil || closeErr != nil {
				t.Fatal("damage fixture and restore foreign-key enforcement", deleteErr, restoreErr, closeErr)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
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
				expectUnavailable(belowTwo)
			}
			expectUnavailable(continuation)
			// Existing retained revisions remain individually readable, but
			// missing issued revisions differ from unissued revisions.
			expect(t, f.call("GET", path+"/3", f.admin, "", nil), 200)
			expectUnavailable(fmt.Sprintf("%s/%d", path, missing))
			expect(t, f.call("GET", path+"/4", f.admin, "", nil), 404)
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
			if strings.HasPrefix(mode, "oversized") {
				var projectedRevision int64
				if mode == "oversized_historical" {
					projectedRevision = 1
				}
				var revision int64
				var projected, actor, worker, ts sql.NullString
				if err := projectmap.ImportRecordRowForTest(t.Context(), f.store.DB(), f.project, "selected-history", projectedRevision).Scan(&revision, &projected, &actor, &worker, &ts); err != nil || projected.Valid {
					t.Fatalf("import SQL returned an oversized multibyte row: valid=%v err=%v", projected.Valid, err)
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
	doc := importDocument()
	doc.Entries[0].Entry.Description = strings.Repeat("界", 2600)
	f.applyImport(f.previewImport(doc), "import-captured-entry")
	imported := f.importRecord(0)
	id := imported.Mappings[0].EntryID
	original := f.read(id)
	next := imported.Document.Entries[0].Entry
	next.Description = "Current editable map content stays available."
	expect(t, f.replace(id, "manual-entry-update", 1, next), 200)
	// Only the captured old entry is oversized; current map/import reads are
	// still valid. Full inspection must classify its bounded NULL projection.
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	// Pad only the JSON envelope. This retains the real captured document,
	// field bounds and text while separating stored bytes from rune count.
	const limit = (64 << 10) + 2048
	raw = append(raw, strings.Repeat(" ", limit+1-len(raw))...)
	if len(raw) != limit+1 || utf8.RuneCount(raw) >= 64<<10 {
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
	var projected sql.NullString
	var revision int64
	var actor, createdAt string
	if err := projectmap.CapturedEntryRevisionRowForTest(t.Context(), tx, f.project, id, 1).Scan(&revision, &actor, &createdAt, &projected); err != nil || projected.Valid {
		t.Errorf("captured-entry SQL returned an oversized payload: valid=%v err=%v", projected.Valid, err)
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

func TestMapImportRejectsAnOversizedEncodedEntry(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	doc.Entries[0].Entry.Description = strings.Repeat("<", 8<<10)
	doc.Entries[0].Entry.Where = strings.Repeat("<", 4<<10)
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), 400)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("oversized entry changed retained state")
	}
}

func TestMapImportPreviewAndApplyAgreeOnActiveWorker(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	prepared := f.previewImport(doc)
	if !prepared.Ready {
		t.Fatal("active worker should be eligible for the fixture")
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id)
		VALUES(?,?,'2026-01-01T00:00:00Z','fixture-actor')`, f.project, f.worker); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	for _, tc := range []struct {
		path, key string
		body      any
	}{
		{f.importPath() + "/preview", "", prepared.Document},
		{f.importPath(), "retired-first-apply", projectmap.ImportApplyRequest{Document: prepared.Document, PreviewSHA256: prepared.PreviewSHA256}},
	} {
		w := f.call("POST", tc.path, f.admin, tc.key, tc.body)
		expect(t, w, http.StatusConflict)
		if !strings.Contains(w.Body.String(), `"code":"worker_retired"`) {
			t.Fatalf("worker eligibility lost its classification: %s", w.Body)
		}
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("worker retirement refusal changed retained state")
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
	if _, err := f.store.DB().Exec(`DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures; DROP TABLE project_map_import_source_proofs; DROP TABLE project_map_import_approval_history; DROP TABLE project_map_import_membership; DROP TABLE project_map_import_approvals; DROP INDEX project_map_entries_editorial_order; CREATE INDEX project_map_entries_editorial_order ON project_map_entries(project_id,archived,COALESCE(json_extract(state_json,'$.position'),0),id); UPDATE metadata SET value='4' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatalf("legitimate provenance and guarded update failed to migrate: %v", err)
	}
	if err := f.validate(); err != nil {
		t.Fatalf("migrated provenance and guarded update failed snapshot validation: %v", err)
	}
	probe := doc
	probe.Entries = append([]projectmap.ImportItem(nil), doc.Entries...)
	probe.Entries[0].ExpectedRevision = 3
	probe.Source.Snapshot = "next-provenance-only-approval"
	if plan := f.previewImport(probe); !plan.Ready {
		t.Fatal("canonical imported and manual author records should permit the next preview")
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
		expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", probe), http.StatusServiceUnavailable)
		if _, err := f.store.DB().Exec(`UPDATE project_map_entry_history SET actor_id=? WHERE entry_id=? AND revision=?`, original, id, revision); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMapImportLiveReadsAndPlanningRequireCurrentSourceProof(t *testing.T) {
	f := setup(t)
	first := f.previewImport(importDocument())
	f.applyImport(first, "source-proof-original")
	next := first.Document
	next.Source.Snapshot = "snapshot-two"
	prepared := f.previewImport(next)
	path := f.importPath() + "s/" + first.Document.Source.Key
	expect(t, f.call("GET", path, f.admin, "", nil), http.StatusOK)
	if _, err := f.store.DB().ExecContext(t.Context(), `DELETE FROM project_map_import_source_proofs WHERE project_id=? AND source_key=? AND revision=1`, f.project, first.Document.Source.Key); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	for _, tc := range []struct {
		method, path, key string
		body              any
	}{
		{"GET", path, "", nil},
		{"GET", path + "/history/1", "", nil},
		{"GET", path + "/history", "", nil},
		{"POST", f.importPath() + "/preview", "", prepared.Document},
		{"POST", f.importPath(), "source-proof-missing", projectmap.ImportApplyRequest{Document: prepared.Document, PreviewSHA256: prepared.PreviewSHA256}},
	} {
		w := f.call(tc.method, tc.path, f.admin, tc.key, tc.body)
		expect(t, w, http.StatusServiceUnavailable)
		var failure struct {
			Error core.Error `json:"error"`
		}
		decode(t, w, &failure)
		if failure.Error.Code != "storage_unavailable" || !reflect.DeepEqual(before, f.importState()) {
			t.Fatalf("missing proof did not fail safely without writes: %s %s", tc.method, tc.path)
		}
	}
}

func TestMapImportExactReadDoesNotHideLostHistoryWithRetainedProof(t *testing.T) {
	f := setup(t)
	first := f.previewImport(importDocument())
	f.applyImport(first, "exact-proof-original")
	next := first.Document
	next.Source.Snapshot = "exact-proof-second"
	f.applyImport(f.previewImport(next), "exact-proof-newer")
	next.Source.Snapshot = "exact-proof-third"
	f.applyImport(f.previewImport(next), "exact-proof-latest")
	path := f.importPath() + "s/" + first.Document.Source.Key + "/history/"
	expect(t, f.call("GET", path+"2", f.admin, "", nil), http.StatusOK)
	// Leave only the genuine third-revision proof, but lose both later
	// history rows and roll back the apparent current pointer.
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	_, damageErr := conn.ExecContext(t.Context(), `UPDATE project_map_import_sources
		SET revision=1, record_json=(SELECT record_json FROM project_map_import_history h WHERE h.project_id=?1 AND h.source_key=?2 AND revision=1)
		WHERE project_id=?1 AND source_key=?2`, f.project, first.Document.Source.Key)
	var deleted int64
	if damageErr == nil {
		_, damageErr = conn.ExecContext(t.Context(), `DELETE FROM project_map_import_source_proofs WHERE project_id=? AND source_key=? AND revision=2`, f.project, first.Document.Source.Key)
	}
	if damageErr == nil {
		_, damageErr = conn.ExecContext(t.Context(), `UPDATE project_map_import_approvals SET source_revision=1
			WHERE project_id=? AND source_key=? AND source_revision>1`, f.project, first.Document.Source.Key)
	}
	if damageErr == nil {
		_, damageErr = conn.ExecContext(t.Context(), `UPDATE project_map_import_items SET source_revision=1
			WHERE project_id=? AND source_key=? AND source_revision>1`, f.project, first.Document.Source.Key)
	}
	if damageErr == nil {
		_, damageErr = conn.ExecContext(t.Context(), `UPDATE project_map_import_latest_occurrences SET source_revision=1
			WHERE project_id=? AND source_key=? AND source_revision>1`, f.project, first.Document.Source.Key)
	}
	if damageErr == nil {
		// The third-revision proof is the only later witness in this fixture.
		_, damageErr = conn.ExecContext(t.Context(), `DELETE FROM project_map_import_approval_history
			WHERE project_id=? AND source_key=? AND source_revision IN (2,3)`, f.project, first.Document.Source.Key)
	}
	if damageErr == nil {
		result, err := conn.ExecContext(t.Context(), `DELETE FROM project_map_import_history WHERE project_id=? AND source_key=? AND revision IN (2,3)`, f.project, first.Document.Source.Key)
		if err == nil {
			deleted, err = result.RowsAffected()
		}
		damageErr = err
	}
	_, restoreErr := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`)
	closeErr := conn.Close()
	if damageErr != nil || restoreErr != nil || closeErr != nil || deleted != 2 {
		t.Fatal("damage fixture and restore foreign-key enforcement", damageErr, restoreErr, closeErr, deleted)
	}
	assertOnlyLaterImportWitness(t, f.store.DB(), f.project, first.Document.Source.Key, 3, 0)
	expect(t, f.call("GET", strings.TrimSuffix(path, "/history/"), f.admin, "", nil), http.StatusServiceUnavailable)
	expect(t, f.call("GET", path+"1", f.admin, "", nil), http.StatusOK)
	expect(t, f.call("GET", path+"2", f.admin, "", nil), http.StatusServiceUnavailable)
	expect(t, f.call("GET", path+"3", f.admin, "", nil), http.StatusServiceUnavailable)
	expect(t, f.call("GET", path+"4", f.admin, "", nil), http.StatusNotFound)
}

func TestMapImportHistoryRefusesAttributionThatDiffersFromProof(t *testing.T) {
	f := setup(t)
	first := f.previewImport(importDocument())
	f.applyImport(first, "source-proof-attribution")
	next := first.Document
	next.Source.Snapshot = "newest-source-proof-attribution"
	f.applyImport(f.previewImport(next), "source-proof-attribution-latest")
	currentPath := f.importPath() + "s/" + first.Document.Source.Key
	path := currentPath + "/history"
	expect(t, f.call("GET", path, f.admin, "", nil), http.StatusOK)
	matchedRecord := f.importRecord(1)
	matchedRecord.ActorID = "another-valid-actor"
	raw, err := json.Marshal(matchedRecord)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_import_history SET actor_id=?,record_json=?
		WHERE project_id=? AND source_key=? AND revision=1`, matchedRecord.ActorID, string(raw), f.project, first.Document.Source.Key); err != nil {
		t.Fatal(err)
	}
	expect(t, f.call("GET", currentPath, f.admin, "", nil), http.StatusOK)
	for _, suffix := range []string{"", "/1"} {
		w := f.call("GET", path+suffix, f.admin, "", nil)
		expect(t, w, http.StatusServiceUnavailable)
		if strings.Contains(w.Body.String(), "another-valid-actor") {
			t.Fatal("unverified attribution escaped the history response")
		}
	}
}

func TestReturningImportChecksPreviousCaptureAfterManualEdit(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	keep := doc.Entries[0]
	keep.SourceKey = "keep-in-next-revision"
	keep.Entry.Title = "Another source item"
	doc.Entries = append(doc.Entries, keep)
	f.applyImport(f.previewImport(doc), "capture-original")
	original := f.importRecord(1).Mappings[0]
	omitted := doc
	omitted.Source.Snapshot = "capture-omitted"
	keep.ExpectedRevision = 1
	omitted.Entries = []projectmap.ImportItem{keep}
	f.applyImport(f.previewImport(omitted), "capture-omit")
	value := doc.Entries[0].Entry
	value.Description = "Normal later edit"
	expect(t, f.replace(original.EntryID, "edit-after-capture", 1, value), http.StatusOK)
	doc.Source.Snapshot = "capture-return"
	doc.Entries[0].ExpectedRevision = 2
	doc.Entries[0].Entry = value
	doc.Entries[1] = keep
	prepared := f.previewImport(doc)
	if !prepared.Ready {
		t.Fatal("unchanged earlier capture should permit a new preview")
	}
	_, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_entry_history
		SET state_json=json_set(state_json,'$.title','Edited historical fixture') WHERE project_id=? AND entry_id=? AND revision=1`, f.project, original.EntryID)
	if err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "capture-return", projectmap.ImportApplyRequest{Document: prepared.Document, PreviewSHA256: prepared.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("damaged predecessor capture modified import state")
	}
}

func TestStampedMapProofSchemaRefusesMissingTable(t *testing.T) {
	f := setup(t)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("canonical v9 layout:", err)
	}
	if _, err := f.store.DB().Exec("DROP TABLE project_map_import_source_proofs"); err != nil {
		t.Fatal(err)
	}
	err := projectmap.EnsureSchema(t.Context(), f.store)
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "schema_invalid" {
		t.Fatalf("current stamp without proof layout admitted startup: %v", err)
	}
	if _, err := f.store.DB().Exec(projectmap.ImportSourceProofSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("canonical repaired proof schema:", err)
	}
}

func TestStampedMapStartupRequiresEditorialIndexWithIntactProof(t *testing.T) {
	f := setup(t)
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`DROP INDEX project_map_entries_editorial_order`); err != nil {
		t.Fatal(err)
	}
	var failure *core.Error
	if err := projectmap.EnsureSchema(t.Context(), f.store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
		t.Fatalf("v9 startup did not refuse a missing editorial index: %v", err)
	}
}

func TestReturningImportChecksApprovalAtEqualEntryRevision(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	keep := doc.Entries[0]
	keep.SourceKey = "still-present"
	keep.Entry.Title = "Still present"
	doc.Entries = append(doc.Entries, keep)
	f.applyImport(f.previewImport(doc), "equal-capture-original")
	original := f.importRecord(1).Mappings[0]
	omitted := doc
	omitted.Source.Snapshot = "without-first-entry"
	omitted.Entries = []projectmap.ImportItem{keep}
	f.applyImport(f.previewImport(omitted), "equal-capture-omit")
	doc.Source.Snapshot = "return-first-entry"
	prepared := f.previewImport(doc)
	if !prepared.Ready || prepared.Plan[0].Action != "unchanged" {
		t.Fatalf("intact equal-revision capture did not remain unchanged: %+v", prepared.Plan)
	}
	const different = "Different retained title"
	db := f.store.DB()
	if _, err := db.Exec(`UPDATE project_map_entries SET title=?,state_json=json_set(state_json,'$.title',?) WHERE project_id=? AND id=?`, different, different, f.project, original.EntryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE project_map_entry_history SET state_json=json_set(state_json,'$.title',?) WHERE project_id=? AND entry_id=? AND revision=1`, different, f.project, original.EntryID); err != nil {
		t.Fatal(err)
	}
	doc.Entries[0].Entry.Title = different
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "equal-capture-return", projectmap.ImportApplyRequest{Document: prepared.Document, PreviewSHA256: prepared.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("inconsistent approval changed retained state")
	}
}

func TestImportRejectsLenientTimestampForCurrentReceipt(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	doc.Source.CollectedAt = "2026-10-17T00:00:00.123456789Z"
	preview := f.previewImport(doc)
	const key = "current-timestamp-receipt"
	f.applyImport(preview, key)
	retry := preview.Document
	retry.Source.CollectedAt = "2026-10-17T00:00:00.1234567891Z"
	before := f.importState()
	expect(t, f.call("POST", f.importPath(), f.admin, key, projectmap.ImportApplyRequest{Document: retry, PreviewSHA256: preview.PreviewSHA256}), http.StatusConflict)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("rejected retry changed retained state")
	}
}

func TestReturningImportChecksOriginalEntryActor(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "entry-actor-original")
	first := f.importRecord(1)
	doc.Source.Snapshot = "additional-source-revision"
	prepared := f.previewImport(doc)
	if !prepared.Ready {
		t.Fatal("intact creation attribution should allow a new approval")
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_entry_history SET actor_id='another-valid-actor'
		WHERE project_id=? AND entry_id=? AND revision=1`, f.project, first.Mappings[0].EntryID); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "entry-actor-next", projectmap.ImportApplyRequest{Document: prepared.Document, PreviewSHA256: prepared.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("inconsistent original attribution changed retained state")
	}
}

func TestReturningImportRequiresExactCanonicalApprovals(t *testing.T) {
	for _, check := range []string{"first-source", "latest-entry"} {
		t.Run(check, func(t *testing.T) {
			f := setup(t)
			doc := importDocument()
			keep := doc.Entries[0]
			keep.SourceKey, keep.Entry.Title = "companion", "Companion"
			doc.Entries = append(doc.Entries, keep)
			firstPreview := f.previewImport(doc)
			f.applyImport(firstPreview, "canonical-first")
			doc = firstPreview.Document
			first := f.importRecord(1).Mappings[0]
			omitted := doc
			omitted.Entries = []projectmap.ImportItem{doc.Entries[1]}
			if check == "first-source" {
				omitted.Source.Snapshot = "canonical-second-omitted"
				f.applyImport(f.previewImport(omitted), "canonical-second")
				doc.Source.Snapshot = "canonical-third-returned"
				f.applyImport(f.previewImport(doc), "canonical-third")
			} else {
				doc.Source.Snapshot = "canonical-second-unchanged"
				f.applyImport(f.previewImport(doc), "canonical-second")
				omitted.Source.Snapshot = "canonical-third-omitted"
				f.applyImport(f.previewImport(omitted), "canonical-third")
				edited := doc.Entries[0].Entry
				edited.Title = "Temporary edit"
				expect(t, f.replace(first.EntryID, "canonical-edit", 1, edited), 200)
				expect(t, f.replace(first.EntryID, "canonical-edit-back", 2, doc.Entries[0].Entry), 200)
				doc.Entries[0].ExpectedRevision = 3
			}
			doc.Source.Snapshot = "canonical-next"
			prepared := f.previewImport(doc)
			if !prepared.Ready {
				t.Fatalf("intact canonical record did not allow preview: %+v", prepared.Plan)
			}
			var updates []string
			if check == "first-source" {
				updates = []string{
					"UPDATE project_map_import_membership SET source_revision=2 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=1",
					"UPDATE project_map_import_approval_history SET source_revision=2 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=1",
				}
			} else {
				updates = []string{
					"UPDATE project_map_import_items SET entry_revision=3 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=2",
					"UPDATE project_map_import_approvals SET entry_revision=3 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=2",
					"UPDATE project_map_import_approval_history SET entry_revision=3 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=2",
				}
			}
			// Simulate decay in the derived catalog, leaving the canonical
			// source records and their proofs intact.
			for _, statement := range updates {
				result, err := f.store.DB().Exec(statement, f.project, doc.Source.Key, first.SourceKey)
				if err != nil {
					t.Fatal(err)
				}
				if rows, err := result.RowsAffected(); err != nil || rows != 1 {
					t.Fatalf("fixture update affected %d rows: %v", rows, err)
				}
			}
			if check == "latest-entry" {
				// Hold witness and approval shape constant so the canonical
				// source record remains the authority for the refusal.
				if _, err := f.store.DB().Exec(`INSERT INTO project_map_import_first_captures
					(project_id,source_key,item_key,entry_revision,entry_id,source_revision)
					VALUES(?,?,?,3,?,2)`, f.project, doc.Source.Key, first.SourceKey, first.EntryID); err != nil {
					t.Fatal(err)
				}
			}
			before := f.importState()
			expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusServiceUnavailable)
			expect(t, f.call("POST", f.importPath(), f.admin, "canonical-next", projectmap.ImportApplyRequest{Document: prepared.Document, PreviewSHA256: prepared.PreviewSHA256}), http.StatusServiceUnavailable)
			if !reflect.DeepEqual(before, f.importState()) {
				t.Fatal("rejected import modified retained state")
			}
		})
	}
}

func TestMapV9MigrationSeedsProofForRetainedImport(t *testing.T) {
	f := setup(t)
	first := f.previewImport(importDocument())
	f.applyImport(first, "retained-proof-v8")
	db := f.store.DB()
	if _, err := db.ExecContext(t.Context(), `DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures; DROP TABLE project_map_import_source_proofs; UPDATE metadata SET value='8' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	path := f.importPath() + "s/" + first.Document.Source.Key + "/history/1"
	expect(t, f.call("GET", path, f.admin, "", nil), http.StatusOK)
	if err := f.validate(); err != nil {
		t.Fatal("upgraded snapshot lacks its retained source proof", err)
	}
}

func TestMapV9MigrationRefusesMissingCanonicalIndexBeforeStamp(t *testing.T) {
	f := setup(t)
	db := f.store.DB()
	if _, err := db.Exec(`DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures; DROP TABLE project_map_import_source_proofs;
		DROP INDEX project_map_entries_editorial_order;
		UPDATE metadata SET value='8' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	var failure *core.Error
	if err := projectmap.EnsureSchema(t.Context(), f.store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
		t.Fatalf("v8 upgrade did not refuse the missing index: %v", err)
	}
	var stamp, v9Objects int
	if err := db.QueryRow(`SELECT CAST(value AS INTEGER),
		(SELECT count(*) FROM sqlite_schema WHERE name='project_map_import_source_proofs')
		FROM metadata WHERE key='schema:project_map'`).Scan(&stamp, &v9Objects); err != nil || stamp != 8 || v9Objects != 0 {
		t.Fatalf("failed upgrade changed the stamp or proof layout: stamp=%d new objects=%d err=%v", stamp, v9Objects, err)
	}
}

func TestMapV9EditorialIndexFormattingMatchesBothValidators(t *testing.T) {
	f := setup(t)
	db := f.store.DB()
	var canonical string
	if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE name='project_map_entries_editorial_order'`).Scan(&canonical); err != nil {
		t.Fatal(err)
	}
	variant := strings.Replace(canonical, " ON project_map_entries(", " ON  project_map_entries (", 1)
	variant = strings.Replace(variant, "project_id,archived", "project_id, archived", 1)
	if !strings.Contains(variant, "project_id, archived") {
		t.Fatal("fixture did not vary punctuation whitespace")
	}
	if variant == canonical {
		t.Fatal("fixture did not vary index formatting")
	}
	if _, err := db.Exec("DROP INDEX project_map_entries_editorial_order; " + variant); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err != nil {
		t.Fatal("backup rejected equivalent bounded index:", err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("startup rejected the same index accepted by backup:", err)
	}
}

func TestMapImportGroupedCaptureRequiresEveryRetainedSourceProof(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	second := doc.Entries[0]
	second.SourceKey = "second-group"
	second.Entry.Title = "Second independently approved entry"
	doc.Entries = append(doc.Entries, second)
	first := f.previewImport(doc)
	f.applyImport(first, "grouped-first")
	next := first.Document
	next.Source.Snapshot = "selected-second-entry-only"
	next.Entries = append([]projectmap.ImportItem(nil), next.Entries[1:]...)
	next.Entries[0].ExpectedRevision = 1
	next.Entries[0].Entry.Title = "Independently updated second entry"
	f.applyImport(f.previewImport(next), "grouped-second")
	third := doc.Entries[0]
	third.SourceKey = "current-group-only"
	third.Entry.Title = "New third group"
	recent := first.Document
	recent.Source.Snapshot = "unrelated-current-source-revision"
	recent.Entries = []projectmap.ImportItem{third}
	f.applyImport(f.previewImport(recent), "grouped-third")
	combined := first.Document
	combined.Source.Snapshot = "combined-ordinary-review"
	combined.Entries[0].ExpectedRevision = 1
	combined.Entries[1] = next.Entries[0]
	combined.Entries[1].ExpectedRevision = 2
	preview := f.previewImport(combined)
	if !preview.Ready {
		t.Fatal("ordinary cross-revision selection was not admitted")
	}
	db, source := f.store.DB(), first.Document.Source.Key
	for _, rev := range []int{1, 2} {
		var proof string
		if err := db.QueryRow(`SELECT record_sha256 FROM project_map_import_source_proofs
			WHERE project_id=? AND source_key=? AND revision=?`, f.project, source, rev).Scan(&proof); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`DELETE FROM project_map_import_source_proofs
			WHERE project_id=? AND source_key=? AND revision=?`, f.project, source, rev); err != nil {
			t.Fatal(err)
		}
		before := f.importState()
		expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", preview.Document), http.StatusServiceUnavailable)
		expect(t, f.call("POST", f.importPath(), f.admin, "missing-grouped-proof",
			projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256}), http.StatusServiceUnavailable)
		if !reflect.DeepEqual(before, f.importState()) {
			t.Fatal("a missing historical group proof changed durable state")
		}
		if _, err := db.Exec(`INSERT INTO project_map_import_source_proofs(project_id,source_key,revision,record_sha256)
			VALUES(?,?,?,?)`, f.project, source, rev, proof); err != nil {
			t.Fatal(err)
		}
	}
	if !f.previewImport(combined).Ready {
		t.Fatal("reinstated historical and current proofs should admit the preview")
	}
}

func TestMapImportRefusesLiveEntryBehindRetainedHistory(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "initial-history")
	m := f.importRecord(1).Mappings[0]
	first := f.read(m.EntryID)
	edit := doc.Entries[0].Entry
	edit.Title = "Legitimate editorial revision"
	expect(t, f.replace(m.EntryID, "manual-history", 1, edit), http.StatusOK)
	doc.Source.Snapshot = "later-source"
	doc.Entries[0].Entry = edit
	doc.Entries[0].ExpectedRevision = 2
	next := f.previewImport(doc)
	if !next.Ready {
		t.Fatal("current editorial history not admitted")
	}
	if _, err := f.store.DB().Exec(`UPDATE project_map_entries
		SET revision=1,title=?,state_json=(SELECT state_json FROM project_map_entry_history
		WHERE project_id=? AND entry_id=? AND revision=1) WHERE project_id=? AND id=?`,
		first.Title, f.project, m.EntryID, f.project, m.EntryID); err != nil {
		t.Fatal(err)
	}
	baseline := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", next.Document), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "reject-rolled-back-entry",
		projectmap.ImportApplyRequest{Document: next.Document, PreviewSHA256: next.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(baseline, f.importState()) {
		t.Fatal("incoherent current pointer changed durable state")
	}
}

func TestMapImportRevisionEvidenceRemainsScopedToSelectedSource(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	appendSource := func(doc projectmap.ImportDocument, snapshots ...string) {
		t.Helper()
		for n, snapshot := range snapshots {
			doc.Source.Snapshot = snapshot
			receipt := f.applyImport(f.previewImport(doc), doc.Source.Key+"-"+snapshot)
			if receipt.Revision != int64(n+1) {
				t.Fatal(receipt)
			}
		}
	}
	appendSource(doc, "first", "second")
	other := doc
	other.Source.Key = "other-source"
	appendSource(other, "first", "second", "third")

	path := f.importPath() + "s/" + doc.Source.Key
	for _, suffix := range []string{"", "/history/1", "/history/2"} {
		expect(t, f.call("GET", path+suffix, f.admin, "", nil), http.StatusOK)
	}
	// The other source has a real third revision in all three witness
	// catalogs. None of it makes this source's next revision retained.
	expect(t, f.call("GET", path+"/history/3", f.admin, "", nil), http.StatusNotFound)
	expect(t, f.call("GET", f.importPath()+"s/"+other.Source.Key+"/history/3", f.admin, "", nil), http.StatusOK)
}

func TestMapImportFirstCapturePreservesSuccessiveEditorialRevisions(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "initial-capture")
	original := f.importRecord(1)
	id := original.Mappings[0].EntryID
	entry := doc.Entries[0].Entry
	entry.Title = "First editorial update"
	expect(t, f.replace(id, "first-edit", 1, entry), http.StatusOK)
	entry.Title = "Second editorial update"
	expect(t, f.replace(id, "second-edit", 2, entry), http.StatusOK)
	retained := func() [][]string {
		t.Helper()
		rows, err := f.store.DB().QueryContext(t.Context(), `SELECT actor_id,state_json FROM project_map_entry_history
 WHERE project_id=? AND entry_id=? ORDER BY revision`, f.project, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out [][]string
		for rows.Next() {
			var actor, raw string
			if err := rows.Scan(&actor, &raw); err != nil {
				t.Fatal(err)
			}
			out = append(out, []string{actor, raw})
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := retained()
	if len(before) != 3 || before[2][0] == original.ActorID {
		t.Fatal("fixture did not keep a distinct editorial author")
	}
	doc.Source.Snapshot = "new provenance for the third entry revision"
	doc.Entries[0].ExpectedRevision, doc.Entries[0].Entry = 3, entry
	preview := f.previewImport(doc)
	if !preview.Ready || preview.Plan[0].Action != "unchanged" {
		t.Fatal(preview)
	}
	receipt := f.applyImport(preview, "capture-editorial-revision")
	approved := f.importRecord(2)
	if receipt.Revision != 2 || receipt.Unchanged != 1 || approved.Mappings[0].EntryRevision != 3 ||
		approved.ActorID == before[2][0] || !reflect.DeepEqual(before, retained()) {
		t.Fatal("capture changed the genuine editor or retained history", receipt, approved)
	}
	doc.Source.Snapshot = "repeat captures remain usable"
	if again := f.previewImport(doc); !again.Ready || again.Plan[0].Action != "unchanged" {
		t.Fatal(again)
	}
	if err := f.validate(); err != nil {
		t.Fatal("ordinary snapshot refused the same editorial capture", err)
	}
}

func TestMapImportFirstCaptureStillBindsWriterAfterProvenanceOnlyApproval(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%t", manual), func(t *testing.T) {
			f := setup(t)
			doc := importDocument()
			f.applyImport(f.previewImport(doc), "capture-create")
			id := f.importRecord(1).Mappings[0].EntryID
			doc.Source.Snapshot = "first capture of revision two"
			doc.Entries[0].ExpectedRevision = 1
			doc.Entries[0].Entry.Title = "New captured content"
			if manual {
				expect(t, f.replace(id, "editor-writes-capture", 1, doc.Entries[0].Entry), http.StatusOK)
				doc.Entries[0].ExpectedRevision = 2
			}
			f.applyImport(f.previewImport(doc), "first-capture")
			first := f.importRecord(2)
			if first.Mappings[0].EntryRevision != 2 {
				t.Fatal("first approval did not capture entry revision two")
			}
			doc.Source.Snapshot = "later approval of the same revision"
			doc.Entries[0].ExpectedRevision = 2
			noop := f.previewImport(doc)
			if !noop.Ready || noop.Plan[0].Action != "unchanged" {
				t.Fatal(noop)
			}
			f.applyImport(noop, "later-capture")
			doc.Source.Snapshot = "preview after no-op approval"
			next := f.previewImport(doc)
			if !next.Ready || next.Plan[0].Action != "unchanged" {
				t.Fatal(next)
			}
			db := f.store.DB()
			var author, raw string
			if err := db.QueryRow(`SELECT actor_id,state_json FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=2`,
				f.project, id).Scan(&author, &raw); err != nil {
				t.Fatal(err)
			}
			if (author != first.ActorID) != manual {
				t.Fatal("fixture did not distinguish the editor from the importer")
			}
			if !manual {
				// Model inconsistent retained storage using the valid
				// principal of a real editor in this local fixture.
				unrelated := f.create("editor-identity-fixture", workstream())
				var editor string
				if err := db.QueryRow(`SELECT actor_id FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=1`,
					f.project, unrelated.ID).Scan(&editor); err != nil || editor == author {
					t.Fatalf("fixture did not establish a different editor: %v", err)
				}
				if _, err := db.Exec(`UPDATE project_map_entry_history SET actor_id=? WHERE project_id=? AND entry_id=? AND revision=2`,
					editor, f.project, id); err != nil {
					t.Fatal(err)
				}
				if err := f.validate(); err == nil {
					t.Fatal("snapshot accepted a different author for an import-written revision")
				}
				before := f.importState()
				expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", next.Document), http.StatusServiceUnavailable)
				expect(t, f.call("POST", f.importPath(), f.admin, "refuse-unproven-writer",
					projectmap.ImportApplyRequest{Document: next.Document, PreviewSHA256: next.PreviewSHA256}), http.StatusServiceUnavailable)
				if !reflect.DeepEqual(before, f.importState()) {
					t.Fatal("refused preview/apply changed retained state or recorded a receipt")
				}
				if _, err := db.Exec(`UPDATE project_map_entry_history SET actor_id=? WHERE project_id=? AND entry_id=? AND revision=2`,
					author, f.project, id); err != nil {
					t.Fatal(err)
				}
				next = f.previewImport(doc)
			}
			f.applyImport(next, "proven-capture")
			if err := f.validate(); err != nil {
				t.Fatal("valid provenance-only capture was refused:", err)
			}
			var afterAuthor, afterRaw string
			if err := db.QueryRow(`SELECT actor_id,state_json FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=2`,
				f.project, id).Scan(&afterAuthor, &afterRaw); err != nil || afterAuthor != author || afterRaw != raw {
				t.Fatalf("capture changed the entry author or state: %v", err)
			}
		})
	}
}

func TestMapV9InstallsOnlyCanonicalApprovalEntryRevisionIndex(t *testing.T) {
	f := setup(t)
	f.applyImport(f.previewImport(importDocument()), "approval-index-baseline")
	db := f.store.DB()
	before := f.importState()
	const object = "project_map_approval_entry_revision"
	if _, err := db.Exec(`DROP INDEX project_map_approval_entry_revision;
 DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures;
 UPDATE metadata SET value='9' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("older v9 without the derived index could not start:", err)
	}
	var definition, version string
	if err := db.QueryRow(`SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&version); err != nil || version != "12" {
		t.Fatalf("startup did not upgrade the v9 fixture: version=%q err=%v", version, err)
	}
	if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE name=?`, object).Scan(&definition); err != nil ||
		!projectmap.SchemaDefinitionsMatch(definition, projectmap.ImportApprovalEntryRevisionIndexSchemaSQL()) ||
		!reflect.DeepEqual(before, f.importState()) {
		t.Fatalf("startup changed retained data or did not install the exact v9 index: %v", err)
	}
	if _, err := db.Exec(`DROP INDEX project_map_approval_entry_revision;
 CREATE INDEX project_map_approval_entry_revision ON project_map_import_approval_history(project_id,source_key,item_key,source_revision,entry_revision)`); err != nil {
		t.Fatal(err)
	}
	var failure *core.Error
	if err := projectmap.EnsureSchema(t.Context(), f.store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
		t.Fatalf("startup did not refuse the incorrectly ordered entry-revision index: %v", err)
	}
	if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE name=?`, object).Scan(&definition); err != nil ||
		projectmap.SchemaDefinitionsMatch(definition, projectmap.ImportApprovalEntryRevisionIndexSchemaSQL()) {
		t.Fatalf("startup silently replaced a conflicting retained index: %v", err)
	}
}

func TestMapV9RefusesMissingPredecessorOfImportWrittenRevision(t *testing.T) {
	testMapV9RefusesMissingCapturePredecessor(t, false)
}

func TestMapV9RefusesMissingPredecessorOfManualCapturedRevision(t *testing.T) {
	testMapV9RefusesMissingCapturePredecessor(t, true)
}

func testMapV9RefusesMissingCapturePredecessor(t *testing.T, manual bool) {
	t.Helper()
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "initial-approval")
	id := f.importRecord(1).Mappings[0].EntryID
	edit := doc.Entries[0].Entry
	edit.Title = "Manual revision between approvals"
	expect(t, f.replace(id, "manual-predecessor", 1, edit), http.StatusOK)
	doc.Source.Snapshot = "subsequent-import"
	doc.Entries[0].ExpectedRevision = 2
	doc.Entries[0].Entry.Title = "Captured revision following the manual edit"
	if manual {
		expect(t, f.replace(id, "manual-capture", 2, doc.Entries[0].Entry), http.StatusOK)
		doc.Entries[0].ExpectedRevision = 3
	}
	f.applyImport(f.previewImport(doc), "replacement-approval")
	approval := f.importRecord(2)
	if got := approval.Mappings[0].EntryRevision; got != 3 {
		t.Fatalf("fixture must capture revision 3, got %d", got)
	}
	db := f.store.DB()
	var captureActor, captureState string
	if err := db.QueryRow(`SELECT actor_id,state_json FROM project_map_entry_history
 WHERE project_id=? AND entry_id=? AND revision=3`, f.project, id).Scan(&captureActor, &captureState); err != nil {
		t.Fatal(err)
	}
	if (captureActor != approval.ActorID) != manual {
		t.Fatal("fixture did not distinguish an editorial actor from the approving actor")
	}
	var raw, actor, stamp string
	if err := db.QueryRow(`SELECT state_json,actor_id,created_at FROM project_map_entry_history
		WHERE project_id=? AND entry_id=? AND revision=2`, f.project, id).Scan(&raw, &actor, &stamp); err != nil {
		t.Fatal(err)
	}
	doc.Source.Snapshot = "later-provenance-only"
	doc.Entries[0].ExpectedRevision = 3
	plan := f.previewImport(doc)
	if !plan.Ready || plan.Plan[0].Action != "unchanged" {
		t.Fatal(plan)
	}
	f.applyImport(plan, "provenance-only-capture")
	if got := f.importRecord(3).Mappings[0].EntryRevision; got != 3 {
		t.Fatalf("provenance-only approval must keep entry revision 3, got %d", got)
	}
	doc.Source.Snapshot = "next-after-provenance-only"
	plan = f.previewImport(doc)
	if !plan.Ready || plan.Plan[0].Action != "unchanged" {
		t.Fatal(plan)
	}
	if err := f.validate(); err != nil {
		t.Fatal("complete history must pass full snapshot validation", err)
	}
	if _, err := db.Exec(`DELETE FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=2`, f.project, id); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err == nil {
		t.Fatal("full snapshot accepted a gap in retained entry history")
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", plan.Document), http.StatusServiceUnavailable)
	expect(t, f.call("POST", f.importPath(), f.admin, "missing-import-predecessor",
		projectmap.ImportApplyRequest{Document: plan.Document, PreviewSHA256: plan.PreviewSHA256}), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("missing predecessor changed durable state")
	}
	// The v8 predecessor did not have any of the three v9 derived approval indexes.
	if _, err := db.Exec(`DROP TABLE project_map_import_latest_occurrences; DROP INDEX IF EXISTS project_map_import_membership_source_revision; DROP TABLE project_map_import_initial_captures; DROP TABLE project_map_import_first_captures; DROP TABLE project_map_import_source_proofs;
		DROP INDEX project_map_approval_source_revision;
		DROP INDEX project_map_approval_entry_revision;
		DROP INDEX project_map_latest_approval_source_revision;
		UPDATE metadata SET value='8' WHERE key='schema:project_map'`); err != nil {
		t.Fatal(err)
	}
	var version, v9Objects int
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("migration accepted a capture whose exact expected predecessor was missing")
	}
	if err := db.QueryRow(`SELECT CAST(value AS INTEGER),
		(SELECT count(*) FROM sqlite_schema WHERE name IN ('project_map_import_source_proofs',
			'project_map_approval_source_revision','project_map_approval_entry_revision','project_map_latest_approval_source_revision','project_map_import_first_captures'))
		FROM metadata WHERE key='schema:project_map'`).Scan(&version, &v9Objects); err != nil || version != 8 || v9Objects != 0 {
		t.Fatalf("failed migration changed the schema: version=%d v9 objects=%d err=%v", version, v9Objects, err)
	}
	if _, err := db.Exec(`INSERT INTO project_map_entry_history(project_id,entry_id,revision,state_json,actor_id,created_at)
		VALUES(?,?,2,?,?,?)`, f.project, id, raw, actor, stamp); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("restored real predecessor did not migrate", err)
	}
	var afterActor, afterState string
	if err := db.QueryRow(`SELECT actor_id,state_json FROM project_map_entry_history
 WHERE project_id=? AND entry_id=? AND revision=3`, f.project, id).Scan(&afterActor, &afterState); err != nil ||
		afterActor != captureActor || afterState != captureState {
		t.Fatalf("seed rewrote the captured entry actor or state: %v", err)
	}
	if err := f.validate(); err != nil {
		t.Fatal("snapshot refused a complete retained capture:", err)
	}
}

func TestMapImportHistoryRejectsProofForDifferentSourceRevision(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	first := f.previewImport(doc)
	f.applyImport(first, "import-history-proof-first")
	second := first.Document
	second.Source.Snapshot = "a second source revision"
	f.applyImport(f.previewImport(second), "import-history-proof-second")
	path := f.importPath() + "s/" + doc.Source.Key + "/history"
	expect(t, f.call("GET", path, f.admin, "", nil), http.StatusOK)
	db := f.store.DB()
	// The selected proof still matches the retained bytes and attribution;
	// only the sealed record's own revision belongs to another row.
	if _, err := db.Exec(`UPDATE project_map_import_history AS target SET
		(record_json,actor_id,worker_id,created_at)=(
			SELECT record_json,actor_id,worker_id,created_at FROM project_map_import_history
			WHERE project_id=target.project_id AND source_key=target.source_key AND revision=2)
		WHERE project_id=? AND source_key=? AND revision=1`, f.project, doc.Source.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE project_map_import_source_proofs AS target SET record_sha256=(
		SELECT record_sha256 FROM project_map_import_source_proofs
		WHERE project_id=target.project_id AND source_key=target.source_key AND revision=2)
		WHERE project_id=? AND source_key=? AND revision=1`, f.project, doc.Source.Key); err != nil {
		t.Fatal(err)
	}
	expect(t, f.call("GET", path, f.admin, "", nil), http.StatusServiceUnavailable)
	expect(t, f.call("GET", path+"/1", f.admin, "", nil), http.StatusServiceUnavailable)
}

func TestMapV9ProofLayoutAgreesAtStartupAndSnapshot(t *testing.T) {
	f := setup(t)
	db := f.store.DB()
	if _, err := db.Exec(`DROP TABLE project_map_import_source_proofs`); err != nil {
		t.Fatal(err)
	}
	ddl := strings.Replace(projectmap.ImportSourceProofSchemaSQL(), " project_id TEXT", "  project_id     TEXT", 1)
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("equivalent proof layout refused at startup", err)
	}
	if err := f.validate(); err != nil {
		t.Fatal("equivalent proof layout refused in snapshot", err)
	}
	if _, err := db.Exec(`DROP TABLE project_map_import_source_proofs`); err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(ddl, "CHECK(length(record_sha256)=64)", "CHECK(length(record_sha256)>=64)", 1)
	if changed == ddl {
		t.Fatal("fixture did not change proof contract")
	}
	if _, err := db.Exec(changed); err != nil {
		t.Fatal(err)
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("startup accepted noncanonical proof layout")
	}
	if err := f.validate(); err == nil {
		t.Fatal("snapshot accepted noncanonical proof layout")
	}
}

func TestMapImportHeadRefusesLaterApprovalWithoutSourceProof(t *testing.T) {
	f := setup(t)
	first := f.previewImport(importDocument())
	f.applyImport(first, "import-inventory-head-first")
	second := first.Document
	second.Source.Snapshot = "a second mailbox inventory"
	f.applyImport(f.previewImport(second), "import-inventory-head-second")
	path := f.importPath() + "s/" + first.Document.Source.Key
	for _, suffix := range []string{"", "/history", "/history/1"} {
		expect(t, f.call("GET", path+suffix, f.admin, "", nil), http.StatusOK)
	}

	// Simulate an inconsistent retained inventory after storage damage.
	// Keep the older pointer/history pair intact; only the newer approval
	// history remains as evidence that a source revision was lost.
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(t.Context(), "PRAGMA foreign_keys=ON")
	if _, err = conn.ExecContext(t.Context(), `UPDATE project_map_import_sources
		SET revision=1,record_json=(SELECT record_json FROM project_map_import_history
			WHERE project_id=?1 AND source_key=?2 AND revision=1)
		WHERE project_id=?1 AND source_key=?2`, f.project, first.Document.Source.Key); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), `UPDATE project_map_import_approvals SET source_revision=1
		WHERE project_id=? AND source_key=? AND source_revision=2`, f.project, first.Document.Source.Key); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), `UPDATE project_map_import_items SET source_revision=1
		WHERE project_id=? AND source_key=? AND source_revision>1`, f.project, first.Document.Source.Key); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), `UPDATE project_map_import_latest_occurrences SET source_revision=1
		WHERE project_id=? AND source_key=? AND source_revision>1`, f.project, first.Document.Source.Key); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), `DELETE FROM project_map_import_history
		WHERE project_id=? AND source_key=? AND revision=2`, f.project, first.Document.Source.Key); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), `DELETE FROM project_map_import_source_proofs
		WHERE project_id=? AND source_key=? AND revision=2`, f.project, first.Document.Source.Key); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), "PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	assertOnlyLaterImportWitness(t, f.store.DB(), f.project, first.Document.Source.Key, 0, 2)
	for _, suffix := range []string{"", "/history", "/history/2"} {
		expect(t, f.call("GET", path+suffix, f.admin, "", nil), http.StatusServiceUnavailable)
	}
	expect(t, f.call("GET", path+"/history/1", f.admin, "", nil), http.StatusOK)
}

// Check the fixture independently of the production history guard so another
// retained row cannot mask a missing witness check.
func assertOnlyLaterImportWitness(t *testing.T, db *sql.DB, project, source string, proofRevision, approvalRevision int) {
	t.Helper()
	for _, witness := range []struct {
		table, revisionColumn string
		wantRevision          int
	}{
		{"project_map_import_sources", "revision", 0},
		{"project_map_import_history", "revision", 0},
		{"project_map_import_source_proofs", "revision", proofRevision},
		{"project_map_import_approval_history", "source_revision", approvalRevision},
		{"project_map_import_approvals", "source_revision", 0},
		{"project_map_import_first_captures", "source_revision", 0},
		{"project_map_import_initial_captures", "source_revision", 0},
		{"project_map_import_membership", "source_revision", 0},
		{"project_map_import_latest_occurrences", "source_revision", 0},
		{"project_map_import_items", "source_revision", 0},
	} {
		var min, max int
		query := fmt.Sprintf(`SELECT COALESCE(MIN(%[1]s),0), COALESCE(MAX(%[1]s),0)
			FROM %[2]s WHERE project_id=? AND source_key=? AND %[1]s>1`, witness.revisionColumn, witness.table)
		err := db.QueryRowContext(t.Context(), query, project, source).Scan(&min, &max)
		if err != nil || min != witness.wantRevision || max != witness.wantRevision {
			t.Fatalf("%s later revision range [%d,%d], want only %d (0 means none): %v", witness.table, min, max, witness.wantRevision, err)
		}
	}
}

func TestMapCurrentSchemaRequiresImportMembershipTable(t *testing.T) {
	for _, replacement := range []string{"", strings.Replace(projectmap.ImportMembershipSchemaSQL(), "UNIQUE(project_id,entry_id),", "", 1)} {
		t.Run(fmt.Sprintf("replaced=%t", replacement != ""), func(t *testing.T) {
			f := setup(t)
			db := f.store.DB()
			if _, err := db.Exec("DROP TABLE project_map_import_membership; " + replacement); err != nil {
				t.Fatal(err)
			}
			var failure *core.Error
			if err := projectmap.EnsureSchema(t.Context(), f.store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
				t.Fatalf("startup admitted a missing or incompatible membership table: %v", err)
			}
			var stamp string
			if err := db.QueryRow("SELECT value FROM metadata WHERE key='schema:project_map'").Scan(&stamp); err != nil || stamp != "12" {
				t.Fatalf("refusal changed the schema stamp: %q, %v", stamp, err)
			}
		})
	}
}

func TestMapImportPreviewRefusesAlreadyOccupiedFirstCaptureKey(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "capture-key-initial")
	id := f.importRecord(1).Mappings[0].EntryID
	second := doc.Entries[0]
	second.SourceKey = "independent-item"
	second.Entry.Title = "Other approved item"
	doc.Entries = append(doc.Entries, second)
	doc.Source.Snapshot = "second approval of initial item revision"
	f.applyImport(f.previewImport(doc), "capture-key-other-source-record")
	doc.Entries = doc.Entries[:1]
	doc.Entries[0].Entry.Title = "Retained editor revision"
	expect(t, f.replace(id, "capture-key-editor", 1, doc.Entries[0].Entry), http.StatusOK)
	doc.Entries[0].ExpectedRevision = 2
	doc.Source.Snapshot = "capture retained editor revision"
	ready := f.previewImport(doc)
	if !ready.Ready || ready.Plan[0].Action != "unchanged" {
		t.Fatal(ready)
	}

	db := f.store.DB()
	if _, err := db.Exec(`INSERT INTO project_map_import_first_captures
		(project_id,source_key,item_key,entry_revision,entry_id,source_revision) VALUES(?,?,?,?,?,?)`,
		f.project, doc.Source.Key, doc.Entries[0].SourceKey, 2, id, 2); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusServiceUnavailable)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("refused preview changed the retained state")
	}
	if _, err := db.Exec(`DELETE FROM project_map_import_first_captures
		WHERE project_id=? AND source_key=? AND item_key=? AND entry_revision=?`,
		f.project, doc.Source.Key, doc.Entries[0].SourceKey, 2); err != nil {
		t.Fatal(err)
	}
	if got := f.previewImport(doc); !got.Ready || got.PreviewSHA256 != ready.PreviewSHA256 {
		t.Fatal(got)
	}
	f.applyImport(ready, "capture-key-editorial")
}

type importHistoryResponseWriter struct {
	*httptest.ResponseRecorder
	onStatus func()
}

func (w importHistoryResponseWriter) WriteHeader(status int) {
	w.onStatus()
	w.ResponseRecorder.WriteHeader(status)
}

func TestMountedImportHistoryReleasesAdmissionBeforeResponse(t *testing.T) {
	f := setup(t)
	receipt := f.applyImport(f.previewImport(importDocument()), "history-response-boundary")
	mux := http.NewServeMux()
	var slots chan struct{}
	projectmap.RegisterImportObservingAdmission(mux, f.store, func(limiter chan struct{}) { slots = limiter })
	request := httptest.NewRequest(http.MethodGet, f.importPath()+"s/selected-history/history?limit=1", nil)
	request.Header.Set("Authorization", "Bearer "+f.admin)
	request.Header.Set("X-FC-Instance", f.store.InstanceID())
	request.Header.Set("X-FC-Worker", f.worker)
	response := httptest.NewRecorder()
	wroteStatus := false
	mux.ServeHTTP(importHistoryResponseWriter{response, func() {
		wroteStatus = true
		if slots == nil || len(slots) != 0 {
			t.Error("mounted history response started before releasing its admission slot")
		}
	}}, request)
	if !wroteStatus {
		t.Fatal("mounted history did not write a response status")
	}
	expect(t, response, http.StatusOK)
	var page projectmap.Page[projectmap.ImportHistorySummary]
	decode(t, response, &page)
	if len(page.Items) != 1 || page.Items[0].Revision != receipt.Revision {
		t.Fatalf("unexpected retained history page: %+v", page)
	}
}
