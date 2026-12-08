package presentation_test

import (
	"bytes"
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
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/presentation"
	"github.com/benhook1013/FireController/internal/presentationmodel"
	"github.com/benhook1013/FireController/internal/server"
	"modernc.org/sqlite"
)

type fixture struct {
	t                                                 *testing.T
	store                                             *core.Store
	mux                                               *http.ServeMux
	dir, admin, project, other, token, reader, worker string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	return setupPresentationEncoding(t, "")
}

func setupPresentationEncoding(t *testing.T, encoding string) *fixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if encoding != "" {
		path := filepath.Join(dir, "firecontroller.sqlite")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, initErr := db.ExecContext(t.Context(), "PRAGMA encoding='"+encoding+"'; CREATE TABLE fixture_encoding(x); DROP TABLE fixture_encoding")
		if err := errors.Join(initErr, db.Close()); err != nil {
			t.Fatal(err)
		}
	}

	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err = jobs.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if err = presentation.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, dir: dir, store: store, admin: strings.TrimSpace(string(token))}
	f.mount()
	f.project = f.newProject("one")
	f.other = f.newProject("two")
	f.token = f.grant("writer", "read", "write")
	f.reader = f.grant("reader", "read")
	w := f.call("POST", "/api/v1/projects/"+f.project+"/workers", f.admin, "worker", map[string]string{"name": "worker"})
	expect(t, w, 200)
	var v struct {
		ID string `json:"id"`
	}
	decode(t, w, &v)
	f.worker = v.ID
	return f
}
func (f *fixture) mount() {
	mux := http.NewServeMux()
	mux.Handle("/", server.New(f.store, server.WithRepositoryResolver(func(_ context.Context, name string) (server.RepositoryIdentity, error) {
		id := int64(1)
		if strings.HasSuffix(name, "two") {
			id = 2
		}
		return server.RepositoryIdentity{ID: id, FullName: name}, nil
	})))
	jobs.Register(mux, f.store)
	presentation.Register(mux, f.store)
	f.mux = mux
}
func (f *fixture) call(method, path, token, key string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var raw []byte
	var err error
	if body != nil {
		raw, err = json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
	}
	return f.raw(method, path, token, key, raw)
}
func (f *fixture) raw(method, path, token, key string, raw []byte) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	if f.worker != "" {
		r.Header.Set("X-FC-Worker", f.worker)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}
func (f *fixture) newProject(name string) string {
	w := f.call("POST", "/api/v1/projects", f.admin, "project-"+name, map[string]string{"name": name, "repository": "owner/" + name})
	expect(f.t, w, 200)
	var v struct {
		ID string `json:"id"`
	}
	decode(f.t, w, &v)
	return v.ID
}
func (f *fixture) grant(token string, permissions ...string) string {
	sum := sha256.Sum256([]byte(token))
	w := f.call("POST", "/api/v1/projects/"+f.project+"/credentials", f.admin, "grant-"+token, map[string]any{"token_sha256": hex.EncodeToString(sum[:]), "permissions": permissions})
	expect(f.t, w, 200)
	return token
}
func (f *fixture) base() string { return "/api/v1/projects/" + f.project + "/presentation" }
func expect(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status%d want%d: %s", w.Code, status, w.Body.String())
	}
}
func decode(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatal(err)
	}
}
func (f *fixture) replace(key string, rev int64, name string) *httptest.ResponseRecorder {
	return f.call("PUT", f.base(), f.admin, key, map[string]any{"expected_revision": rev, "presentation": map[string]any{"name": name}})
}
func (f *fixture) read() presentation.Snapshot {
	w := f.call("GET", f.base(), f.reader, "", nil)
	expect(f.t, w, 200)
	var s presentation.Snapshot
	decode(f.t, w, &s)
	return s
}
func (f *fixture) counts() []int64 {
	out := make([]int64, 4)
	for i, table := range []string{"project_presentations", "project_presentation_history", "events", "receipts"} {
		if err := f.store.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&out[i]); err != nil {
			f.t.Fatal(err)
		}
	}
	return out
}
func (f *fixture) validate() error {
	tx, e := f.store.DB().BeginTx(f.t.Context(), &sql.TxOptions{ReadOnly: true})
	if e != nil {
		f.t.Fatal(e)
	}
	defer tx.Rollback()
	return presentation.ValidateSnapshot(f.t.Context(), tx)
}
func TestPresentationUTF8BudgetInRetainedSQLiteEncodings(t *testing.T) {
	for _, encoding := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			f := setupPresentationEncoding(t, encoding)
			var effectiveEncoding string
			if err := f.store.DB().QueryRowContext(t.Context(), "PRAGMA encoding").Scan(&effectiveEncoding); err != nil {
				t.Fatal(err)
			}
			if !strings.EqualFold(effectiveEncoding, encoding) {
				t.Fatalf("SQLite reopened as %q, want %q", effectiveEncoding, encoding)
			}
			// A large but ordinary appearance configuration: twelve release
			// groups with valid, distinct pull numbers and descriptive names.
			config := presentationmodel.Config{Name: "Release planning – Kōwhai"}
			for group := range 12 {
				entry := presentationmodel.ReviewGroup{Title: fmt.Sprintf("Release %02d: %s", group+1,
					"Scheduled integration, acceptance checks, project rollout and the corresponding pull requests")}
				for item := range 75 {
					entry.PullNumbers = append(entry.PullNumbers, int64(10_000_000+group*75+item))
				}
				config.ReviewGroups = append(config.ReviewGroups, entry)
			}
			want, err := presentationmodel.Normalize(config)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(want)
			if err != nil || len(raw) <= 9<<10 || len(raw) > presentationmodel.MaxConfigBytes {
				t.Fatalf("expected a valid long UTF-8 configuration: bytes=%d err=%v", len(raw), err)
			}
			expect(t, f.call("PUT", f.base(), f.admin, "release-groups", map[string]any{
				"expected_revision": 0, "presentation": want,
			}), 200)
			var stored int
			if err := f.store.DB().QueryRowContext(t.Context(), `SELECT length(CAST(state_json AS BLOB))
 FROM project_presentations WHERE project_id=?`, f.project).Scan(&stored); err != nil ||
				(encoding != "UTF-8" && stored <= 18<<10) {
				t.Fatalf("did not exercise UTF-16 storage prefilter: size=%d err=%v", stored, err)
			}
			current := f.read().Presentation
			if current.Revision != 1 || !reflect.DeepEqual(current.Config(), want) {
				t.Fatal("current presentation lost exact release groups")
			}
			w := f.call("GET", f.base()+"/history/1", f.reader, "", nil)
			expect(t, w, 200)
			var history presentation.Revision
			decode(t, w, &history)
			if !reflect.DeepEqual(history.State, current) {
				t.Fatal("revision response changed the saved state")
			}
			if err := f.validate(); err != nil {
				t.Fatalf("snapshot rejected a supported canonical configuration: %v", err)
			}
			expect(t, f.replace("clear-release-groups", 1, config.Name), 200)
			if next := f.read().Presentation; next.Revision != 2 || next.ReviewGroups != nil {
				t.Fatal("administrator could not modify the configured presentation")
			}
			if err := f.validate(); err != nil {
				t.Fatalf("snapshot rejected the retained long revision: %v", err)
			}
		})
	}
}

