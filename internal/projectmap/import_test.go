package projectmap_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/projectmap"
)

func importDocument() projectmap.ImportDocument {
	e := workstream()
	e.Title = "  Selected track  "
	return projectmap.ImportDocument{Version: 1, Source: projectmap.ImportSource{Key: "selected-history", RepositoryID: 1, Kind: "prepared", Snapshot: "snapshot-one", CollectedAt: "2026-10-17T13:00:00+13:00", TransformationVersion: 1, Scope: "Two deliberately selected sources"}, Entries: []projectmap.ImportItem{{SourceKey: "track-one", ExpectedRevision: 0, Entry: e, Provenance: projectmap.ImportProvenance{References: []string{"https://example.invalid/source#section"}, Inferred: true, Confidence: "medium", Uncertainty: "Private inferred proposal, not verified completion <literal>"}}}}
}
func (f *fixture) importPath() string { return "/api/v1/projects/" + f.project + "/map/import" }
func (f *fixture) previewImport(doc projectmap.ImportDocument) projectmap.ImportPreview {
	f.t.Helper()
	w := f.call("POST", f.importPath()+"/preview", f.admin, "", doc)
	expect(f.t, w, 200)
	var out projectmap.ImportPreview
	decode(f.t, w, &out)
	return out
}
func (f *fixture) applyImport(preview projectmap.ImportPreview, key string) projectmap.ImportReceipt {
	f.t.Helper()
	w := f.call("POST", f.importPath(), f.admin, key, projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256})
	expect(f.t, w, 200)
	var out projectmap.ImportReceipt
	decode(f.t, w, &out)
	return out
}
func (f *fixture) importRecord(rev int64) projectmap.ImportRecord {
	f.t.Helper()
	path := f.importPath() + "s/selected-history"
	if rev > 0 {
		path += fmt.Sprintf("/history/%d", rev)
	}
	w := f.call("GET", path, f.admin, "", nil)
	expect(f.t, w, 200)
	var out projectmap.ImportRecord
	decode(f.t, w, &out)
	return out
}

// Inspect every application table to prove preview/failure conservation, not
// merely the domain currently under test. Synthetic fixture data only.
func (f *fixture) importState() map[string]string {
	f.t.Helper()
	return f.importStateFor(f.t)
}

