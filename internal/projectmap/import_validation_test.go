package projectmap_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/projectmap"
)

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
		"inference_missing":         strings.Replace(string(original), `"inferred":true,`, "", 1),
		"confidence_null":           strings.Replace(string(original), `"confidence":"medium"`, `"confidence":null`, 1),
		"expected_revision_null":    strings.Replace(string(original), `"expected_revision":0`, `"expected_revision":null`, 1),
		"expected_revision_missing": strings.Replace(string(original), `"expected_revision":0,`, "", 1),
		"missing_snapshot":          strings.Replace(string(original), `"snapshot":"snapshot-one",`, "", 1),
		"null_scope":                strings.Replace(string(original), `"scope":"Two deliberately selected sources"`, `"scope":null`, 1),
		"lone_unicode":              strings.Replace(string(original), `Private inferred proposal`, `\ud800`, 1),
	}
	for name, raw := range changes {
		t.Run(name, func(t *testing.T) { expect(t, f.raw("POST", f.importPath()+"/preview", f.admin, "", []byte(raw)), 400) })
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
func TestMapImportHashBindsWorkerPrincipalAndDestination(t *testing.T) {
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
	oldWorker := f.worker
	f.worker = otherWorker.ID
	expect(t, f.call("POST", f.importPath(), f.admin, "changed-worker", request), 409)
	f.worker = oldWorker
	sum := sha256.Sum256([]byte(f.token))
	if _, err := f.store.DB().Exec(`UPDATE credentials SET is_admin=1 WHERE token_sha256=?`, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	expect(t, f.call("POST", f.importPath(), f.token, "changed-principal", request), 409)
	// This case changes the destination (project and bound worker) together.
	// TestImportFingerprintIsolatesProjectAndInstance varies only project.
	f.worker = ""
	w = f.call("POST", "/api/v1/projects/"+f.other+"/workers", f.admin, "other-project-worker", map[string]string{"name": "other"})
	expect(t, w, 200)
	decode(t, w, &otherWorker)
	f.worker = otherWorker.ID
	expect(t, f.call("POST", "/api/v1/projects/"+f.other+"/map/import", f.admin, "changed-destination", request), 409)
	f.worker = oldWorker
	// Even an explicitly write-enabled cookie cannot use administrator import.
	w = f.call("POST", "/api/v1/projects/"+f.project+"/browser-session", f.admin, "", map[string]any{"session_id": strings.Repeat("a", 32), "allow_writes": true})
	expect(t, w, 200)
	var connected struct {
		AllowWrites bool `json:"allow_writes"`
	}
	decode(t, w, &connected)
	if !connected.AllowWrites {
		t.Fatal("administrator cookie must have browser write allowance for this refusal proof")
	}
	raw, _ := json.Marshal(doc)
	r := httptest.NewRequest("POST", f.importPath()+"/preview", strings.NewReader(string(raw)))
	r.Header.Set("X-FC-Browser-Session", strings.Repeat("a", 32))
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	r.Header.Set("X-FC-Worker", f.worker)
	r.Header.Set("Origin", "http://localhost")
	for _, c := range w.Result().Cookies() {
		r.AddCookie(c)
	}
	out := httptest.NewRecorder()
	f.mux.ServeHTTP(out, r)
	expect(t, out, http.StatusForbidden)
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
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&version); err != nil || version != "7" {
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
	f := setup(t)
	preview := f.previewImport(importDocument())
	var wait sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 2)
	for n := 0; n < 2; n++ {
		wait.Add(1)
		go func(n int) {
			defer wait.Done()
			results <- f.call("POST", f.importPath(), f.admin, fmt.Sprintf("concurrent-import-%d", n), projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256})
		}(n)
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

func TestMapImportPreviewNormalizesOnlyValidOffsets(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	for _, suffix := range []string{"+00:60", "+24:00", "-12:60"} {
		doc.Source.CollectedAt = "2026-10-17T12:00:00" + suffix
		expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), http.StatusBadRequest)
	}
	doc.Source.CollectedAt = "2026-10-17T12:00:00+01:00"
	valid := f.previewImport(doc)
	doc.Source.CollectedAt = "2026-10-17T11:00:00Z"
	equivalent := f.previewImport(doc)
	if !valid.Ready || valid.Document.Source.CollectedAt != doc.Source.CollectedAt || valid.PreviewSHA256 != equivalent.PreviewSHA256 {
		t.Fatalf("valid offset did not normalize to equivalent approved instant: %+v", valid)
	}
}