func TestPresentationLifecycleReplayHistoryAndRestart(t *testing.T) {
	f := setup(t)
	before := f.counts()
	s := f.read()
	if s.Presentation.Revision != 0 || s.Presentation.Name != "one" || s.Presentation.UpdatedAt != "" || s.EventCursor == "" {
		t.Fatalf("implicit %#v", s)
	}
	if got := f.counts(); !reflect.DeepEqual(before, got) {
		t.Fatal("read allocated", before, got)
	}
	// A default replacement is a receipt-only no-op at revision zero.
	w := f.replace("noop-zero", 0, "one")
	expect(t, w, 200)
	if !strings.Contains(w.Body.String(), `"outcome":"unchanged"`) {
		t.Fatal(w.Body.String())
	}
	after := f.counts()
	if after[0] != 0 || after[1] != 0 || after[2] != before[2] || after[3] != before[3]+1 {
		t.Fatal("noop effects", after)
	}
	initialCursor := s.EventCursor
	first := f.replace("first", 0, "  Renamed <literal>  ")
	expect(t, first, 200)
	firstReceipt := first.Body.String()
	s = f.read()
	if s.Presentation.Revision != 1 || s.Presentation.Name != "Renamed <literal>" || s.EventCursor == "" || s.EventCursor == initialCursor {
		t.Fatal(s)
	}
	var name string
	if err := f.store.DB().QueryRow(`SELECT name FROM projects WHERE id=?`, f.project).Scan(&name); err != nil || name != s.Presentation.Name {
		t.Fatal("name mismatch", err)
	}
	expect(t, f.replace("second", 1, "Second"), 200)
	expect(t, f.replace("stale", 1, "Third"), 409)
	before = f.counts()
	retry := f.replace("first", 0, "  Renamed <literal>  ")
	expect(t, retry, 200)
	if retry.Body.String() != firstReceipt || !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("replay changed historical receipt or state")
	}
	expect(t, f.replace("first", 0, "changed"), 409)
	expect(t, f.replace("noop-two", 2, "Second"), 200)
	if f.read().Presentation.Revision != 2 {
		t.Fatal("noop bumped revision")
	}
	w = f.call("GET", f.base()+"/history?limit=1", f.reader, "", nil)
	expect(t, w, 200)
	var page presentation.Page
	decode(t, w, &page)
	if len(page.Items) != 1 || page.Items[0].Revision != 2 || !page.HasMore || page.Cursor == "" {
		t.Fatal(page)
	}
	next := f.call("GET", f.base()+"/history?limit=1&cursor="+url.QueryEscape(page.Cursor), f.reader, "", nil)
	expect(t, next, 200)
	decode(t, next, &page)
	if len(page.Items) != 1 || page.Items[0].Revision != 1 || page.HasMore {
		t.Fatal(page)
	}
	w = f.call("GET", f.base()+"/history/1", f.reader, "", nil)
	expect(t, w, 200)
	var old presentation.Revision
	decode(t, w, &old)
	if old.State.Name != "Renamed <literal>" || old.ActorID == "" || old.CreatedAt != old.State.UpdatedAt {
		t.Fatal(old)
	}
	expect(t, f.call("GET", f.base()+"/history/0", f.reader, "", nil), 400)
	expect(t, f.call("GET", f.base()+"/history/3", f.reader, "", nil), 404)
	if e := f.validate(); e != nil {
		t.Fatal(e)
	}
	if e := f.store.Close(); e != nil {
		t.Fatal(e)
	}
	var err error
	f.store, err = core.Open(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	f.mount()
	if f.read().Presentation.Revision != 2 {
		t.Fatal("restart lost state")
	}
	retry = f.replace("first", 0, "  Renamed <literal>  ")
	expect(t, retry, 200)
	if retry.Body.String() != firstReceipt {
		t.Fatal("restart replay changed")
	}
	if e := f.validate(); e != nil {
		t.Fatal(e)
	}
}
func TestPresentationAuthStrictRequestAndAtomicFailure(t *testing.T) {
	f := setup(t)
	request := map[string]any{"expected_revision": 0, "presentation": map[string]string{"name": "Renamed"}}
	expect(t, f.call("PUT", f.base(), f.token, "writer", request), 403)
	expect(t, f.call("PUT", f.base(), f.reader, "reader", request), 403)
	worker := f.worker
	f.worker = ""
	expect(t, f.call("PUT", f.base(), f.admin, "no-worker", request), 400)
	f.worker = worker
	before := f.counts()
	for i, raw := range []string{`{}`, `{"expected_revision":0}`, `{"expected_revision":0,"presentation":{"name":"a","name":"b"}}`, `{"expected_revision":0,"presentation":{"name":"a","\u006eame":"b"}}`, `{"expected_revision":0,"presentation":{"name":"a","headings":null}}`, `{"expected_revision":0,"presentation":{"name":"a","extra":true}}`, `{"expected_revision":0,"presentation":{"name":"a","headings":{"extra":"value"}}}`, `{"expected_revision":0,"presentation":{"name":}}`, `{"expected_revision":null,"presentation":{"name":"a"}}`, `{"expected_revision":-1,"presentation":{"name":"a"}}`, `{"expected_revision":9223372036854775807,"presentation":{"name":"a"}}`, `{"expected_revision":0,"presentation":null}`, `{"expected_revision":0,"presentation":{"name":"a","theme":null}}`, `{"expected_revision":0,"presentation":{"name":"a","brand_name":""}}`, `{"expected_revision":0,"presentation":{"name":"a","theme":{"canvas_text":"#e8e7e4"}}}`, `{"expected_revision":0,"presentation":{"name":"a","headings":{"jobs":"\ud800"}}}`, `{"expected_revision":0,"presentation":{"name":"a"},"other":1}`} {
		expect(t, f.raw("PUT", f.base(), f.admin, fmt.Sprint("bad", i), []byte(raw)), 400)
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("invalid input wrote")
	}
	if _, e := f.store.DB().Exec(`CREATE TRIGGER fail_presentation_event BEFORE INSERT ON events WHEN NEW.event_type='project.presentation_changed' BEGIN SELECT RAISE(ABORT,'fixture'); END`); e != nil {
		t.Fatal(e)
	}
	expect(t, f.replace("fault", 0, "Changed"), 500)
	if !reflect.DeepEqual(before, f.counts()) || f.read().Presentation.Name != "one" {
		t.Fatal("transaction failed atomicity")
	}
	if _, e := f.store.DB().Exec(`DROP TRIGGER fail_presentation_event`); e != nil {
		t.Fatal(e)
	}
	expect(t, f.replace("fault", 0, "Changed"), 200)
	// Current authorization is authoritative even for an exact accepted key.
	hash := sha256.Sum256([]byte(f.admin))
	if _, e := f.store.DB().Exec(`UPDATE credentials SET is_admin=0 WHERE token_sha256=?`, hex.EncodeToString(hash[:])); e != nil {
		t.Fatal(e)
	}
	before = f.counts()
	expect(t, f.replace("fault", 0, "Changed"), 403)
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("unauthorized replay wrote")
	}
}
func TestPresentationCASAndCursorIsolation(t *testing.T) {
	f := setup(t)
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for _, name := range []string{"A", "B"} {
		wg.Add(1)
		go func(name string) { defer wg.Done(); codes <- f.replace(name, 0, name).Code }(name)
	}
	wg.Wait()
	close(codes)
	success, conflicts := 0, 0
	for c := range codes {
		if c == 200 {
			success++
		} else if c == 409 {
			conflicts++
		} else {
			t.Fatal(c)
		}
	}
	if success != 1 || conflicts != 1 || f.read().Presentation.Revision != 1 {
		t.Fatal("CAS", success, conflicts)
	}
	expect(t, f.replace("next", 1, "Next"), 200)
	w := f.call("GET", f.base()+"/history?limit=1", f.admin, "", nil)
	expect(t, w, 200)
	var page presentation.Page
	decode(t, w, &page)
	expect(t, f.call("GET", f.base()+"/history?limit=1&cursor="+url.QueryEscape(page.Cursor), f.reader, "", nil), 400)
	worker := f.worker
	f.worker = ""
	expect(t, f.call("GET", "/api/v1/projects/"+f.other+"/presentation/history?cursor="+url.QueryEscape(page.Cursor), f.admin, "", nil), 400)
	f.worker = worker
	expect(t, f.call("GET", "/api/v1/projects/"+f.other+"/presentation", f.reader, "", nil), 403)
	for _, suffix := range []string{"?x=1", "/history?limit=0", "/history?limit=1&limit=2"} {
		expect(t, f.call("GET", f.base()+suffix, f.reader, "", nil), 400)
	}
}
func TestPresentationSnapshotCorruptionAndClockIndependentHistory(t *testing.T) {
	for _, kind := range []string{"name", "missing-history", "current-json", "history-json", "history-actor", "history-time", "history-gap", "orphan"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t)
			expect(t, f.replace("first", 0, "First"), 200)
			expect(t, f.replace("second", 1, "Second"), 200)
			var q string
			switch kind {
			case "name":
				q = `UPDATE projects SET name='Mismatch' WHERE id=?`
			case "missing-history":
				q = `DELETE FROM project_presentation_history WHERE project_id=? AND revision=1`
			case "current-json":
				q = `UPDATE project_presentations SET state_json='{}' WHERE project_id=?`
			case "history-json":
				q = `UPDATE project_presentation_history SET state_json='{}' WHERE project_id=? AND revision=1`
			case "history-actor":
				q = `UPDATE project_presentation_history SET actor_id='' WHERE project_id=? AND revision=1`
			case "history-time":
				q = `UPDATE project_presentation_history SET created_at='bad' WHERE project_id=? AND revision=1`
			case "history-gap":
				q = `UPDATE project_presentation_history SET revision=4 WHERE project_id=? AND revision=1`
			case "orphan":
				conn, e := f.store.DB().Conn(t.Context())
				if e != nil {
					t.Fatal(e)
				}
				if _, e = conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF`); e != nil {
					t.Fatal(e)
				}
				if _, e = conn.ExecContext(t.Context(), `UPDATE project_presentation_history SET project_id='missing_project' WHERE project_id=? AND revision=1`, f.project); e != nil {
					t.Fatal(e)
				}
				if _, e = conn.ExecContext(t.Context(), `PRAGMA foreign_keys=ON`); e != nil {
					t.Fatal(e)
				}
				conn.Close()
				if e = f.validate(); e == nil {
					t.Fatal("orphan accepted")
				}
				return
			}
			if _, e := f.store.DB().Exec(q, f.project); e != nil {
				t.Fatal(e)
			}
			if e := f.validate(); e == nil {
				t.Fatal("corruption accepted")
			}
		})
	}
	f := setup(t)
	expect(t, f.replace("first", 0, "First"), 200)
	// Retained timestamps are structural facts; revision, not wall time, orders history.
	var raw string
	if e := f.store.DB().QueryRow(`SELECT state_json FROM project_presentations WHERE project_id=?`, f.project).Scan(&raw); e != nil {
		t.Fatal(e)
	}
	var s presentation.State
	if e := json.Unmarshal([]byte(raw), &s); e != nil {
		t.Fatal(e)
	}
	s.UpdatedAt = "2099-01-01T00:00:00.000000000Z"
	b, _ := json.Marshal(s)
	if _, e := f.store.DB().Exec(`UPDATE project_presentations SET state_json=? WHERE project_id=?`, string(b), f.project); e != nil {
		t.Fatal(e)
	}
	if _, e := f.store.DB().Exec(`UPDATE project_presentation_history SET state_json=?,created_at=? WHERE project_id=?`, string(b), s.UpdatedAt, f.project); e != nil {
		t.Fatal(e)
	}
	if e := f.validate(); e != nil {
		t.Fatal(e)
	}
	expect(t, f.replace("second", 1, "Second"), 200)
	if e := f.validate(); e != nil {
		t.Fatal("clock order was imposed", e)
	}
}
func TestPresentationFullReplacementAndQuietBoundedReads(t *testing.T) {
	f := setup(t)
	config := map[string]any{"name": " one ", "brand_name": " Literal <brand> ", "tagline": " Team workspace ", "headings": map[string]string{"jobs": " Work <script> ", "hero_description": "Text & context"}, "theme": map[string]string{"canvas_text": "#00000A"}}
	w := f.call("PUT", f.base(), f.admin, "configured", map[string]any{"expected_revision": 0, "presentation": config})
	expect(t, w, 200)
	s := f.read()
	if s.Presentation.BrandName != "Literal <brand>" || s.Presentation.Headings["jobs"] != "Work <script>" || s.Presentation.Theme["canvas_text"] != "#00000a" {
		t.Fatal(s)
	}
	if len(w.Body.Bytes()) > 512 || strings.Contains(w.Body.String(), "brand") {
		t.Fatal("receipt echoed config")
	}
	before := f.counts()
	for range 3 {
		f.read()
		expect(t, f.call("GET", f.base()+"/history", f.reader, "", nil), 200)
		expect(t, f.call("GET", f.base()+"/history/1", f.reader, "", nil), 200)
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("reads wrote")
	}
	// Omitted overrides clear on full replacement; the retained revision is frozen.
	expect(t, f.replace("reset", 1, "one"), 200)
	s = f.read()
	if len(s.Presentation.Headings) != 0 || len(s.Presentation.Theme) != 0 || s.Presentation.BrandName != "FireController" || s.Presentation.Tagline != "Project workspace" {
		t.Fatal(s)
	}
	w = f.call("GET", f.base()+"/history/1", f.reader, "", nil)
	expect(t, w, 200)
	if !strings.Contains(w.Body.String(), `Literal \u003cbrand\u003e`) {
		t.Fatal("historical literal not retained", w.Body.String())
	}
	var payload string
	if e := f.store.DB().QueryRow(`SELECT payload_json FROM events WHERE project_id=? AND event_type='project.presentation_changed' ORDER BY sequence DESC LIMIT 1`, f.project).Scan(&payload); e != nil {
		t.Fatal(e)
	}
	if payload != `{"project_id":"`+f.project+`"}` {
		t.Fatal("noncompact event", payload)
	}
	// Context cancellation must not produce a receipt, event, history or rename.
	before = f.counts()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequest("PUT", f.base(), strings.NewReader(`{"expected_revision":2,"presentation":{"name":"cancelled"}}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	r.Header.Set("X-FC-Worker", f.worker)
	r.Header.Set("Idempotency-Key", "cancelled")
	w = httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	if w.Code == 200 || !reflect.DeepEqual(before, f.counts()) || f.read().Presentation.Name != "one" {
		t.Fatal("cancelled write took effect")
	}
}

func TestPresentationExplicitRepairOfRetainedInvalidProjectName(t *testing.T) {
	f := setup(t)
	legacyName := "Retained\nproject\tname"
	if _, err := f.store.DB().Exec(`UPDATE projects SET name=? WHERE id=?`, legacyName, f.project); err != nil {
		t.Fatal(err)
	}
	before := f.counts()
	initial := f.read()
	if initial.Presentation.Revision != 0 || initial.Presentation.Name != legacyName || initial.Presentation.UpdatedAt != "" || initial.Presentation.BrandName != "FireController" || initial.Presentation.Tagline != "Project workspace" || initial.Presentation.Headings == nil || initial.Presentation.Theme == nil || len(initial.Presentation.Headings) != 0 || len(initial.Presentation.Theme) != 0 {
		t.Fatal("implicit retained state was fabricated or changed", initial)
	}
	var storedName string
	if err := f.store.DB().QueryRow(`SELECT name FROM projects WHERE id=?`, f.project).Scan(&storedName); err != nil || storedName != legacyName || !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("read changed retained name or allocated rows", err)
	}
	// Invalid replacements and nonadministrators cannot repair or create state.
	expect(t, f.replace("invalid-repair", 0, "Still\ninvalid"), 400)
	validBody := map[string]any{"expected_revision": 0, "presentation": map[string]any{"name": "Repaired project"}}
	expect(t, f.call("PUT", f.base(), f.token, "writer-repair", validBody), 403)
	expect(t, f.call("PUT", f.base(), f.reader, "reader-repair", validBody), 403)
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("refused repair mutated state")
	}
	// The repair commits only a real revision1, with all normal atomic effects.
	first := f.replace("repair-retained-name", 0, "Repaired project")
	expect(t, first, 200)
	var receipt presentation.Receipt
	decode(t, first, &receipt)
	repaired := f.read()
	if receipt.ProjectID != f.project || receipt.Revision != 1 || receipt.Outcome != "updated" || repaired.Presentation.Revision != 1 || repaired.Presentation.Name != "Repaired project" || repaired.EventCursor == initial.EventCursor {
		t.Fatal("repair receipt/state/watermark disagree", receipt, repaired)
	}
	if err := f.store.DB().QueryRow(`SELECT name FROM projects WHERE id=?`, f.project).Scan(&storedName); err != nil || storedName != "Repaired project" {
		t.Fatal("canonical name not repaired", err)
	}
	after := f.counts()
	if after[0] != before[0]+1 || after[1] != before[1]+1 || after[2] != before[2]+1 || after[3] != before[3]+1 {
		t.Fatal("repair lost atomic history/event/receipt", before, after)
	}
	history := f.call("GET", f.base()+"/history/1", f.reader, "", nil)
	expect(t, history, 200)
	var revision presentation.Revision
	decode(t, history, &revision)
	if revision.Revision != 1 || !reflect.DeepEqual(revision.State, repaired.Presentation) {
		t.Fatal("repair did not freeze valid first revision", revision)
	}
	if err := f.validate(); err != nil {
		t.Fatal("repaired snapshot invalid", err)
	}
	// Exact old-key replay survives later edits without rewriting their state.
	expect(t, f.replace("later-name", 1, "Later project"), 200)
	before = f.counts()
	replay := f.replace("repair-retained-name", 0, "Repaired project")
	expect(t, replay, 200)
	if !bytes.Equal(first.Body.Bytes(), replay.Body.Bytes()) || !reflect.DeepEqual(before, f.counts()) || f.read().Presentation.Name != "Later project" {
		t.Fatal("repair replay changed receipt or later state")
	}
}