func (f *fixture) importStateFor(t *testing.T) map[string]string {
	t.Helper()
	tables, err := f.store.DB().Query(`SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for tables.Next() {
		var name string
		if err := tables.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := tables.Err(); err != nil {
		t.Fatal(err)
	}
	tables.Close()
	state := map[string]string{}
	for _, name := range names {
		rows, err := f.store.DB().Query(`SELECT * FROM "` + strings.ReplaceAll(name, `"`, `""`) + `" ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		values := [][]any{}
		for rows.Next() {
			row := make([]any, len(columns))
			dest := make([]any, len(columns))
			for n := range row {
				dest[n] = &row[n]
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			values = append(values, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		raw, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		state[name] = string(raw)
	}
	// Include the event allocator independently of retained rows: a committed
	// insert followed by a delete still consumes its sequence.
	var eventSequence string
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT coalesce((SELECT json_array(seq) FROM sqlite_sequence WHERE name='events'),'[]')`).
		Scan(&eventSequence); err != nil {
		t.Fatal(err)
	}
	state["sqlite_sequence:events"] = eventSequence
	return state
}

// importSchemaState fingerprints real definitions separately from row data.
func (f *fixture) importSchemaState(t *testing.T) map[string]string {
	t.Helper()
	rows, err := f.store.DB().QueryContext(t.Context(), `SELECT type,name,sql FROM sqlite_schema WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY type,name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var kind, name, definition string
		if err := rows.Scan(&kind, &name, &definition); err != nil {
			t.Fatal(err)
		}
		result[kind+":"+name] = definition
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestMapImportCompactPreviewAtOriginalBodyLimitRemainsApplicable(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	// The original bytes fill the preview request; the normalized title
	// remains small, and the compact response does not echo its document.
	doc.Entries[0].Entry.Title = strings.Repeat(" ", projectmap.MaxImportBytes-len(raw)) + doc.Entries[0].Entry.Title
	raw, err = json.Marshal(doc)
	if err != nil || len(raw) != projectmap.MaxImportBytes {
		t.Fatalf("fixture preview body has %d bytes: %v", len(raw), err)
	}
	w := f.raw("POST", f.importPath()+"/preview?compact=true", f.admin, "", raw)
	expect(t, w, 200)
	var preview projectmap.ImportPreview
	decode(t, w, &preview)
	if !preview.Ready || preview.PreviewSHA256 == "" {
		t.Fatal("compact preview is not ready")
	}
	body, err := json.Marshal(projectmap.ImportApplyRequest{Document: doc, PreviewSHA256: preview.PreviewSHA256})
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, '\r', '\n')
	expect(t, f.raw("POST", f.importPath(), f.admin, "compact-original-limit", body), 200)
}

func TestMapImportCompactPreviewBindsOriginalInputWithoutEcho(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	expanded := f.previewImport(doc)
	path := f.importPath() + "/preview?compact=true"
	before := f.importState()
	response := f.call("POST", path, f.admin, "", doc)
	expect(t, response, 200)
	var raw map[string]json.RawMessage
	decode(t, response, &raw)
	var compact projectmap.ImportPreview
	decode(t, response, &compact)
	allowed := []string{"ready", "preview_sha256", "plan", "conflicts"}
	if len(raw) != len(allowed) {
		t.Fatal("compact preview returned unexpected fields")
	}
	for _, field := range allowed {
		if _, ok := raw[field]; !ok {
			t.Fatalf("compact preview is missing %s", field)
		}
	}
	var decoded any
	decode(t, response, &decoded)
	var unescaped strings.Builder
	encoder := json.NewEncoder(&unescaped)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(decoded); err != nil {
		t.Fatal(err)
	}
	var planItems []map[string]json.RawMessage
	if err := json.Unmarshal(raw["plan"], &planItems); err != nil || len(planItems) != len(doc.Entries) {
		t.Fatalf("cannot inspect compact plan fields: %v", err)
	}
	for _, item := range planItems {
		if len(item) != 5 {
			t.Fatal("compact plan returned unexpected fields")
		}
		for _, key := range []string{"source_key", "action", "entry_id", "current_revision", "reason"} {
			if _, ok := item[key]; !ok {
				t.Fatalf("compact plan is missing %s", key)
			}
		}
	}
	wantPlan := []projectmap.ImportPlanItem{{SourceKey: doc.Entries[0].SourceKey, Action: "create", Reason: "new_source_item"}}
	if !reflect.DeepEqual(compact.Plan, wantPlan) {
		t.Fatalf("unexpected compact plan: %+v", compact.Plan)
	}
	if strings.Contains(unescaped.String(), doc.Entries[0].Provenance.Uncertainty) ||
		compact.PreviewSHA256 != expanded.PreviewSHA256 || compact.Ready != expanded.Ready || !reflect.DeepEqual(compact.Plan, expanded.Plan) || compact.Conflicts != expanded.Conflicts {
		t.Fatal("compact preview altered the binding or exposed source text")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("preview mutated application state")
	}
	applied := f.call("POST", f.importPath(), f.admin, "compact-apply", projectmap.ImportApplyRequest{Document: doc, PreviewSHA256: compact.PreviewSHA256})
	expect(t, applied, 200)
	expect(t, f.call("POST", path+"&compact=true", f.admin, "", doc), 400)
}

func TestMapImportPreviewConservationNormalizationAndBinding(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	before := f.importState()
	preview := f.previewImport(doc)
	if !preview.Ready || preview.Conflicts != 0 || len(preview.PreviewSHA256) != 64 || len(preview.Plan) != 1 || preview.Plan[0].Action != "create" || preview.Plan[0].EntryID != "" || preview.Plan[0].CurrentRevision != 0 {
		t.Fatal("initial preview plan")
	}
	if preview.Document.Source.CollectedAt != "2026-10-17T00:00:00Z" || preview.Document.Entries[0].Entry.Title != "Selected track" || preview.Document.Entries[0].Provenance.Uncertainty != doc.Entries[0].Provenance.Uncertainty {
		t.Fatal("normalization changed source meaning")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("preview mutated application state")
	}
	equivalent := preview.Document
	if f.previewImport(equivalent).PreviewSHA256 != preview.PreviewSHA256 {
		t.Fatal("normalized input changed binding")
	}
	for _, change := range []string{"document", "project", "worker"} {
		t.Run(change, func(t *testing.T) {
			request := projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256}
			path := f.importPath()
			oldWorker := f.worker
			defer func() { f.worker = oldWorker }()
			switch change {
			case "document":
				request.Document.Source.Snapshot = "different"
			case "project":
				path = "/api/v1/projects/" + f.other + "/map/import"
				f.worker = ""
			case "worker":
				f.worker = ""
			}
			status := 409
			if change == "project" || change == "worker" {
				status = 400
			} // explicit worker admission precedes hash checks
			expect(t, f.call("POST", path, f.admin, "changed-"+change, request), status)
		})
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("mismatched apply mutated state")
	}
	wrong := doc
	wrong.Source.RepositoryID = 2
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", wrong), 400)
}
func requireNewNoOpImportReceipt(t *testing.T, f *fixture, before, after map[string]string, preview projectmap.ImportPreview, key string, noOp projectmap.ImportReceipt) {
	t.Helper()
	var beforeReceipts, afterReceipts []json.RawMessage
	if err := json.Unmarshal([]byte(before["receipts"]), &beforeReceipts); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(after["receipts"]), &afterReceipts); err != nil {
		t.Fatal(err)
	}
	if len(afterReceipts) != len(beforeReceipts)+1 || !reflect.DeepEqual(beforeReceipts, afterReceipts[:len(beforeReceipts)]) {
		t.Fatal("a new-key no-op should append exactly one receipt")
	}
	var raw string
	if err := f.store.DB().QueryRow(`SELECT response_json FROM receipts
		WHERE project_id=? AND operation='map.import.apply' AND target=? AND key=?`,
		f.project, preview.Document.Source.Key, key).Scan(&raw); err != nil {
		t.Fatal("the no-op did not persist the addressed receipt", err)
	}
	var retained projectmap.ImportReceipt
	if err := json.Unmarshal([]byte(raw), &retained); err != nil || !reflect.DeepEqual(retained, noOp) {
		t.Fatal("the addressed receipt did not retain the no-op result", err)
	}
	if replay := f.applyImport(preview, key); !reflect.DeepEqual(replay, noOp) {
		t.Fatal("a same-key replay did not return the original receipt")
	}
	if !reflect.DeepEqual(after, f.importState()) {
		t.Fatal("a same-key replay changed persisted state")
	}
}

func TestMountedImportHistoryReusesAdmissionAcrossSuccessfulRequests(t *testing.T) {
	f := setup(t)
	receipt := f.applyImport(f.previewImport(importDocument()), "history-admission")
	var observed []chan struct{}
	mux := http.NewServeMux()
	projectmap.RegisterImportObservingAdmission(mux, f.store, func(slots chan struct{}) {
		observed = append(observed, slots)
	})
	path := f.importPath() + "s/selected-history/history?limit=1"
	f.mux = mux
	for range 2 {
		w := f.call("GET", path, f.admin, "", nil)
		expect(t, w, http.StatusOK)
		var page projectmap.Page[projectmap.ImportHistorySummary]
		decode(t, w, &page)
		if len(page.Items) != 1 || page.Items[0].Revision != receipt.Revision {
			t.Fatalf("unexpected retained history page: %+v", page)
		}
	}
	if len(observed) != 2 || observed[0] == nil || observed[0] != observed[1] {
		t.Fatal("mounted history requests did not use the same admission limiter")
	}
}

func TestMapImportPreviewDigestBindsActiveWorker(t *testing.T) {
	f := setup(t)
	firstWorker := f.worker
	created := f.call("POST", "/api/v1/projects/"+f.project+"/workers", f.admin, "second-preview-worker", map[string]string{"name": "Second preview worker"})
	expect(t, created, 200)
	var secondWorker struct{ ID string }
	decode(t, created, &secondWorker)
	if secondWorker.ID == "" || secondWorker.ID == firstWorker {
		t.Fatal("fixture did not create a distinct active worker")
	}

	doc := importDocument()
	before := f.importState()
	first := f.previewImport(doc)
	f.worker = secondWorker.ID
	second := f.previewImport(doc)
	if !first.Ready || !second.Ready || !reflect.DeepEqual(first.Document, second.Document) ||
		!reflect.DeepEqual(first.Plan, second.Plan) || first.PreviewSHA256 == second.PreviewSHA256 {
		t.Fatal("changing only the active worker must change the preview digest, not the plan")
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("worker-bound previews changed application state")
	}
	receipt := f.applyImport(second, "apply-own-worker-preview")
	if retained := f.importRecord(receipt.Revision); retained.WorkerID != secondWorker.ID {
		t.Fatalf("valid import retained worker %q, want %q", retained.WorkerID, secondWorker.ID)
	}
}

func TestMapImportRecaptureKeepsVerifiedPredecessorIdentity(t *testing.T) {
	f := setup(t)
	initial := importDocument()
	kept := initial.Entries[0]
	recaptured := kept
	recaptured.SourceKey = "z-recaptured"
	recaptured.Entry.Title = "Recaptured source item"
	initial.Entries = append(initial.Entries, recaptured)
	f.applyImport(f.previewImport(initial), "recapture-initial")
	expected := f.importRecord(1).Mappings[1]
	if expected.SourceKey != recaptured.SourceKey {
		t.Fatal(expected)
	}
	doc := initial
	doc.Source.Snapshot = "recapture-omitted"
	doc.Entries = []projectmap.ImportItem{kept}
	if got := f.applyImport(f.previewImport(doc), "recapture-omit"); got.Revision != 2 {
		t.Fatal(got)
	}
	doc.Source.Snapshot = "recapture-restored"
	doc.Entries = []projectmap.ImportItem{recaptured}
	preview := f.previewImport(doc)
	if !preview.Ready || len(preview.Plan) != 1 || preview.Plan[0].Action != "unchanged" ||
		preview.Plan[0].EntryID != expected.EntryID {
		t.Fatal(preview)
	}
	if got := f.applyImport(preview, "recapture-prior-identity"); got.Revision != 3 || got.Created != 0 || got.Unchanged != 1 {
		t.Fatal(got)
	}
	retained := f.importRecord(3).Mappings[0]
	if retained.EntryID != expected.EntryID || retained.EntryRevision != expected.EntryRevision {
		t.Fatal(retained)
	}
}

func TestMapImportStableMappingProvenanceOmissionReplayAndHistory(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	second := doc.Entries[0]
	second.SourceKey = "track-two"
	second.Entry.Title = "Second selected track"
	doc.Entries = append(doc.Entries, second)
	first := f.previewImport(doc)
	receipt := f.applyImport(first, "initial-import")
	if receipt.Revision != 1 || receipt.Outcome != "imported" || receipt.Created != 2 || receipt.Updated != 0 || receipt.Unchanged != 0 {
		t.Fatal(receipt)
	}
	original := f.importRecord(0)
	if len(original.Mappings) != 2 || original.ActorID == "" || original.WorkerID != f.worker || original.Document.Entries[0].Provenance.Confidence != "medium" || !original.Document.Entries[0].Provenance.Inferred {
		t.Fatal("provenance not retained")
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	repeat := f.previewImport(first.Document)
	if repeat.Plan[0].Action != "unchanged" || repeat.Plan[1].Action != "unchanged" {
		t.Fatal("zero revision stable mapping")
	}
	noOp := f.applyImport(repeat, "new-key-same-import")
	if noOp.Outcome != "unchanged" || noOp.Revision != 1 || noOp.Unchanged != 2 {
		t.Fatal(noOp)
	}
	after := f.importState()
	requireNewNoOpImportReceipt(t, f, before, after, repeat, "new-key-same-import", noOp)
	delete(before, "receipts")
	delete(after, "receipts")
	if !reflect.DeepEqual(before, after) {
		t.Fatal("duplicate prevention changed state")
	}
	// Manual edits remain independent of source facts and cannot be overwritten
	// by an old revision-zero input.
	manual := original.Document.Entries[1].Entry
	manual.Title = "Manual edit survives omission"
	expect(t, f.replace(original.Mappings[1].EntryID, "manual-map-edit", 1, manual), 200)
	conflict := f.previewImport(first.Document)
	if conflict.Ready || conflict.PreviewSHA256 != "" || conflict.Conflicts != 1 || conflict.Plan[1].Reason != "entry_changed" {
		t.Fatal("manual change hidden by preview")
	}
	next := first.Document
	next.Source.Snapshot = "snapshot-two"
	next.Entries = append([]projectmap.ImportItem{}, next.Entries[:1]...)
	next.Entries[0].ExpectedRevision = 1
	next.Entries[0].Entry.Title = "Updated imported track"
	updated := f.applyImport(f.previewImport(next), "second-import")
	if updated.Revision != 2 || updated.Created != 0 || updated.Updated != 1 {
		t.Fatal(updated)
	}
	latest := f.importRecord(0)
	if len(latest.Mappings) != 1 || latest.Mappings[0].EntryID != original.Mappings[0].EntryID || f.read(original.Mappings[1].EntryID).Title != manual.Title {
		t.Fatal("omission rewrote existing record")
	}
	var rev, sourceRev int64
	if err := f.store.DB().QueryRow(`SELECT entry_revision,source_revision FROM project_map_import_items WHERE item_key='track-two'`).Scan(&rev, &sourceRev); err != nil || rev != 1 || sourceRev != 1 {
		t.Fatal("omitted provenance moved", err)
	}
	requireCompactHistoryFields := func(response *httptest.ResponseRecorder) {
		t.Helper()
		var raw struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		decode(t, response, &raw)
		for _, item := range raw.Items {
			allowed := []string{"revision", "actor_id", "worker_id", "created_at"}
			if len(item) != len(allowed) {
				t.Fatal("history item did not use the compact wire fields")
			}
			for _, name := range allowed {
				if _, ok := item[name]; !ok {
					t.Fatalf("history item is missing %s", name)
				}
			}
		}
	}
	history := f.call("GET", f.importPath()+"s/selected-history/history?limit=1", f.admin, "", nil)
	expect(t, history, 200)
	requireCompactHistoryFields(history)
	var page projectmap.Page[projectmap.ImportHistorySummary]
	decode(t, history, &page)
	if len(page.Items) != 1 || page.Items[0].Revision != 2 || !page.HasMore || page.Cursor == "" {
		t.Fatal("history not compact")
	}
	older := f.call("GET", f.importPath()+"s/selected-history/history?limit=1&cursor="+url.QueryEscape(page.Cursor), f.admin, "", nil)
	expect(t, older, 200)
	requireCompactHistoryFields(older)
	page = projectmap.Page[projectmap.ImportHistorySummary]{}
	decode(t, older, &page)
	if len(page.Items) != 1 || page.Items[0].Revision != 1 || page.HasMore || page.Cursor != "" {
		t.Fatal("history did not advance", page)
	}
	if !reflect.DeepEqual(original, f.importRecord(1)) {
		t.Fatal("historical source facts rewritten")
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	// Exact original receipt remains recoverable despite manual and later imports.
	replay := f.applyImport(first, "initial-import")
	if replay != receipt {
		t.Fatal("original replay changed receipt")
	}
	changedDigest := "a" + first.PreviewSHA256[1:]
	if changedDigest == first.PreviewSHA256 {
		changedDigest = "b" + first.PreviewSHA256[1:]
	}
	conflicted := f.call("POST", f.importPath(), f.admin, "initial-import", projectmap.ImportApplyRequest{Document: first.Document, PreviewSHA256: changedDigest})
	expect(t, conflicted, 409)
	if !strings.Contains(conflicted.Body.String(), `"code":"idempotency_conflict"`) {
		t.Fatal(conflicted.Body.String())
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	f.store, err = core.Open(context.Background(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })
	f.mount()
	if replay := f.applyImport(first, "initial-import"); replay != receipt {
		t.Fatal("restart lost current wrapped receipt")
	}
	legacyBytes, err := json.Marshal(struct {
		Request projectmap.ImportDocument
		Worker  string
	}{first.Document, f.worker})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), "UPDATE receipts SET fingerprint=? WHERE operation=? AND key=?", fmt.Sprintf("%x", sha256.Sum256(legacyBytes)), "map.import.apply", "initial-import"); err != nil {
		t.Fatal(err)
	}
	beforeLegacyReplay := f.importState()
	if got := f.applyImport(first, "initial-import"); got != receipt || !reflect.DeepEqual(beforeLegacyReplay, f.importState()) {
		t.Fatal("legacy document-only receipt did not replay inertly", got)
	}
}
func TestMapImportApplyRechecksConflictsAndRollsBackAllWrites(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	first := f.previewImport(doc)
	f.applyImport(first, "initial")
	changed := first.Document
	changed.Entries[0].ExpectedRevision = 1
	changed.Entries[0].Entry.Title = "Import update"
	preview := f.previewImport(changed)
	manual := first.Document.Entries[0].Entry
	manual.Title = "Concurrent edit"
	id := f.importRecord(0).Mappings[0].EntryID
	expect(t, f.replace(id, "concurrent", 1, manual), 200)
	before := f.importState()
	stale := f.call("POST", f.importPath(), f.admin, "stale-import", projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256})
	expect(t, stale, 409)
	var failure struct {
		Error struct {
			Code    string
			Details struct {
				Conflicts int
				Items     []struct {
					SourceKey       string `json:"source_key"`
					Reason          string
					CurrentRevision int64 `json:"current_revision"`
				}
				HasMore bool `json:"has_more"`
			}
		}
	}
	decode(t, stale, &failure)
	details := failure.Error.Details
	if failure.Error.Code != "map_import_conflict" || details.Conflicts != 1 || details.HasMore || len(details.Items) != 1 || details.Items[0].SourceKey != changed.Entries[0].SourceKey || details.Items[0].Reason != "revision_changed" || details.Items[0].CurrentRevision != 2 || strings.Contains(stale.Body.String(), "Concurrent edit") {
		t.Fatal("stale apply did not publish bounded conflict metadata", stale.Body.String())
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("stale import partially wrote")
	}
	changed.Entries[0].ExpectedRevision = 2
	added := changed.Entries[0]
	added.SourceKey = "new-item"
	added.ExpectedRevision = 0
	changed.Entries = append(changed.Entries, added)
	preview = f.previewImport(changed)
	for _, table := range []string{"project_map_import_history", "project_map_import_approvals", "project_map_import_source_proofs"} {
		if _, err := f.store.DB().Exec("CREATE TRIGGER fail_import_write BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT,'synthetic import failure'); END"); err != nil {
			t.Fatal(err)
		}
		before = f.importState()
		expect(t, f.call("POST", f.importPath(), f.admin, "rollback-import", projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256}), 500)
		if !reflect.DeepEqual(before, f.importState()) {
			t.Fatalf("failed write to %s left partial map, provenance, events or receipt", table)
		}
		if _, err := f.store.DB().Exec(`DROP TRIGGER fail_import_write`); err != nil {
			t.Fatal(err)
		}
	}
	if result := f.applyImport(preview, "rollback-import"); result.Updated != 1 || result.Created != 1 {
		t.Fatal(result)
	}
	// Invalid kind and omitted retained phases are preview conflicts, not a path
	// around the original map mutation contracts.
	retained := preview.Document
	retained.Entries = append([]projectmap.ImportItem{}, retained.Entries[:1]...)
	retained.Entries[0].ExpectedRevision = 3
	retained.Entries[0].Entry.Phases = []projectmap.Phase{}
	conflict := f.previewImport(retained)
	if conflict.Ready || conflict.Plan[0].Reason != "map_contract_conflict" {
		t.Fatal("retained phases not enforced")
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMapImportProvenanceOnlyRevisionAndChangedKeyConflict(t *testing.T) {
	f := setup(t)
	first := f.previewImport(importDocument())
	initial := f.applyImport(first, "retained-key")
	original := f.importRecord(0)
	changed := first.Document
	changed.Source.Snapshot = "new selected snapshot"
	changed.Entries[0].Provenance.Uncertainty = "Later attribution, unchanged editorial content"
	preview := f.previewImport(changed)
	before := f.importState()
	expect(t, f.call("POST", f.importPath(), f.admin, "retained-key", projectmap.ImportApplyRequest{Document: preview.Document, PreviewSHA256: preview.PreviewSHA256}), 409)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("changed key reuse wrote state")
	}
	next := f.applyImport(preview, "provenance-only")
	if initial.Revision != 1 || next.Revision != 2 || next.Outcome != "imported" || next.Created != 0 || next.Updated != 0 || next.Unchanged != 1 {
		t.Fatal(next)
	}
	if entry := f.read(original.Mappings[0].EntryID); entry.Revision != 1 {
		t.Fatal("provenance edit pretended map change")
	}
	if f.importRecord(0).Mappings[0].SourceRevision != 2 || f.importRecord(1).Mappings[0].SourceRevision != 1 {
		t.Fatal("source history attribution moved")
	}
	oldWorker := f.worker
	f.worker = ""
	expect(t, f.call("GET", "/api/v1/projects/"+f.other+"/map/imports/selected-history", f.admin, "", nil), 404)
	f.worker = oldWorker
	expect(t, f.call("GET", f.importPath()+"s/selected-history", f.token, "", nil), 403)
	expect(t, f.call("GET", f.importPath()+"s/selected-history/history", f.reader, "", nil), 403)
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMapImportLaterNoOpRetainsManualEntryAuthor(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	f.applyImport(f.previewImport(doc), "original-author")
	id := f.importRecord(1).Mappings[0].EntryID
	manual := doc.Entries[0].Entry
	manual.Title = "Manual workstream edit"
	expect(t, f.replace(id, "manual-revision-two", 1, manual), http.StatusOK)
	capturedPath := f.base() + "/" + id + "/history/2"
	history := f.call("GET", capturedPath, f.reader, "", nil)
	expect(t, history, http.StatusOK)
	var original projectmap.Revision
	decode(t, history, &original)
	doc.Entries[0].ExpectedRevision = 2
	doc.Entries[0].Entry = manual
	for i, snapshot := range []string{"first provenance capture", "later provenance capture"} {
		doc.Source.Snapshot = snapshot
		preview := f.previewImport(doc)
		if !preview.Ready || preview.Plan[0].Action != "unchanged" {
			t.Fatal("ordinary manual revision was not eligible for a provenance capture", preview)
		}
		receipt := f.applyImport(preview, fmt.Sprintf("provenance-capture-%d", i))
		capture := f.importRecord(receipt.Revision)
		if receipt.Revision != int64(i+2) || receipt.Updated != 0 || receipt.Unchanged != 1 ||
			capture.Mappings[0].EntryRevision != original.Revision || capture.ActorID == original.ActorID {
			t.Fatal("the import reassigned a manual edit or rewrote its revision", receipt, capture)
		}
	}
	history = f.call("GET", capturedPath, f.reader, "", nil)
	expect(t, history, http.StatusOK)
	var retained projectmap.Revision
	decode(t, history, &retained)
	if !reflect.DeepEqual(retained, original) {
		t.Fatal("provenance copies altered the retained manual edit")
	}
	if err := f.validate(); err != nil {
		t.Fatal("the same manual and import history is valid in a full snapshot", err)
	}
}

func TestMapImportLatestUpdatedDocumentNewKeyIsNarrowNoOp(t *testing.T) {
	f := setup(t)
	first := f.previewImport(importDocument())
	f.applyImport(first, "first-import")
	doc := first.Document
	doc.Source.Snapshot = "positive-revision-update"
	doc.Entries[0].ExpectedRevision = 1
	doc.Entries[0].Entry.Title = "Approved update"
	updatedPreview := f.previewImport(doc)
	updated := f.applyImport(updatedPreview, "approved-update")
	if updated.Revision != 2 || updated.Updated != 1 {
		t.Fatal(updated)
	}
	before := f.importState()
	repeated := f.previewImport(updatedPreview.Document)
	if !repeated.Ready || repeated.Conflicts != 0 || repeated.Plan[0].Action != "unchanged" || repeated.Plan[0].Reason != "retained_document_unchanged" || repeated.Plan[0].CurrentRevision != 2 {
		t.Fatal("exact retained update was not reusable with a new key", repeated.Ready, repeated.Plan)
	}
	noOp := f.applyImport(repeated, "new-key-exact-update")
	if noOp.Outcome != "unchanged" || noOp.Revision != 2 || noOp.Created != 0 || noOp.Updated != 0 || noOp.Unchanged != 1 {
		t.Fatal(noOp)
	}
	after := f.importState()
	requireNewNoOpImportReceipt(t, f, before, after, repeated, "new-key-exact-update", noOp)
	delete(before, "receipts")
	delete(after, "receipts")
	if !reflect.DeepEqual(before, after) {
		t.Fatal("retained document retry duplicated domain state")
	}
	// Merely changing provenance/snapshot invalidates the exception: a stale
	// positive guard needs a new explicit current revision even for equal text.
	changed := updatedPreview.Document
	changed.Source.Snapshot = "different-approved-document"
	stale := f.previewImport(changed)
	if stale.Ready || stale.Plan[0].Reason != "revision_changed" {
		t.Fatal("changed stale document bypassed CAS")
	}
	id := f.importRecord(0).Mappings[0].EntryID
	manual := updatedPreview.Document.Entries[0].Entry
	manual.Title = "Manual later edit"
	expect(t, f.replace(id, "manual-later", 2, manual), 200)
	stale = f.previewImport(updatedPreview.Document)
	if stale.Ready || stale.Plan[0].Reason != "revision_changed" {
		t.Fatal("manual edit bypassed retained-document guard")
	}
	expect(t, f.call("POST", f.importPath(), f.admin, "manual-stale-apply", projectmap.ImportApplyRequest{Document: updatedPreview.Document, PreviewSHA256: updatedPreview.PreviewSHA256}), 409)
	// Editing back to identical content must not erase the newer manual revision.
	expect(t, f.replace(id, "manual-edit-back", 3, updatedPreview.Document.Entries[0].Entry), 200)
	stale = f.previewImport(updatedPreview.Document)
	if stale.Ready || stale.Plan[0].CurrentRevision != 4 || stale.Plan[0].Reason != "revision_changed" {
		t.Fatal("edit-back text equality bypassed revision guard")
	}
	expect(t, f.call("POST", f.importPath(), f.admin, "manual-back-stale-apply", projectmap.ImportApplyRequest{Document: updatedPreview.Document, PreviewSHA256: updatedPreview.PreviewSHA256}), 409)
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMapImportRetainedRetryRequiresEveryCapturedTarget(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	second := doc.Entries[0]
	second.SourceKey = "second-track"
	second.Entry.Title = "Second track"
	doc.Entries = append(doc.Entries, second)
	first := f.previewImport(doc)
	f.applyImport(first, "first")
	updated := first.Document
	updated.Source.Snapshot = "both-updated"
	for n := range updated.Entries {
		updated.Entries[n].ExpectedRevision = 1
		updated.Entries[n].Entry.Title = fmt.Sprintf("Updated track %d", n)
	}
	preview := f.previewImport(updated)
	f.applyImport(preview, "both-update")
	repeated := f.previewImport(preview.Document)
	if !repeated.Ready || repeated.Plan[0].Reason != "retained_document_unchanged" || repeated.Plan[1].Reason != "retained_document_unchanged" {
		t.Fatal("whole retained retry not admitted")
	}
	record := f.importRecord(0)
	manual := preview.Document.Entries[1].Entry
	manual.Title = "Manual second track"
	expect(t, f.replace(record.Mappings[1].EntryID, "manual-second", 2, manual), 200)
	repeated = f.previewImport(preview.Document)
	if repeated.Ready || repeated.Conflicts != 2 || repeated.Plan[0].Reason != "revision_changed" || repeated.Plan[1].Reason != "revision_changed" {
		t.Fatal("one changed target partially widened stale guards")
	}
}

func TestMapImportHistoryDistinguishesMissingCurrentPointer(t *testing.T) {
	f := setup(t)
	path := f.importPath() + "s/selected-history"
	expect(t, f.call("GET", path+"/history", f.admin, "", nil), 404)
	f.applyImport(f.previewImport(importDocument()), "history-pointer")
	expect(t, f.call("GET", path+"/history", f.admin, "", nil), 200)
	// Simulate a damaged retained database, not a normal cascading deletion.
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	result, damageErr := conn.ExecContext(t.Context(), `DELETE FROM project_map_import_sources WHERE project_id=? AND source_key=?`, f.project, "selected-history")
	_, restoreErr := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`)
	closeErr := conn.Close()
	if damageErr != nil || restoreErr != nil || closeErr != nil {
		t.Fatal("damage fixture and restore foreign-key enforcement", damageErr, restoreErr, closeErr)
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		t.Fatal("fixture must remove exactly the source pointer", rows, err)
	}
	for _, suffix := range []string{"", "/history"} {
		got := f.call("GET", path+suffix, f.admin, "", nil)
		expect(t, got, 503)
		if !strings.Contains(got.Body.String(), `"storage_unavailable"`) {
			t.Fatalf("wrong error for %q: %s", suffix, got.Body)
		}
	}
	expect(t, f.call("GET", path+"/history/1", f.admin, "", nil), 200)
}

func TestMapImportDoesNotRecreateKeyWithSurvivingCatalog(t *testing.T) {
	f := setup(t)
	original := f.previewImport(importDocument())
	f.applyImport(original, "existing-catalog")
	next := importDocument()
	next.Source.Snapshot = "new-snapshot"
	next.Entries = next.Entries[:1]
	next.Entries[0].SourceKey = "new-entry-key"
	prepared := f.previewImport(next)
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	_, pointerErr := conn.ExecContext(t.Context(), `DELETE FROM project_map_import_sources WHERE project_id=? AND source_key=?`, f.project, next.Source.Key)
	_, historyErr := conn.ExecContext(t.Context(), `DELETE FROM project_map_import_history WHERE project_id=? AND source_key=?`, f.project, next.Source.Key)
	// Leave only catalog facts as witnesses; a retained source proof would
	// mask whether this test exercises the catalog fallback.
	_, proofErr := conn.ExecContext(t.Context(), `DELETE FROM project_map_import_source_proofs WHERE project_id=? AND source_key=?`, f.project, next.Source.Key)
	_, fkErr := conn.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`)
	if closeErr := conn.Close(); pointerErr != nil || historyErr != nil || proofErr != nil || fkErr != nil || closeErr != nil {
		t.Fatal("damage fixture and restore integrity", pointerErr, historyErr, proofErr, fkErr, closeErr)
	}
	before := f.importState()
	expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", next), 503)
	expect(t, f.call("POST", f.importPath(), f.admin, "reject-recreate",
		projectmap.ImportApplyRequest{Document: prepared.Document, PreviewSHA256: prepared.PreviewSHA256}), 503)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("catalog-only source was recreated")
	}
	next.Source.Key = "genuinely-new-source"
	if fresh := f.previewImport(next); !fresh.Ready {
		t.Fatal("source with no retained authority was refused", fresh)
	}
}

func TestMapImportPreviewRejectsLossyCollectionTimestamp(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	doc.Source.CollectedAt = "2026-10-17T00:00:00.123456789Z"
	want := f.previewImport(doc)
	if want.Document.Source.CollectedAt != doc.Source.CollectedAt {
		t.Fatalf("exact nanoseconds not retained: %q", want.Document.Source.CollectedAt)
	}
	for _, stamp := range []string{"2026-10-17T13:00:00.123456789+13:00", "2026-10-17T00:00:00.123456789000Z", "2026-10-17T13:00:00,123456789000+13:00"} {
		doc.Source.CollectedAt = stamp
		got := f.previewImport(doc)
		if got.Document.Source.CollectedAt != want.Document.Source.CollectedAt || got.PreviewSHA256 != want.PreviewSHA256 {
			t.Fatalf("equivalent timestamp changed preview: %s", stamp)
		}
	}
	for _, stamp := range []string{"2026-10-17T00:00:00.1234567891Z", "2026-10-17T13:00:00,12345678901+13:00"} {
		t.Run(stamp, func(t *testing.T) {
			doc := doc
			doc.Source.CollectedAt = stamp
			expect(t, f.call("POST", f.importPath()+"/preview", f.admin, "", doc), 400)
		})
	}
}

// Literal normalized predecessor Test fixture: zero position was not a wire
// field, and text used Go's standard HTML escapes on both digest paths.
func predecessorImportDocument(fractional bool) json.RawMessage {
	const document = `{"version":1,"source":{"key":"selected-history","repository_id":1,"kind":"prepared","snapshot":"snapshot-one","collected_at":"2026-10-17T00:00:00Z","transformation_version":1,"scope":"Two deliberately selected sources"},"entries":[{"source_key":"track-one","expected_revision":0,"entry":{"kind":"workstream","title":"Selected track","description":"private description\n\t\u003cliteral\u003e","state":"editorial custom state","where":"where","next":"next","trigger":"","phases":[{"id":"phase_one","name":"Phase One","state":"in progress","archived":false},{"id":"phase_two","name":"Phase Two","state":"","archived":false}],"links":[{"label":"reference","url":"https://example.test/private?q=1\u0026x=2"}],"archived":false},"provenance":{"references":["https://example.invalid/source#section"],"inferred":true,"confidence":"medium","uncertainty":"Private inferred proposal, not verified completion \u003cliteral\u003e"}}]}`
	if fractional {
		return json.RawMessage(strings.Replace(document, "2026-10-17T00:00:00Z", "2026-10-17T00:00:00.123456789Z", 1))
	}
	return json.RawMessage(document)
}

func TestLegacyMapImportReplayBindsPreviewAndCannotStartWrite(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	doc.Source.CollectedAt = "2026-10-17T00:00:00.123456789Z"
	preview := f.previewImport(doc)
	receipt := f.applyImport(preview, "pre-precision-apply")
	// These are the exact v1 fingerprint fields, independent of current code.
	var principal string
	if err := f.store.DB().QueryRow(`SELECT principal_id FROM credentials WHERE is_admin=1`).Scan(&principal); err != nil {
		t.Fatal(err)
	}
	fields := struct {
		Domain    string          `json:"domain"`
		Instance  string          `json:"instance"`
		Project   string          `json:"project"`
		Principal string          `json:"principal"`
		Worker    string          `json:"worker"`
		Document  json.RawMessage `json:"document"`
	}{"firecontroller.map-import.preview/v1", f.store.InstanceID(), f.project, principal, f.worker, predecessorImportDocument(true)}
	legacy, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	originalFingerprint := fmt.Sprintf("%x", sha256.Sum256(legacy))
	request, err := json.Marshal(struct {
		Request json.RawMessage
		Worker  string
	}{predecessorImportDocument(true), f.worker})
	if err != nil {
		t.Fatal(err)
	}
	const predecessorReceipt = `{"source_key":"selected-history","revision":1,"outcome":"imported","created":1,"updated":0,"unchanged":0}`
	result, err := f.store.DB().ExecContext(t.Context(), `UPDATE receipts SET fingerprint=?,response_json=? WHERE operation='map.import.apply' AND key='pre-precision-apply'`, fmt.Sprintf("%x", sha256.Sum256(request)), predecessorReceipt)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("historical wire receipt fixture count=%d: %v", n, err)
	}
	doc.Source.CollectedAt = "2026-10-17T00:00:00.1234567891Z"
	retry := projectmap.ImportApplyRequest{Document: doc, PreviewSHA256: originalFingerprint}
	before := f.importState()
	got := f.call("POST", f.importPath(), f.admin, "pre-precision-apply", retry)
	expect(t, got, 200)
	if strings.TrimSpace(got.Body.String()) != predecessorReceipt {
		t.Fatalf("historical receipt response did not retain predecessor bytes: %s", got.Body.String())
	}
	var recovered projectmap.ImportReceipt
	decode(t, got, &recovered)
	if recovered != receipt {
		t.Fatal(recovered, receipt)
	}
	expect(t, f.call("POST", f.importPath(), f.admin, "never-committed", retry), 400)
	retry.PreviewSHA256 = strings.Repeat("a", 64)
	expect(t, f.call("POST", f.importPath(), f.admin, "pre-precision-apply", retry), 409)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("lookup-only path changed application state")
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE receipts SET response_json=? WHERE operation='map.import.apply' AND key='pre-precision-apply'`, strings.Replace(predecessorReceipt, "selected-history", "different-source", 1)); err != nil {
		t.Fatal(err)
	}
	retry.PreviewSHA256 = originalFingerprint
	damaged := f.importState()
	expect(t, f.call("POST", f.importPath(), f.admin, "pre-precision-apply", retry), 503)
	if !reflect.DeepEqual(damaged, f.importState()) {
		t.Fatal("invalid legacy receipt changed retained state")
	}
}

func TestMapImportApplyRollsBackOnReceiptStorageFailure(t *testing.T) {
	f := setup(t)
	doc := importDocument()
	preview := f.previewImport(doc)
	db := f.store.DB()
	if _, err := db.Exec(`CREATE TRIGGER fail_import_receipt BEFORE INSERT ON receipts
		WHEN NEW.operation='map.import.apply'
		BEGIN SELECT RAISE(ABORT,'synthetic receipt write failure'); END`); err != nil {
		t.Fatal(err)
	}
	before := f.importState()
	const key = "import-receipt-write-rollback"
	expect(t, f.call("POST", f.importPath(), f.admin, key, projectmap.ImportApplyRequest{
		Document: preview.Document, PreviewSHA256: preview.PreviewSHA256,
	}), http.StatusInternalServerError)
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("receipt storage failure left partial map, provenance, events or receipt")
	}
	if _, err := db.Exec(`DROP TRIGGER fail_import_receipt`); err != nil {
		t.Fatal(err)
	}
	if receipt := f.applyImport(preview, key); receipt.Revision != 1 || receipt.Created != 1 {
		t.Fatal("same import could not be retried after receipt storage recovered", receipt)
	}
}