func TestReviewGroupPresentationHistoryReplayAndProjectIsolation(t *testing.T) {
	f := setup(t)
	request := map[string]any{"expected_revision": 0, "presentation": map[string]any{"name": "one", "review_groups": []map[string]any{{"title": "Foundation", "pull_numbers": []int64{1, 2}}}}}
	first := f.call("PUT", f.base(), f.admin, "groups", request)
	expect(t, first, 200)
	state := f.read().Presentation
	if state.Revision != 1 || len(state.ReviewGroups) != 1 || state.ReviewGroups[0].Title != "Foundation" {
		t.Fatal(state)
	}
	before := f.counts()
	replay := f.call("PUT", f.base(), f.admin, "groups", request)
	expect(t, replay, 200)
	if !bytes.Equal(first.Body.Bytes(), replay.Body.Bytes()) {
		t.Fatal("review group replay changed the original receipt")
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("replay added effects")
	}
	worker := f.worker
	f.worker = ""
	other := f.call("GET", "/api/v1/projects/"+f.other+"/presentation", f.admin, "", nil)
	f.worker = worker
	expect(t, other, 200)
	var isolated presentation.Snapshot
	decode(t, other, &isolated)
	if len(isolated.Presentation.ReviewGroups) != 0 {
		t.Fatal("group leaked between projects")
	}
	expect(t, f.replace("clear-groups", 1, "one"), 200)
	if len(f.read().Presentation.ReviewGroups) != 0 {
		t.Fatal("replacement did not clear groups")
	}
	history := f.call("GET", f.base()+"/history/1", f.reader, "", nil)
	expect(t, history, 200)
	var original presentation.Revision
	decode(t, history, &original)
	if len(original.State.ReviewGroups) != 1 || !reflect.DeepEqual(original.State.ReviewGroups[0].PullNumbers, []int64{1, 2}) {
		t.Fatal("group history changed", original)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestPresentationSnapshotValidatesRetainedWorkerOrder(t *testing.T) {
	f := setup(t)
	replace := func(key string, revision int64, name string, order []string) {
		w := f.call("PUT", f.base(), f.admin, key, map[string]any{"expected_revision": revision, "presentation": map[string]any{"name": name, "worker_order": order}})
		expect(t, w, 200)
	}
	replace("pin", 0, "Pinned", []string{f.worker})
	replace("unpin", 1, "Unpinned", []string{})
	if _, err := f.store.DB().Exec(`INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES(?,?, '2026-01-01T00:00:00Z','operator')`, f.project, f.worker); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err != nil {
		t.Fatalf("retained presentation rejected an existing retired worker: %v", err)
	}

	// An ordinary malformed retained pin with no corresponding membership
	// must not be accepted merely because the current revision is unpinned.
	var raw string
	if err := f.store.DB().QueryRow(`SELECT state_json FROM project_presentation_history WHERE project_id=? AND revision=1`, f.project).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var past presentation.State
	if err := json.Unmarshal([]byte(raw), &past); err != nil {
		t.Fatal(err)
	}
	past.WorkerOrder = []string{"worker_ffffffffffffffffffffffffffffffff"}
	body, err := json.Marshal(past)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE project_presentation_history SET state_json=? WHERE project_id=? AND revision=1`, string(body), f.project); err != nil {
		t.Fatal(err)
	}
	err = f.validate()
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "storage_unavailable" || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("retained missing worker must be storage_unavailable, got %v", err)
	}
	// A global lookup would find this valid ID but it is not a member of f.project.
	actor := f.worker
	f.worker = ""
	foreign := f.call("POST", "/api/v1/projects/"+f.other+"/workers", f.admin, "foreign-pin-fixture", map[string]string{"name": "Foreign"})
	f.worker = actor
	expect(t, foreign, http.StatusOK)
	var foreignWorker struct{ ID string }
	decode(t, foreign, &foreignWorker)
	if foreignWorker.ID == "" {
		t.Fatal("foreign worker was not created")
	}
	before := f.counts()
	for _, tc := range []struct{ key, id string }{
		{"unknown-pin", past.WorkerOrder[0]},
		{"foreign-pin", foreignWorker.ID},
	} {
		w := f.call("PUT", f.base(), f.admin, tc.key, map[string]any{
			"expected_revision": 2, "presentation": map[string]any{"name": "Unrelated member", "worker_order": []string{tc.id}},
		})
		expect(t, w, http.StatusBadRequest)
		var response struct {
			Error struct{ Code string }
		}
		decode(t, w, &response)
		if response.Error.Code != "validation_failed" || !reflect.DeepEqual(before, f.counts()) {
			t.Fatalf("%s must be validation_failed without effects, got %s", tc.key, w.Body)
		}
	}
}

func TestPresentationWorkerOrderControlsWorkerPagesAndPreservesLegacyCursor(t *testing.T) {
	f := setup(t)
	list := "/api/v1/projects/" + f.project + "/workers"
	makeWorker := func(name string) string {
		w := f.call("POST", list, f.admin, "display-"+name, map[string]string{"name": name})
		expect(t, w, 200)
		var item struct{ ID string }
		decode(t, w, &item)
		return item.ID
	}
	alpha, zulu := makeWorker("Alpha"), makeWorker("Zulu")
	// Obtain a genuine signed old-order cursor for the same project/reader
	// from the existing cursor owner; the position is the lexical first ID.
	legacyIDs := []string{f.worker, alpha, zulu}
	sort.Strings(legacyIDs)
	r := httptest.NewRequest("GET", list, nil)
	r.SetPathValue("project_id", f.project)
	r.Header.Set("Authorization", "Bearer "+f.reader)
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	r.Header.Set("X-FC-Worker", f.worker)
	scope, err := f.store.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	legacyCursor := f.store.Cursor(scope, "workers", legacyIDs[0])
	w := f.call("PUT", f.base(), f.admin, "display-pins", map[string]any{
		"expected_revision": 0,
		"presentation":      map[string]any{"name": "one", "worker_order": []string{zulu, f.worker}},
	})
	expect(t, w, 200)
	readPage := func(cursor string, want string, more bool) string {
		t.Helper()
		path := list + "?limit=1"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		response := f.call("GET", path, f.reader, "", nil)
		expect(t, response, 200)
		var page struct {
			Items   []struct{ ID string }
			Cursor  string
			HasMore bool `json:"has_more"`
		}
		decode(t, response, &page)
		if len(page.Items) != 1 || page.Items[0].ID != want || page.HasMore != more || (page.Cursor != "") != more {
			t.Fatalf("worker page %+v, want ID %q more=%v", page, want, more)
		}
		return page.Cursor
	}
	cursor := readPage("", zulu, true)
	// Changing unrelated appearance must not invalidate a cursor bound to
	// the exact worker order rather than the presentation revision.
	expect(t, f.call("PUT", f.base(), f.admin, "display-rename", map[string]any{
		"expected_revision": 1,
		"presentation":      map[string]any{"name": "renamed", "worker_order": []string{zulu, f.worker}},
	}), 200)
	cursor = readPage(cursor, f.worker, true)
	readPage(cursor, alpha, false)
	legacyCursor = readPage(legacyCursor, legacyIDs[1], true)
	readPage(legacyCursor, legacyIDs[2], false)
	expect(t, f.replace("display-clear", 2, "renamed"), 200)
	stale := f.call("GET", list+"?limit=1&cursor="+url.QueryEscape(cursor), f.reader, "", nil)
	expect(t, stale, 400)
	cursor = readPage("", alpha, true)
	cursor = readPage(cursor, f.worker, true)
	readPage(cursor, zulu, false)
}

func TestDefaultWorkerOrderUsesDisplayNameIndexRange(t *testing.T) {
	f := setup(t)
	for _, tc := range []struct {
		configured string
		seek       *presentation.WorkerDisplaySeek
		rangePlan  string
	}{
		{"[]", nil, ""},
		{"[]", &presentation.WorkerDisplaySeek{Name: "alpha", After: "worker-anchor"}, " AND <expr>=? AND id>?"},
		{`["pinned"]`, &presentation.WorkerDisplaySeek{Name: "alpha", After: "worker-anchor"}, " AND <expr>=? AND id>?"},
		{`["pinned"]`, &presentation.WorkerDisplaySeek{Name: "alpha"}, " AND <expr>>?"},
	} {
		statement, args := presentation.ActiveAlphabeticalWorkerPageSQL(f.project, tc.seek, 2, tc.configured)
		rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
		}
		err = rows.Err()
		rows.Close()
		want := "active_worker_display_order (project_id=?" + tc.rangePlan
		if err != nil || !strings.Contains(plan.String(), "SEARCH w USING INDEX "+want) || strings.Contains(plan.String(), "TEMP B-TREE") {
			t.Fatalf("alphabetical worker display plan cannot stop at its range and lookahead: %s (%v)", plan.String(), err)
		}
	}
	rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+presentation.ConfiguredWorkerPageSQL, `["pinned"]`, f.project, -1, false, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var orderedPlan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		orderedPlan = append(orderedPlan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(orderedPlan) < 2 || !strings.HasPrefix(orderedPlan[0], "SCAN p VIRTUAL TABLE") ||
		!strings.HasPrefix(orderedPlan[1], "SEARCH w USING INDEX") ||
		!strings.Contains(orderedPlan[1], "project_id=? AND id=?") {
		t.Fatalf("configured worker plan must drive exact worker lookups from bounded JSON: %v", orderedPlan)
	}
}

func TestDefaultWorkerIndexRequiresCanonicalInheritedLayout(t *testing.T) {
	for _, version := range []string{"2", "3"} {
		for _, replacement := range []string{"missing", "different"} {
			t.Run(version+"/"+replacement, func(t *testing.T) {
				f := setup(t)
				if version == "2" {
					for _, stmt := range []string{
						"DROP TRIGGER active_worker_display_create",
						"DROP TRIGGER active_worker_display_rename",
						"DROP TRIGGER active_worker_display_retire",
						"DROP TRIGGER active_worker_display_unretire",
						"DROP TABLE active_worker_display",
						"UPDATE metadata SET value='2' WHERE key='schema:project_presentation'",
					} {
						if _, err := f.store.DB().ExecContext(t.Context(), stmt); err != nil {
							t.Fatal(err)
						}
					}
				}
				if _, err := f.store.DB().ExecContext(t.Context(), "DROP INDEX workers_project_display_name"); err != nil {
					t.Fatal(err)
				}
				if replacement == "different" {
					if _, err := f.store.DB().ExecContext(t.Context(),
						"CREATE INDEX workers_project_display_name ON workers(project_id,name,id)"); err != nil {
						t.Fatal(err)
					}
				}

				err := presentation.EnsureSchema(t.Context(), f.store)
				var failure *core.Error
				if !errors.As(err, &failure) || failure.Code != "schema_invalid" {
					t.Fatalf("startup accepted %s inherited index: %v", replacement, err)
				}
				var current string
				if err := f.store.DB().QueryRowContext(t.Context(),
					"SELECT value FROM metadata WHERE key='schema:project_presentation'").Scan(&current); err != nil || current != version {
					t.Fatalf("startup refusal advanced schema stamp to %q: %v", current, err)
				}
				if _, err := f.store.DB().ExecContext(t.Context(), "DROP INDEX IF EXISTS workers_project_display_name"); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.DB().ExecContext(t.Context(), presentation.WorkerDisplayNameIndexSQL); err != nil {
					t.Fatal(err)
				}
				if err := presentation.EnsureSchema(t.Context(), f.store); err != nil {
					t.Fatalf("startup rejected canonical inherited index: %v", err)
				}
				if err := f.store.DB().QueryRowContext(t.Context(),
					"SELECT value FROM metadata WHERE key='schema:project_presentation'").Scan(&current); err != nil || current != "3" {
					t.Fatalf("canonical layout did not reach version 3: stamp=%q err=%v", current, err)
				}
			})
		}
	}
}

func TestDefaultWorkerIndexMigratesFromPresentationV1(t *testing.T) {
	f := setup(t)
	for _, stmt := range []string{
		"DROP TRIGGER active_worker_display_create",
		"DROP TRIGGER active_worker_display_rename",
		"DROP TRIGGER active_worker_display_retire",
		"DROP TRIGGER active_worker_display_unretire",
		"DROP TABLE active_worker_display",
		"DROP INDEX workers_project_display_name",
		"UPDATE metadata SET value='1' WHERE key='schema:project_presentation'",
	} {
		if _, err := f.store.DB().ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"Zulu", "Alpha", "Aardvark"} {
		response := f.call("POST", "/api/v1/projects/"+f.project+"/workers", f.admin, "v1-worker-"+name, map[string]string{"name": name})
		expect(t, response, 200)
		if name == "Aardvark" {
			var worker struct{ ID string }
			decode(t, response, &worker)
			if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES(?,?,?,?)`,
				f.project, worker.ID, "2026-12-05T21:58:00Z", "test"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := presentation.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	// Re-enter the already-current startup path after a genuine migration.
	if err := presentation.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("current Presentation schema was not accepted:", err)
	}
	var version string
	if err := f.store.DB().QueryRowContext(t.Context(),
		"SELECT value FROM metadata WHERE key='schema:project_presentation'",
	).Scan(&version); err != nil || version != "3" {
		t.Fatalf("presentation stamp = %q, err = %v", version, err)
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := presentation.ValidateSnapshot(t.Context(), tx); err != nil {
		_ = tx.Rollback()
		t.Fatal("current SQLite did not preserve the canonical index:", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	response := f.call("GET", "/api/v1/projects/"+f.project+"/workers?limit=3", f.reader, "", nil)
	expect(t, response, 200)
	var page struct{ Items []struct{ Name string } }
	decode(t, response, &page)
	if len(page.Items) != 3 || page.Items[0].Name != "Alpha" || page.Items[1].Name != "worker" || page.Items[2].Name != "Zulu" {
		t.Fatalf("default worker order with no saved presentation: %+v", page.Items)
	}
	if result, err := f.store.DB().ExecContext(t.Context(),
		`DELETE FROM active_worker_display WHERE project_id=? AND id=?`, f.project, f.worker); err != nil {
		t.Fatal(err)
	} else if count, err := result.RowsAffected(); err != nil || count != 1 {
		t.Fatalf("expected one active projection row removed: %d, %v", count, err)
	}
	var failure *core.Error
	if err := presentation.EnsureSchema(t.Context(), f.store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
		t.Fatalf("stamped startup admitted stale active-worker display: %v", err)
	}
	var restored bool
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT EXISTS(
		SELECT 1 FROM active_worker_display WHERE project_id=? AND id=?)`, f.project, f.worker).Scan(&restored); err != nil || restored {
		t.Fatalf("refused startup modified the derived row: %v, %v", restored, err)
	}
}

func TestWorkerPagesAdvanceAcrossTiedAndLaterNames(t *testing.T) {
	f := setup(t)
	path := "/api/v1/projects/" + f.project + "/workers"
	create := func(name string) string {
		t.Helper()
		w := f.call("POST", path, f.admin, "ordered-"+name, map[string]string{"name": name})
		expect(t, w, 200)
		var worker struct{ ID string }
		decode(t, w, &worker)
		return worker.ID
	}
	tied := []string{create("ALPHA"), create("Alpha"), create("alpha")}
	sort.Strings(tied)
	beta := create("Beta")
	type page struct {
		Items  []struct{ ID string }
		Cursor string
	}
	read := func(query string) page {
		t.Helper()
		w := f.call("GET", path+"?limit=2"+query, f.reader, "", nil)
		expect(t, w, 200)
		var p page
		decode(t, w, &p)
		return p
	}
	for _, query := range []string{"", "&include_retired=true"} {
		first := read(query)
		if len(first.Items) != 2 || first.Items[0].ID != tied[0] || first.Items[1].ID != tied[1] || first.Cursor == "" {
			t.Fatalf("first tied page (%q): %+v", query, first)
		}
		second := read(query + "&cursor=" + url.QueryEscape(first.Cursor))
		if len(second.Items) != 2 || second.Items[0].ID != tied[2] || second.Items[1].ID != beta {
			t.Fatalf("tie-to-later continuation (%q): %+v", query, second)
		}
	}
}

func TestActiveWorkerPageKeepsCursorAcrossRetirement(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	path := "/api/v1/projects/" + f.project + "/workers"
	create := func(name string) string {
		t.Helper()
		w := f.call("POST", path, f.admin, "worker-"+name, map[string]string{"name": name})
		expect(t, w, 200)
		var row struct{ ID string }
		decode(t, w, &row)
		return row.ID
	}
	alpha := create("Alpha")
	beta := create("beta")
	type pageType struct {
		Items []struct {
			ID      string
			Retired bool
		}
		Cursor string
	}
	read := func(query string) pageType {
		t.Helper()
		w := f.call("GET", path+"?"+query, f.reader, "", nil)
		expect(t, w, 200)
		var page pageType
		decode(t, w, &page)
		return page
	}
	first := read("limit=1")
	if len(first.Items) != 1 || first.Items[0].ID != alpha || first.Cursor == "" {
		t.Fatalf("first page is not Alpha: %+v", first)
	}
	if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES(?,?,?,?)`, f.project, alpha, "2026-12-05T21:58:00Z", "test"); err != nil {
		t.Fatal(err)
	}
	next := read("limit=1&cursor=" + url.QueryEscape(first.Cursor))
	if len(next.Items) != 1 || next.Items[0].ID != beta || next.Items[0].Retired {
		t.Fatalf("archived anchor did not advance to beta: %+v", next)
	}
	fresh := read("limit=1")
	if len(fresh.Items) != 1 || fresh.Items[0].ID != beta {
		t.Fatalf("fresh active page retained retired prefix: %+v", fresh)
	}
	archive := read("limit=1&include_retired=true")
	if len(archive.Items) != 1 || archive.Items[0].ID != alpha || !archive.Items[0].Retired {
		t.Fatalf("archive did not retain retired Alpha: %+v", archive)
	}
}

func TestPresentationSnapshotRefusesUnknownSchemaWithCanonicalWorkerIndex(t *testing.T) {
	f := setup(t)
	if _, err := f.store.DB().Exec(`UPDATE metadata SET value='4' WHERE key='schema:project_presentation'`); err != nil {
		t.Fatal(err)
	}
	if err := f.validate(); err == nil {
		t.Fatal("snapshot accepted an unrecognized presentation layout")
	}
}

func TestPresentationSnapshotPreservesCancellationDuringWorkerIndexRead(t *testing.T) {
	f := setup(t)
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var indexChecked bool
	if err := conn.Raw(func(raw any) error {
		return raw.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, table, column, _, _ string) sqlite.AuthorizerReturnCode {
			if action == sqlite.AuthRead && (table == "sqlite_master" || table == "sqlite_schema") && column == "sql" {
				indexChecked = true
				cancel()
				return sqlite.AuthorizerDeny
			}
			return sqlite.AuthorizerOK
		})
	}); err != nil {
		t.Fatal(err)
	}
	defer conn.Raw(func(raw any) error { return raw.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(nil) })
	// The transaction outlives the validation context; cancellation starts
	// in SQLite's index query, after the Presentation stamp has been read.
	tx, err := conn.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := presentation.ValidateSnapshot(ctx, tx); !indexChecked || !errors.Is(err, context.Canceled) {
		t.Fatalf("worker index cancellation was not preserved: checked=%t err=%v", indexChecked, err)
	}
}

func TestCoreOnlyDefaultWorkerRouteUsesDisplayIndexWithoutPresentation(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	token, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, store: store, admin: strings.TrimSpace(string(token))}
	f.mount()
	project := f.newProject("one")
	if _, err := store.DB().ExecContext(t.Context(),
		`INSERT INTO workers(project_id,id,name) VALUES(?, 'worker_a', 'Zulu'), (?, 'worker_z', 'Alpha')`, project, project); err != nil {
		t.Fatal(err)
	}
	var installed bool
	if err := store.DB().QueryRowContext(t.Context(),
		`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='active_worker_display')`).Scan(&installed); err != nil || installed {
		t.Fatalf("expected no active worker display table: %t (%v)", installed, err)
	}
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
		Cursor  string `json:"cursor"`
		HasMore bool   `json:"has_more"`
	}
	path := "/api/v1/projects/" + project + "/workers?limit=1"
	response := f.call(http.MethodGet, path, f.admin, "", nil)
	expect(t, response, http.StatusOK)
	decode(t, response, &page)
	if len(page.Items) != 1 || page.Items[0].ID != "worker_z" || !page.HasMore || page.Cursor == "" {
		t.Fatalf("expected alphabetical page from core index: %+v", page)
	}
	response = f.call(http.MethodGet, path+"&cursor="+url.QueryEscape(page.Cursor), f.admin, "", nil)
	expect(t, response, http.StatusOK)
	decode(t, response, &page)
	if len(page.Items) != 1 || page.Items[0].ID != "worker_a" || page.HasMore {
		t.Fatalf("expected remaining worker from core index: %+v", page)
	}
}

func TestCoreOnlyWorkerDisplayIndexSeeksRepresentativeRetainedRange(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.DB().ExecContext(t.Context(), `
		DELETE FROM metadata WHERE key='schema:worker_display_order';
		DROP INDEX workers_project_display_name;
		INSERT INTO projects(id,name,github_repository_id,repository) VALUES('order-proof','proof',1,'owner/proof');
		INSERT INTO project_handles(project_id,handle) VALUES('order-proof','proof');
		WITH RECURSIVE numbered(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM numbered WHERE n<50000)
		INSERT INTO workers(project_id,id,name) SELECT 'order-proof',printf('worker_%05d',n),printf('Name%05d',n) FROM numbered;
	`)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s, err = core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	installDuration := time.Since(start)
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	var installed int
	if err := s.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM metadata WHERE key='schema:project_presentation'`).Scan(&installed); err != nil || installed != 0 {
		t.Fatalf("index adoption speaks only for the core-only surface: %d (%v)", installed, err)
	}
	for _, tc := range []struct {
		seek     *presentation.WorkerDisplaySeek
		expected []string
	}{
		{nil, []string{"worker_00001", "worker_00002"}},
		{&presentation.WorkerDisplaySeek{Name: "name49000"}, []string{"worker_49001", "worker_49002"}},
	} {
		statement, args := presentation.AlphabeticalWorkerPageSQL("order-proof", true, tc.seek, 2, "[]")
		rows, err := s.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		_ = rows.Close()
		want := "USING INDEX workers_project_display_name (project_id=?"
		if tc.seek != nil {
			want += " AND <expr>>?"
		}
		if !strings.Contains(plan.String(), want) || strings.Contains(plan.String(), "TEMP B-TREE") {
			t.Fatalf("core-only lookahead did not use a bounded display seek: %s", plan.String())
		}
		results, err := s.DB().QueryContext(t.Context(), statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for results.Next() {
			var id, project, name string
			var retired bool
			if err := results.Scan(&id, &project, &name, &retired); err != nil {
				_ = results.Close()
				t.Fatal(err)
			}
			got = append(got, id)
			if len(got) > len(tc.expected) {
				_ = results.Close()
				t.Fatalf("display query exceeded SQL lookahead: %v", got)
			}
		}
		err = results.Err()
		_ = results.Close()
		if err != nil || !reflect.DeepEqual(got, tc.expected) {
			t.Fatalf("display query returned %v, want %v (%v)", got, tc.expected, err)
		}
	}
	var pages, bytes int64
	if err := s.DB().QueryRowContext(t.Context(), `SELECT count(*),sum(pgsize) FROM dbstat WHERE name='workers_project_display_name'`).Scan(&pages, &bytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("50,000 rows: complete open/adopt %v, expression index %d pages (%d bytes)", installDuration, pages, bytes)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var stamp string
	if err := s.DB().QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key='schema:worker_display_order'`).Scan(&stamp); err != nil || stamp != "1" {
		t.Fatalf("reopen did not preserve index domain version: %q (%v)", stamp, err)
	}
}

func TestCoreDisplayOrderAdoptsExactLegacyPresentationIndexWithoutRebuild(t *testing.T) {
	// This literal is from Presentation v2's own worker_order.go. V3 left
	// the index alone. Do not derive the fixture from the current core DDL.
	const predecessorDDL = `CREATE INDEX workers_project_display_name ON workers(project_id,lower(name),id)`
	for _, version := range []string{"2", "3"} {
		t.Run(version, func(t *testing.T) {
			f := setup(t)
			if version == "2" {
				for _, stmt := range []string{
					"DROP TRIGGER active_worker_display_create",
					"DROP TRIGGER active_worker_display_rename",
					"DROP TRIGGER active_worker_display_retire",
					"DROP TRIGGER active_worker_display_unretire",
					"DROP TABLE active_worker_display",
					"UPDATE metadata SET value='2' WHERE key='schema:project_presentation'",
				} {
					if _, err := f.store.DB().ExecContext(t.Context(), stmt); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, statement := range []string{
				"DROP INDEX workers_project_display_name", predecessorDDL,
				"DELETE FROM metadata WHERE key='schema:worker_display_order'",
			} {
				if _, err := f.store.DB().ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			schemaVersion := func() int {
				t.Helper()
				var ddl string
				if err := f.store.DB().QueryRowContext(t.Context(),
					"SELECT sql FROM sqlite_schema WHERE name='workers_project_display_name'").Scan(&ddl); err != nil || ddl != predecessorDDL {
					t.Fatalf("expected canonical legacy index, ddl=%q: %v", ddl, err)
				}
				// SQLite advances the schema version on every schema change,
				// even when a rebuilt index reuses its old root page.
				var version int
				if err := f.store.DB().QueryRowContext(t.Context(), "PRAGMA schema_version").Scan(&version); err != nil {
					t.Fatal(err)
				}
				return version
			}
			beforeCore := schemaVersion()
			if err := f.store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := core.Open(t.Context(), f.dir)
			if err != nil {
				t.Fatal(err)
			}
			f.store = reopened
			defer reopened.Close()
			if afterCore := schemaVersion(); afterCore != beforeCore {
				t.Fatalf("core adoption changed the schema: before=%d after=%d", beforeCore, afterCore)
			}
			var coreVersion, presentationVersion string
			if err := f.store.DB().QueryRowContext(t.Context(), `SELECT
				(SELECT value FROM metadata WHERE key='schema:worker_display_order'),
				(SELECT value FROM metadata WHERE key='schema:project_presentation')`).Scan(&coreVersion, &presentationVersion); err != nil || coreVersion != "1" || presentationVersion != version {
				t.Fatalf("core adoption modified presentation ownership: core=%q presentation=%q (%v)", coreVersion, presentationVersion, err)
			}
			if err := presentation.EnsureSchema(t.Context(), f.store); err != nil {
				t.Fatal(err)
			}
			var expectedPresentationDDL int
			if version == "2" {
				expectedPresentationDDL = len(presentation.ActiveWorkerDisplaySchemaSQL())
			}
			if afterPresentation := schemaVersion(); afterPresentation-beforeCore != expectedPresentationDDL {
				t.Fatalf("presentation startup made unexpected schema changes: before=%d after=%d want delta=%d",
					beforeCore, afterPresentation, expectedPresentationDDL)
			}
		})
	}
}

func TestCoreRejectsUnstampedWorkerTriggersWithoutProjection(t *testing.T) {
	f := setup(t)
	// SQLite leaves owner triggers in place when an unrelated target table is
	// dropped. Use the actual installed triggers, without the v3 stamp.
	for _, statement := range []string{
		"DROP TABLE active_worker_display",
		"DELETE FROM metadata WHERE key='schema:project_presentation'",
	} {
		if _, err := f.store.DB().ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	var owners int
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema
		WHERE type='trigger' AND tbl_name='workers' AND name IN ('active_worker_display_create','active_worker_display_rename')`).Scan(&owners); err != nil || owners != 2 {
		t.Fatalf("fixture did not retain the two canonical worker triggers: %d, %v", owners, err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := core.Open(t.Context(), f.dir)
	if reopened != nil {
		reopened.Close()
	}
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "schema_invalid" {
		t.Fatalf("core should reject unstamped owner triggers before worker writes: %v", err)
	}
}
