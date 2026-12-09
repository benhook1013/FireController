package projectmap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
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
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/projectmap"
	"github.com/benhook1013/FireController/internal/server"
)

type fixture struct {
	t                                                 *testing.T
	store                                             *core.Store
	mux                                               *http.ServeMux
	dir, admin, project, other, token, reader, worker string
}

func setup(t *testing.T) *fixture {
	return setupWithMapSchema(t, projectmap.EnsureSchema)
}
func setupWithMapSchema(t *testing.T, initialize func(context.Context, *core.Store) error) *fixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err = jobs.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	if err = initialize(t.Context(), store); err != nil {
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
	projectmap.Register(mux, f.store)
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
func (f *fixture) base() string { return "/api/v1/projects/" + f.project + "/map/entries" }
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
func workstream() projectmap.Editable {
	return projectmap.Editable{Kind: "workstream", Title: "  Named stream  ", Description: "private description\n\t<literal>", State: "editorial custom state", Where: "where", Next: "next", Phases: []projectmap.Phase{{ID: "phase_one", Name: "Phase One", State: "in progress"}, {ID: "phase_two", Name: "Phase Two"}}, Links: []projectmap.Link{{Label: "reference", URL: "https://example.test/private?q=1&x=2"}}}
}
func (f *fixture) create(key string, v projectmap.Editable) projectmap.Receipt {
	w := f.call("POST", f.base(), f.token, key, v)
	expect(f.t, w, 201)
	var r projectmap.Receipt
	decode(f.t, w, &r)
	return r
}
func (f *fixture) read(id string) projectmap.Entry {
	w := f.call("GET", f.base()+"/"+id, f.reader, "", nil)
	expect(f.t, w, 200)
	var e projectmap.Entry
	decode(f.t, w, &e)
	return e
}
func (f *fixture) replace(id, key string, rev int64, v projectmap.Editable) *httptest.ResponseRecorder {
	return f.call("PUT", f.base()+"/"+id, f.token, key, map[string]any{"expected_revision": rev, "entry": v})
}
func (f *fixture) counts() []int {
	var out []int
	for _, table := range []string{"project_map_entries", "project_map_entry_history", "job_workstreams", "job_workstream_history", "events", "receipts"} {
		var n int
		if err := f.store.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}
func (f *fixture) validate() error {
	tx, err := f.store.DB().BeginTx(f.t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	return projectmap.ValidateSnapshot(f.t.Context(), tx)
}

func TestMapLifecycleStablePhasesReplayAndPrivacy(t *testing.T) {
	f := setup(t)
	v := workstream()
	created := f.create("create", v)
	if created.Revision != 1 || created.Outcome != "created" || !strings.HasPrefix(created.ID, "map_entry_") {
		t.Fatal(created)
	}
	initial := f.read(created.ID)
	if initial.Title != "Named stream" || initial.ProjectID != f.project || initial.Description != v.Description {
		t.Fatal(initial)
	}
	// Nil and explicit empty collections normalize to the same content and key.
	empty := projectmap.Editable{Kind: "return_point", Title: "deferred", Trigger: "when appropriate"}
	r := f.create("empty", empty)
	empty.Phases = []projectmap.Phase{}
	empty.Links = []projectmap.Link{}
	retry := f.create("empty", empty)
	if r != retry {
		t.Fatal(retry, r)
	}
	e := f.read(r.ID)
	if e.Phases == nil || e.Links == nil {
		t.Fatal("null output")
	}
	before := f.counts()
	noop := f.replace(created.ID, "noop", 1, v)
	expect(t, noop, 200)
	var nr projectmap.Receipt
	decode(t, noop, &nr)
	if nr.Outcome != "unchanged" || nr.Revision != 1 {
		t.Fatal(nr)
	}
	after := f.counts()
	if !reflect.DeepEqual(before[:5], after[:5]) || after[5] != before[5]+1 {
		t.Fatal(before, after)
	}
	// Renaming, reordering and archiving retain stable phase identities.
	v.Title = "renamed"
	v.Phases = []projectmap.Phase{v.Phases[1], v.Phases[0]}
	v.Phases[1].Name = "Renamed Phase"
	v.Phases[1].Archived = true
	v.Archived = true
	first := f.replace(created.ID, "first", 1, v)
	expect(t, first, 200)
	current := f.read(created.ID)
	if current.Revision != 2 || current.CreatedAt != initial.CreatedAt || current.Phases[1].ID != "phase_one" || !current.Phases[1].Archived {
		t.Fatal(current)
	}
	old := f.call("GET", f.base()+"/"+created.ID+"/history/1", f.reader, "", nil)
	expect(t, old, 200)
	var original projectmap.Revision
	decode(t, old, &original)
	if !reflect.DeepEqual(original.State, initial) || original.CreatedAt != initial.UpdatedAt || original.ActorID == "" {
		t.Fatal(original)
	}
	v.Archived = false
	expect(t, f.replace(created.ID, "restore", 2, v), 200)
	before = f.counts()
	replay := f.replace(created.ID, "first", 1, func() projectmap.Editable { x := v; x.Archived = true; return x }())
	expect(t, replay, 200)
	if replay.Body.String() != first.Body.String() || !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("replay changed effects")
	}
	stale := f.replace(created.ID, "stale", 1, v)
	expect(t, stale, 409)
	if !strings.Contains(stale.Body.String(), `"current_revision":3`) {
		t.Fatal(stale.Body.String())
	}
	omitted := v
	omitted.Phases = omitted.Phases[:1]
	expect(t, f.replace(created.ID, "omit", 3, omitted), 400)
	changedKind := v
	changedKind.Kind = "return_point"
	changedKind.Where = ""
	changedKind.Next = ""
	changedKind.Phases = []projectmap.Phase{}
	expect(t, f.replace(created.ID, "kind", 3, changedKind), 400)
	// History pages are compact, reverse ordered, and bind the selected entry.
	w := f.call("GET", f.base()+"/"+created.ID+"/history?limit=1", f.reader, "", nil)
	expect(t, w, 200)
	if strings.Contains(w.Body.String(), "description") || strings.Contains(w.Body.String(), "state") {
		t.Fatal(w.Body.String())
	}
	var page projectmap.Page[projectmap.HistorySummary]
	decode(t, w, &page)
	if len(page.Items) != 1 || page.Items[0].Revision != 3 || !page.HasMore || page.Cursor == "" {
		t.Fatal(page)
	}
	next := f.call("GET", f.base()+"/"+created.ID+"/history?limit=1&cursor="+url.QueryEscape(page.Cursor), f.reader, "", nil)
	expect(t, next, 200)
	decode(t, next, &page)
	if page.Items[0].Revision != 2 {
		t.Fatal(page)
	}
	expect(t, f.call("GET", f.base()+"/"+r.ID+"/history?cursor="+url.QueryEscape(page.Cursor), f.reader, "", nil), 400)
	var events string
	rows, err := f.store.DB().Query(`SELECT payload_json FROM events WHERE event_type LIKE 'map.%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err = rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		events += s
	}
	rows.Close()
	if strings.Contains(events, "private") || strings.Contains(events, "Named") || strings.Contains(events, "http") {
		t.Fatal(events)
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
	// Actual reopen preserves identity, complete historical snapshots and receipts.
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.store, err = core.Open(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })
	f.mount()
	expect(t, f.replace(created.ID, "first", 1, func() projectmap.Editable { x := v; x.Archived = true; return x }()), 200)
	if f.read(created.ID).Revision != 3 {
		t.Fatal("reopen lost state")
	}
}

func TestMapValidationScopeAndReadConservation(t *testing.T) {
	f := setup(t)
	v := workstream()
	created := f.create("create", v)
	before := f.counts()
	cases := map[string]func(*projectmap.Editable){
		"blanktitle": func(v *projectmap.Editable) { v.Title = " \t " }, "titlebytes": func(v *projectmap.Editable) { v.Title = strings.Repeat("雪", 81) }, "statecontrol": func(v *projectmap.Editable) { v.State = "a\nb" }, "C1": func(v *projectmap.Editable) { v.Description = "a\u0085" }, "prose": func(v *projectmap.Editable) { v.Next = strings.Repeat("x", 8193) }, "phaseid": func(v *projectmap.Editable) { v.Phases[0].ID = "A" }, "phaseomitted": func(v *projectmap.Editable) { v.Phases[0].Name = "" }, "duplicate": func(v *projectmap.Editable) { v.Phases[1].ID = v.Phases[0].ID }, "count": func(v *projectmap.Editable) { v.Phases = make([]projectmap.Phase, 65) }, "javascript": func(v *projectmap.Editable) { v.Links[0].URL = "javascript:alert(1)" }, "file": func(v *projectmap.Editable) { v.Links[0].URL = "file:///tmp/f" }, "relative": func(v *projectmap.Editable) { v.Links[0].URL = "//example.test" }, "userinfo": func(v *projectmap.Editable) { v.Links[0].URL = "https://user:secret@example.test" }, "urlspace": func(v *projectmap.Editable) { v.Links[0].URL = "https://example.test/a b" }, "linkcount": func(v *projectmap.Editable) { v.Links = make([]projectmap.Link, 13) }, "trigger": func(v *projectmap.Editable) { v.Trigger = "not allowed" }, "encoded": func(v *projectmap.Editable) {
			v.Description = strings.Repeat("<", 8192)
			v.Where = v.Description
			v.Next = v.Description
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			x := workstream()
			change(&x)
			expect(t, f.call("POST", f.base(), f.token, "bad-"+name, x), 400)
		})
	}
	valid, _ := json.Marshal(v)
	for name, raw := range map[string]string{"unknown": strings.TrimSuffix(string(valid), "}") + `,"secret":1}`, "case": strings.Replace(string(valid), `"kind":`, `"Kind":`, 1), "duplicate": strings.TrimSuffix(string(valid), "}") + `,"title":"duplicate"}`, "nullbool": strings.Replace(string(valid), `"archived":false`, `"archived":null`, 1), "missingtitle": strings.Replace(string(valid), `"title":"  Named stream  ",`, "", 1), "loneunicode": strings.Replace(string(valid), "Named stream", `\ud800`, 1)} {
		t.Run(name, func(t *testing.T) { expect(t, f.raw("POST", f.base(), f.token, "raw-"+name, []byte(raw)), 400) })
	}
	expect(t, f.call("POST", f.base(), f.reader, "forbidden", v), 403)
	expect(t, f.call("GET", f.base(), "", "", nil), 401)
	worker := f.worker
	f.worker = ""
	expect(t, f.call("GET", "/api/v1/projects/"+f.other+"/map/entries/"+created.ID, f.admin, "", nil), 404) // actor header is scoped too
	expect(t, f.call("GET", "/api/v1/projects/"+f.other+"/map/entries/"+created.ID, f.token, "", nil), 403)
	f.worker = worker
	expect(t, f.call("GET", f.base()+"/map_entry_00000000000000000000000000000000", f.reader, "", nil), 404)
	expect(t, f.call("GET", f.base()+"?archived=all", f.reader, "", nil), 400)
	expect(t, f.call("GET", f.base()+"?kind=", f.reader, "", nil), 400)
	expect(t, f.call("GET", f.base()+"?kind=workstream&kind=return_point", f.reader, "", nil), 400)
	for _, path := range []string{f.base(), f.base() + "/" + created.ID, f.base() + "/" + created.ID + "/history", f.base() + "/" + created.ID + "/history/1"} {
		expect(t, f.call("GET", path, f.reader, "", nil), 200)
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("invalid requests/reads mutated", before, f.counts())
	}
	// Revocation applies even to an exact mutation replay.
	if _, err := f.store.DB().Exec(`UPDATE credentials SET revoked=1 WHERE token_sha256=?`, func() string { x := sha256.Sum256([]byte(f.token)); return hex.EncodeToString(x[:]) }()); err != nil {
		t.Fatal(err)
	}
	expect(t, f.call("POST", f.base(), f.token, "create", v), 401)
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("revoked replay effects")
	}
}

func TestMapOptionalInputDefaultsAndWholeReplacement(t *testing.T) {
	f := setup(t)
	simple := []byte(`{"kind":"workstream","title":" minimal ","phases":[{"id":"start","name":" Start "}]}`)
	w := f.raw("POST", f.base(), f.token, "minimal", simple)
	expect(t, w, 201)
	var r projectmap.Receipt
	decode(t, w, &r)
	e := f.read(r.ID)
	if e.Title != "minimal" || e.State != "" || e.Archived || e.Links == nil || e.Phases[0].Name != "Start" || e.Phases[0].Archived || e.Phases[0].State != "" {
		t.Fatal(e)
	}
	v := workstream()
	v.Phases = e.Phases
	expect(t, f.replace(r.ID, "populate", 1, v), 200)
	raw := []byte(`{"expected_revision":2,"entry":{"kind":"workstream","title":"minimal","phases":[{"id":"start","name":"Start"}],"links":null}}`)
	expect(t, f.raw("PUT", f.base()+"/"+r.ID, f.token, "replace-defaults", raw), 200)
	e = f.read(r.ID)
	if e.Description != "" || e.Next != "" || e.Where != "" || e.State != "" || e.Links == nil || len(e.Links) != 0 || e.Revision != 3 {
		t.Fatal(e)
	}
	before := f.counts()
	for _, field := range []string{"kind", "title", "description", "state", "where", "next", "trigger", "archived"} {
		body := map[string]any{"kind": "workstream", "title": "invalid", field: nil}
		expect(t, f.call("POST", f.base(), f.token, "null-"+field, body), 400)
	}
	for _, field := range []string{"id", "name", "state", "archived"} {
		body := map[string]any{"kind": "workstream", "title": "invalid", "phases": []any{map[string]any{"id": "one", "name": "one", field: nil}}}
		expect(t, f.call("POST", f.base(), f.token, "null-phase-"+field, body), 400)
	}
	for _, body := range []string{`{"kind":"workstream"}`, `{"title":"missingkind"}`, `{"kind":"workstream","title":"x","phases":[{"id":"x"}]}`, `{"kind":"workstream","title":"x","phases":[null]}`, `{"kind":"workstream","title":"x","links":[{"label":"x"}]}`} {
		expect(t, f.raw("POST", f.base(), f.token, "invalid-structure", []byte(body)), 400)
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("invalid optional null changed storage")
	}
}

func TestMapPaginationCASAndEventRollback(t *testing.T) {
	f := setup(t)
	for i := 0; i < 28; i++ {
		v := workstream()
		v.Title = fmt.Sprintf("stream%d", i)
		f.create(fmt.Sprintf("create%d", i), v)
	}
	first := f.call("GET", f.base(), f.reader, "", nil)
	expect(t, first, 200)
	var p projectmap.Page[projectmap.Summary]
	decode(t, first, &p)
	if len(p.Items) != 25 || !p.HasMore || p.Cursor == "" {
		t.Fatal(p)
	}
	for i := 1; i < len(p.Items); i++ {
		if p.Items[i-1].ID >= p.Items[i].ID {
			t.Fatal("order")
		}
	}
	cursor := p.Cursor
	second := f.call("GET", f.base()+"?cursor="+url.QueryEscape(cursor), f.reader, "", nil)
	expect(t, second, 200)
	p = projectmap.Page[projectmap.Summary]{}
	decode(t, second, &p)
	if len(p.Items) != 3 || p.HasMore || p.Cursor != "" {
		t.Fatal(p)
	}
	expect(t, f.call("GET", f.base()+"?archived=true&cursor="+url.QueryEscape(cursor), f.reader, "", nil), 400)
	expect(t, f.call("GET", f.base()+"?kind=workstream&cursor="+url.QueryEscape(cursor), f.reader, "", nil), 400)
	// Concurrent distinct keys with the same guard permit exactly one change.
	id := p.Items[0].ID
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v := workstream()
			v.Title = fmt.Sprint("racer", i)
			w := f.replace(id, fmt.Sprint("race", i), 1, v)
			codes <- w.Code
		}(i)
	}
	wg.Wait()
	close(codes)
	total := 0
	for c := range codes {
		if c != 200 && c != 409 {
			t.Fatal(c)
		}
		total += c
	}
	if total != 609 {
		t.Fatal(total)
	}
	before := f.counts()
	if _, err := f.store.DB().Exec(`CREATE TRIGGER fail_map_event BEFORE INSERT ON events WHEN NEW.event_type LIKE 'map.%' BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	v := workstream()
	v.Title = "rolled back"
	expect(t, f.replace(id, "fail", 2, v), 500)
	expect(t, f.call("POST", f.base(), f.token, "fail-create", v), 500)
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("event rollback partial effects", before, f.counts())
	}
	if f.read(id).Revision != 2 {
		t.Fatal("failed transition retained")
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER fail_map_event`); err != nil {
		t.Fatal(err)
	}
	// Retry the identical requests so the injected event fault, rather
	// than any earlier validation or idempotency failure, explains the 500s.
	replacement := f.replace(id, "fail", 2, v)
	expect(t, replacement, http.StatusOK)
	var updated projectmap.Receipt
	decode(t, replacement, &updated)
	if got := f.read(id); updated.ID != id || updated.Revision != 3 || got.Revision != 3 || got.Title != v.Title {
		t.Fatal("replacement retry did not commit", updated, got)
	}
	creation := f.call("POST", f.base(), f.token, "fail-create", v)
	expect(t, creation, http.StatusCreated)
	var created projectmap.Receipt
	decode(t, creation, &created)
	if created.ID == "" || created.ID == id || created.Revision != 1 {
		t.Fatal("creation retry did not identify a new entry", created)
	}
	if got := f.read(created.ID); got.Revision != 1 || got.Title != v.Title {
		t.Fatal("creation retry did not commit", created, got)
	}
}

func TestMapBoundsCancellationAndCurrentArchiveSeparation(t *testing.T) {
	f := setup(t)
	v := workstream()
	v.Title = strings.Repeat("&", 240)
	v.State = strings.Repeat("<", 240)
	v.Phases = []projectmap.Phase{}
	for i := 0; i < 64; i++ {
		v.Phases = append(v.Phases, projectmap.Phase{ID: fmt.Sprintf("phase_%d", i), Name: strings.Repeat("n", 160), State: strings.Repeat("s", 240)})
	}
	v.Links = []projectmap.Link{}
	for i := 0; i < 12; i++ {
		v.Links = append(v.Links, projectmap.Link{Label: strings.Repeat("l", 120), URL: "https://example.test/ref"})
	}
	r := f.create("bounded", v)
	e := f.read(r.ID)
	if len(e.Phases) != 64 || len(e.Links) != 12 || e.Title != v.Title || e.State != v.State {
		t.Fatal("valid boundaries changed")
	}
	before := f.counts()
	raw, _ := json.Marshal(v)
	request := httptest.NewRequest("POST", f.base(), bytes.NewReader(raw))
	request.Header.Set("Authorization", "Bearer "+f.token)
	request.Header.Set("Idempotency-Key", "cancelled")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	request = request.WithContext(ctx)
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, request)
	expect(t, w, 503)
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("cancelled mutation changed data")
	}
	request = httptest.NewRequest("GET", f.base(), nil).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer "+f.reader)
	w = httptest.NewRecorder()
	f.mux.ServeHTTP(w, request)
	expect(t, w, 503)
	// Runtime current reads remain local even when an archive is unavailable;
	// operator inspection is the explicit whole-history validation boundary.
	if _, err := f.store.DB().Exec(`DELETE FROM project_map_entry_history WHERE entry_id=?`, r.ID); err != nil {
		t.Fatal(err)
	}
	if f.read(r.ID).Revision != 1 {
		t.Fatal("current read unexpectedly changed")
	}
	if err := f.validate(); err == nil {
		t.Fatal("operator accepted missing history")
	}
}

func TestMapPartialUpdatePreservesContentHistoryAndReplay(t *testing.T) {
	f := setup(t)
	initial := workstream()
	initial.Archived = true
	initial.Position = 17
	original := f.create("original", initial)
	before := f.read(original.ID)
	path := f.base() + "/" + original.ID
	patch := func(key string, rev int64, changes any) *httptest.ResponseRecorder {
		return f.call("PATCH", path, f.token, key, map[string]any{"expected_revision": rev, "changes": changes})
	}
	first := patch("first", 1, map[string]any{"title": "Reviewed workstream"})
	expect(t, first, 200)
	var receipt projectmap.Receipt
	decode(t, first, &receipt)
	if receipt.Revision != 2 || receipt.Outcome != "updated" {
		t.Fatal(receipt)
	}
	current := f.read(original.ID)
	want := before
	want.Title = "Reviewed workstream"
	want.Revision = 2
	want.UpdatedAt = current.UpdatedAt
	if !reflect.DeepEqual(current, want) {
		t.Fatalf("omitted content changed: %#v", current)
	}
	counts := f.counts()
	unchanged := patch("unchanged", 2, map[string]any{"title": "  " + current.Title + "  "})
	expect(t, unchanged, 200)
	decode(t, unchanged, &receipt)
	after := f.counts()
	if receipt.Outcome != "unchanged" || receipt.Revision != 2 || !reflect.DeepEqual(counts[:5], after[:5]) || after[5] != counts[5]+1 {
		t.Fatalf("no-op effects: %#v %v %v", receipt, counts, after)
	}
	if got := f.read(original.ID); !reflect.DeepEqual(got, current) {
		t.Fatalf("no-op changed the live entry: got %#v, want %#v", got, current)
	}
	clear := patch("clear", 2, map[string]any{"description": "", "links": []any{}, "position": 0, "archived": false})
	expect(t, clear, 200)
	current = f.read(original.ID)
	if current.Archived || current.Position != 0 || current.Description != "" || len(current.Links) != 0 || len(current.Phases) != 2 || current.State != before.State || current.Title != want.Title || current.Revision != 3 {
		t.Fatal(current)
	}
	counts = f.counts()
	// An original-key replay bypasses the now-stale guard but adds no effects.
	replay := patch("first", 1, map[string]any{"title": "  Reviewed workstream  "})
	expect(t, replay, 200)
	if replay.Body.String() != first.Body.String() || !reflect.DeepEqual(counts, f.counts()) {
		t.Fatal("replay changed receipt or state")
	}
	stale := patch("stale", 2, map[string]any{"title": "Reviewed workstream"})
	expect(t, stale, 409)
	if !strings.Contains(stale.Body.String(), `"current_revision":3`) {
		t.Fatal(stale.Body.String())
	}
	// The supplied revision is current. If key mismatches fell through to
	// mutation/CAS rather than idempotency enforcement, this edit would apply.
	keyConflict := patch("first", current.Revision, map[string]any{"title": "other"})
	expect(t, keyConflict, 409)
	if !strings.Contains(keyConflict.Body.String(), `"code":"idempotency_conflict"`) {
		t.Fatal(keyConflict.Body.String())
	}
	if got := f.read(original.ID); !reflect.DeepEqual(got, current) {
		t.Fatalf("conflicting key reuse changed the live entry: got %#v, want %#v", got, current)
	}
	history := f.call("GET", path+"/history/1", f.reader, "", nil)
	expect(t, history, 200)
	var captured projectmap.Revision
	decode(t, history, &captured)
	if !reflect.DeepEqual(captured.State, before) {
		t.Fatal("partial edit rewrote history")
	}
	if !reflect.DeepEqual(counts, f.counts()) {
		t.Fatal("refused edits wrote effects")
	}
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMapPartialUpdateStrictRefusalsScopeAndPhaseRetention(t *testing.T) {
	f := setup(t)
	created := f.create("original", workstream())
	path := f.base() + "/" + created.ID
	beforeEntry := f.read(created.ID)
	before := f.counts()
	invalid := []string{
		`{}`, `{"expected_revision":1}`, `{"expected_revision":null,"changes":{"state":"x"}}`,
		`{"expected_revision":1,"changes":{}}`, `{"expected_revision":1,"changes":null}`,
		`{"expected_revision":1,"changes":{"kind":"section"}}`,
		`{"expected_revision":1,"changes":{"State":"x"}}`,
		`{"expected_revision":1,"changes":{"state":"x","state":"y"}}`,
		`{"expected_revision":1,"changes":{"state":null}}`,
		`{"expected_revision":1,"changes":{"title":" "}}`,
		`{"expected_revision":1,"changes":{"phases":null}}`,
		`{"expected_revision":1,"changes":{"links":null}}`,
		`{"expected_revision":1,"changes":{"phases":[]}}`,
		`{"expected_revision":1,"changes":{"phases":[{"id":"phase_one","name":"One","state":null},{"id":"phase_two","name":"Two"}]}}`,
		`{"expected_revision":1,"changes":{"phases":[{"id":"phase_one","name":"One","unknown":true},{"id":"phase_two","name":"Two"}]}}`,
		`{"expected_revision":1,"changes":{"links":[{"label":"x","url":"javascript:bad"}]}}`,
		`{"expected_revision":1,"changes":{"trigger":"wrong kind"}}`,
		`{"expected_revision":1,"changes":{"position":1000001}}`,
		`{"expected_revision":1,"changes":{"archived":null}}`,
		`{"expected_revision":1,"changes":{"description":"\ud800"}}`,
	}
	for i, raw := range invalid {
		t.Run(fmt.Sprint(i), func(t *testing.T) { expect(t, f.raw("PATCH", path, f.token, fmt.Sprint("bad-", i), []byte(raw)), 400) })
	}
	tooLong, _ := json.Marshal(map[string]any{"expected_revision": 1, "changes": map[string]any{"description": strings.Repeat("x", 8193)}})
	expect(t, f.raw("PATCH", path, f.token, "oversized", tooLong), 400)
	body := map[string]any{"expected_revision": 1, "changes": map[string]any{"state": "x"}}
	expect(t, f.call("PATCH", path, f.reader, "read-only", body), 403)
	// Change only the entry ID so both reads of missing state share a scope.
	otherEntries := "/api/v1/projects/" + f.other + "/map/entries/"
	oldWorker := f.worker
	f.worker = ""
	foreignResponse := f.call("PATCH", otherEntries+created.ID, f.admin, "other-project-entry", body)
	absentResponse := f.call("PATCH", otherEntries+"map_entry_"+strings.Repeat("a", 32), f.admin, "other-project-entry", body)
	f.worker = oldWorker
	expect(t, foreignResponse, 404)
	expect(t, absentResponse, 404)
	type publicError struct {
		Code    string
		Message string
	}
	var foreignBody, absentBody struct{ Error publicError }
	decode(t, foreignResponse, &foreignBody)
	decode(t, absentResponse, &absentBody)
	want := publicError{"not_found", "The selected record is unavailable in this project."}
	if foreignBody.Error != want || absentBody.Error != want {
		t.Fatalf("both responses must use the same scoped error: foreign=%+v absent=%+v", foreignBody.Error, absentBody.Error)
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("refusals mutated state")
	}
	if updated := f.read(created.ID); !reflect.DeepEqual(updated, beforeEntry) {
		t.Fatalf("refusals changed the live entry: before=%+v after=%+v", beforeEntry, updated)
	}
	// Removing only one phase leaves a structurally valid workstream.
	// The refusal must come from retained phase identity, not input shape.
	historyBefore := f.call("GET", path+"/history/1", f.reader, "", nil)
	expect(t, historyBefore, 200)
	missingPhase := `{"expected_revision":1,"changes":{"phases":[{"id":"phase_one","name":"One"}]}}`
	expect(t, f.raw("PATCH", path, f.token, "omit-existing-phase", []byte(missingPhase)), 400)
	historyAfter := f.call("GET", path+"/history/1", f.reader, "", nil)
	expect(t, historyAfter, 200)
	var snapshotBefore, snapshotAfter projectmap.Revision
	decode(t, historyBefore, &snapshotBefore)
	decode(t, historyAfter, &snapshotAfter)
	if !reflect.DeepEqual(snapshotBefore, snapshotAfter) || !reflect.DeepEqual(beforeEntry, f.read(created.ID)) ||
		!reflect.DeepEqual(before, f.counts()) {
		t.Fatal("refusing phase removal changed the live entry, its history, or write counts")
	}
	// Phase replacement can reorder/rename/archive but retains stable IDs.
	phases := []projectmap.Phase{{ID: "phase_two", Name: "  Renamed  ", Archived: true}, {ID: "phase_one", Name: "One"}}
	good := f.call("PATCH", path, f.token, "phases", map[string]any{"expected_revision": 1, "changes": map[string]any{"phases": phases}})
	expect(t, good, 200)
	result := f.read(created.ID)
	wantPhases := []projectmap.Phase{{ID: "phase_two", Name: "Renamed", Archived: true}, {ID: "phase_one", Name: "One"}}
	if !reflect.DeepEqual(result.Phases, wantPhases) || result.Description == "" {
		t.Fatal(result)
	}
	rp := f.create("return-point", projectmap.Editable{Kind: "return_point", Title: "Next visit", Trigger: "before the visit"})
	rpPath := f.base() + "/" + rp.ID
	change := map[string]any{"expected_revision": 1, "changes": map[string]any{"trigger": "  after the visit  "}}
	expect(t, f.call("PATCH", rpPath, f.token, "update-return-point-trigger", change), 200)
	if latest := f.read(rp.ID); latest.Trigger != "  after the visit  " || latest.Revision != 2 || latest.Kind != "return_point" {
		t.Fatalf("selected trigger update did not persist: %+v", latest)
	}
	history := f.call("GET", rpPath+"/history/1", f.reader, "", nil)
	expect(t, history, 200)
	var initial projectmap.Revision
	decode(t, history, &initial)
	if initial.State.Trigger != "before the visit" {
		t.Fatal("editing the trigger changed prior immutable state")
	}
}

func TestMapPartialUpdateMergedBudgetAndAtomicRollback(t *testing.T) {
	f := setup(t)
	value := workstream()
	value.Description = strings.Repeat("d", 7000)
	value.Phases = make([]projectmap.Phase, 64)
	for i := range value.Phases {
		value.Phases[i] = projectmap.Phase{ID: fmt.Sprintf("phase_%d", i), Name: strings.Repeat("n", 160), State: strings.Repeat("s", 240)}
	}
	value.Links = make([]projectmap.Link, 12)
	for i := range value.Links {
		value.Links[i] = projectmap.Link{Label: "Reference", URL: "https://example.test/" + strings.Repeat("x", 2000)}
	}
	original := f.create("dense", value)
	current := f.read(original.ID)
	counts := f.counts()
	body := map[string]any{"expected_revision": 1, "changes": map[string]any{"where": strings.Repeat("w", 8192), "next": strings.Repeat("n", 8192)}}
	expect(t, f.call("PATCH", f.base()+"/"+original.ID, f.token, "merged-budget", body), 400)
	if !reflect.DeepEqual(current, f.read(original.ID)) || !reflect.DeepEqual(counts, f.counts()) {
		t.Fatal("oversized merged value mutated state")
	}
	if _, err := f.store.DB().Exec(`CREATE TRIGGER fail_patch_event BEFORE INSERT ON events WHEN NEW.event_type LIKE 'map.%' BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	path := f.base() + "/" + original.ID
	change := map[string]any{"expected_revision": 1, "changes": map[string]any{"state": "Changed"}}
	failed := f.call("PATCH", path, f.token, "rollback", change)
	if failed.Code < 500 {
		t.Fatal("event insertion should fail", failed.Code, failed.Body.String())
	}
	if !reflect.DeepEqual(current, f.read(original.ID)) || !reflect.DeepEqual(counts, f.counts()) {
		t.Fatal("failed event retained state/history/receipt")
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER fail_patch_event`); err != nil {
		t.Fatal(err)
	}
	retry := f.call("PATCH", path, f.token, "rollback", change)
	expect(t, retry, 200)
	var receipt projectmap.Receipt
	decode(t, retry, &receipt)
	if receipt.ID != original.ID || receipt.Revision != 2 || receipt.Outcome != "updated" {
		t.Fatal(receipt)
	}
	if updated := f.read(original.ID); updated.Revision != 2 || updated.State != "Changed" {
		t.Fatal(updated)
	}
	// Only the entry history, event and keyed receipt gain one row each.
	want := append([]int(nil), counts...)
	for _, i := range []int{1, 4, 5} {
		want[i]++
	}
	if after := f.counts(); !reflect.DeepEqual(after, want) {
		t.Fatalf("successful retry left counts %v, want %v (before %v)", after, want, counts)
	}
}

func TestMapPartialUpdateReportsStaleRevisionBeforeMergedBudget(t *testing.T) {
	f := setup(t)
	original := f.create("create", workstream())
	next := workstream()
	next.Where = strings.Repeat("<", 5000)
	next.Next = strings.Repeat("<", 5000)
	expect(t, f.replace(original.ID, "other-writer", 1, next), 200)
	current := f.read(original.ID)
	if current.Revision != 2 {
		t.Fatal(current.Revision)
	}
	counts := f.counts()
	changes := map[string]any{"description": strings.Repeat("d", 8192)}
	patch := func(revision int64, key string) *httptest.ResponseRecorder {
		return f.call("PATCH", f.base()+"/"+original.ID, f.token, key, map[string]any{"expected_revision": revision, "changes": changes})
	}
	stale := patch(1, "stale")
	expect(t, stale, 409)
	if !strings.Contains(stale.Body.String(), `"code":"revision_conflict"`) || !strings.Contains(stale.Body.String(), `"current_revision":2`) {
		t.Fatal(stale.Body.String())
	}
	expect(t, patch(2, "matched"), 400)
	if !reflect.DeepEqual(f.read(original.ID), current) || !reflect.DeepEqual(f.counts(), counts) {
		t.Fatal("refused patch changed state or mutation effects")
	}
}

func TestMapPartialUpdateSizeUsesCanonicalMergedValue(t *testing.T) {
	f := setup(t)
	created := f.create("size-fixture", workstream())
	path := f.base() + "/" + created.ID
	literal := strings.Repeat("😀", 2000)
	escaped := strings.Repeat(`\ud83d\ude00`, 2000)
	body := func(text string, rev int) []byte {
		return fmt.Appendf(nil, `{"expected_revision":%d,"changes":{"description":"%s","where":"%s","next":"%s"}}`, rev, text, text, text)
	}
	first := f.raw("PATCH", path, f.token, "literal", body(literal, 1))
	expect(t, first, 200)
	same := f.raw("PATCH", path, f.token, "escaped", body(escaped, 2))
	expect(t, same, 200)
	var receipt projectmap.Receipt
	decode(t, same, &receipt)
	if receipt.Outcome != "unchanged" || receipt.Revision != 2 {
		t.Fatal(receipt)
	}
	value := strings.Repeat("<", 4096)
	before := f.counts()
	expect(t, f.raw("PATCH", path, f.token, "canonical-too-large", body(value, 2)), 400)
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("oversized canonical edit mutated state")
	}
}

func TestMapEditorialPagesFullBodiesAndReadConservation(t *testing.T) {
	f := setup(t)
	var want []projectmap.Entry
	for i, pos := range []int64{90, 0, 7, 7, 1000000, 2, 0} {
		v := workstream()
		v.Title = fmt.Sprintf("Entry %d", i)
		v.Position = pos
		r := f.create(fmt.Sprintf("editorial-%d", i), v)
		want = append(want, f.read(r.ID))
	}
	archived := workstream()
	archived.Archived = true
	f.create("archived-editorial", archived)
	sort.Slice(want, func(i, j int) bool {
		if want[i].Position != want[j].Position {
			return want[i].Position < want[j].Position
		}
		return want[i].ID < want[j].ID
	})
	endpoint := "/api/v1/projects/" + f.project + "/map/editorial"
	before := f.counts()
	w := f.call("GET", endpoint, f.reader, "", nil)
	expect(t, w, 200)
	var first projectmap.Page[projectmap.Entry]
	decode(t, w, &first)
	if len(first.Items) != 5 || !first.HasMore || first.Cursor == "" || !reflect.DeepEqual(first.Items, want[:5]) {
		t.Fatal(first)
	}
	var actual []projectmap.Entry
	cursor := ""
	for requests := 1; ; requests++ {
		if requests > 4 {
			t.Fatal("editorial list exceeded four pages")
		}
		query := "?limit=2"
		if cursor != "" {
			query += "&cursor=" + url.QueryEscape(cursor)
		}
		w = f.call("GET", endpoint+query, f.reader, "", nil)
		expect(t, w, 200)
		var page projectmap.Page[projectmap.Entry]
		decode(t, w, &page)
		if page.Items == nil || len(page.Items) > 2 {
			t.Fatal(page)
		}
		actual = append(actual, page.Items...)
		if !page.HasMore {
			if page.Cursor != "" {
				t.Fatal(page)
			}
			break
		}
		if page.Cursor == "" || page.Cursor == cursor {
			t.Fatal("editorial cursor did not advance")
		}
		cursor = page.Cursor
	}
	if !reflect.DeepEqual(want, actual) {
		t.Fatalf("editorial sequence mismatch: got %v want %v", actual, want)
	}
	// The existing compact list keeps its original ID ordering and omits bodies.
	w = f.call("GET", f.base(), f.reader, "", nil)
	expect(t, w, 200)
	var compact projectmap.Page[projectmap.Summary]
	decode(t, w, &compact)
	if len(compact.Items) != len(want) || strings.Contains(w.Body.String(), "description") {
		t.Fatal(w.Body.String())
	}
	for i := 1; i < len(compact.Items); i++ {
		if compact.Items[i-1].ID >= compact.Items[i].ID {
			t.Fatal(compact)
		}
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("read added durable effects")
	}
	// Cursor scope binds the principal, project, and exact ordering.
	expect(t, f.call("GET", endpoint+"?cursor="+url.QueryEscape(first.Cursor), f.token, "", nil), 400)
	expect(t, f.call("GET", f.base()+"?cursor="+url.QueryEscape(first.Cursor), f.reader, "", nil), 400)
	worker := f.worker
	f.worker = ""
	adminPage := f.call("GET", endpoint+"?limit=2", f.admin, "", nil)
	expect(t, adminPage, 200)
	var adminFirst projectmap.Page[projectmap.Entry]
	decode(t, adminPage, &adminFirst)
	if adminFirst.Cursor == "" {
		t.Fatal("administrator did not receive a project cursor")
	}
	query := "?cursor=" + url.QueryEscape(adminFirst.Cursor)
	expect(t, f.call("GET", endpoint+query, f.admin, "", nil), 200)
	expect(t, f.call("GET", "/api/v1/projects/"+f.other+"/map/editorial", f.admin, "", nil), 200)
	expect(t, f.call("GET", "/api/v1/projects/"+f.other+"/map/editorial"+query, f.admin, "", nil), 400)
	f.worker = worker
	// Signed but malformed payloads must not silently become the first page.
	req := httptest.NewRequest("GET", endpoint, nil)
	req.SetPathValue("project_id", f.project)
	req.Header.Set("Authorization", "Bearer "+f.reader)
	req.Header.Set("X-FC-Instance", f.store.InstanceID())
	req.Header.Set("X-FC-Worker", f.worker)
	scope, err := f.store.Scope(req, "read")
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"", `{}`, `{"position":null,"id":"` + want[0].ID + `"}`, `{"position":-1,"id":"` + want[0].ID + `"}`, `{"position":1,"id":"bad"}`, `{"position":0,"id":"` + want[0].ID + `","extra":1}`} {
		bad := f.store.Cursor(scope, "map.editorial:position-id-asc:v1", raw)
		expect(t, f.call("GET", endpoint+"?cursor="+url.QueryEscape(bad), f.reader, "", nil), 400)
	}
	for _, query := range []string{"limit=0", "limit=11", "limit=2&limit=3", "kind=section", "archived=false", "cursor=bad", "cursor=", "worker=x"} {
		expect(t, f.call("GET", endpoint+"?"+query, f.reader, "", nil), 400)
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("refused read added durable effects")
	}
}

// Raw legacy create, state, receipt and digest captured from the actual
// a2e860f predecessor. Do not regenerate them with current codecs.
func TestMapPositionReplaysActualPredecessorReceipt(t *testing.T) {
	const rawRequest = `{"kind":"workstream","title":"  Named stream  ","description":"private description\n\t\u003cliteral\u003e","state":"editorial custom state","where":"where","next":"next","trigger":"","phases":[{"id":"phase_one","name":"Phase One","state":"in progress","archived":false},{"id":"phase_two","name":"Phase Two","state":"","archived":false}],"links":[{"label":"reference","url":"https://example.test/private?q=1\u0026x=2"}],"archived":false}`
	const rawState = `{"id":"map_entry_09f3c592b6a2610b039645fcf095894c","project_id":"project_90349bcd873d8ecaef1b4ecd87e90056","revision":1,"kind":"workstream","title":"Named stream","description":"private description\n\t\u003cliteral\u003e","state":"editorial custom state","where":"where","next":"next","trigger":"","phases":[{"id":"phase_one","name":"Phase One","state":"in progress","archived":false},{"id":"phase_two","name":"Phase Two","state":"","archived":false}],"links":[{"label":"reference","url":"https://example.test/private?q=1\u0026x=2"}],"archived":false,"created_at":"2026-12-04T19:30:47.890564481Z","updated_at":"2026-12-04T19:30:47.890564481Z"}`
	const rawReceipt = `{"id":"map_entry_09f3c592b6a2610b039645fcf095894c","revision":1,"outcome":"created"}`
	const fingerprint = "b552418c17c39df45b55dec43f1317a1739c935ff2939d63622adf9524342be8"
	const createdBy = "principal_85d9437bb99c8b02c43d28426d7d4707"
	f := setupWithMapSchema(t, func(ctx context.Context, s *core.Store) error {
		return s.EnsureSchema(ctx, "project_map", preSectionMigrations[:1]...)
	})
	f.project, f.worker = "project_90349bcd873d8ecaef1b4ecd87e90056", "worker_c9b8f5b8f0ea5c9aebbba274836087bb"
	var entry projectmap.Entry
	if err := json.Unmarshal([]byte(rawState), &entry); err != nil {
		t.Fatal(err)
	}
	var principal string
	if err := f.store.DB().QueryRow(`SELECT principal_id FROM credentials WHERE is_admin=1`).Scan(&principal); err != nil {
		t.Fatal(err)
	}
	for _, setup := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,?,3,'owner/predecessor-fixture')`, []any{f.project, "Predecessor project"}},
		{`INSERT INTO workers(project_id,id,name) VALUES(?,?,'Predecessor worker')`, []any{f.project, f.worker}},
		{`INSERT INTO project_map_entries(project_id,id,kind,title,state,archived,revision,state_json) VALUES(?,?,?,?,?,0,1,?)`, []any{f.project, entry.ID, entry.Kind, entry.Title, entry.State, rawState}},
		{`INSERT INTO project_map_entry_history(project_id,entry_id,revision,actor_id,state_json,created_at) VALUES(?,?,1,?,?,?)`, []any{f.project, entry.ID, createdBy, rawState, entry.CreatedAt}},
		{`INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json,created_at) VALUES(?,?,?,'map.entries.create','map.entries','position-original',?,?,?)`, []any{f.store.InstanceID(), principal, f.project, fingerprint, rawReceipt, entry.CreatedAt}},
	} {
		if _, err := f.store.DB().ExecContext(t.Context(), setup.sql, setup.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := projectmap.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	var live string
	if err := f.store.DB().QueryRow(`SELECT state_json FROM project_map_entries WHERE project_id=? AND id=?`, f.project, entry.ID).Scan(&live); err != nil || live != rawState {
		t.Fatalf("migration changed live predecessor state bytes: %v", err)
	}
	before := f.importState()
	for _, body := range []string{rawRequest, strings.TrimSuffix(rawRequest, "}") + `,"position":0}`} {
		replay := f.raw("POST", f.base(), f.admin, "position-original", []byte(body))
		expect(t, replay, 201)
		if strings.TrimSpace(replay.Body.String()) != rawReceipt {
			t.Fatal("predecessor receipt bytes changed")
		}
	}
	var retained string
	if err := f.store.DB().QueryRow(`SELECT state_json FROM project_map_entry_history WHERE project_id=? AND entry_id=? AND revision=1`, f.project, entry.ID).Scan(&retained); err != nil || retained != rawState {
		t.Fatal("predecessor row changed", err)
	}
	if !reflect.DeepEqual(before, f.importState()) {
		t.Fatal("legacy replay wrote durable state")
	}
}

func TestMapPositionCanonicalBytesHistoryAndExactReplay(t *testing.T) {
	f := setup(t)
	v := workstream()
	original := f.create("position-original", v)
	var old string
	if err := f.store.DB().QueryRow("SELECT state_json FROM project_map_entries WHERE project_id=? AND id=?", f.project, original.ID).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(old, `"position"`) {
		t.Fatal("zero changed legacy canonical bytes")
	}
	explicit, _ := json.Marshal(v)
	explicit = append(explicit[:len(explicit)-1], []byte(`,"position":0}`)...)
	retry := f.raw("POST", f.base(), f.token, "position-original", explicit)
	expect(t, retry, 201)
	var replay projectmap.Receipt
	decode(t, retry, &replay)
	if replay != original {
		t.Fatal(replay)
	}
	beforeConflict := f.counts()
	moved := v
	moved.Position = 1
	payload, err := json.Marshal(moved)
	if err != nil {
		t.Fatal(err)
	}
	conflict := f.raw("POST", f.base(), f.token, "position-original", payload)
	expect(t, conflict, 409)
	if !strings.Contains(conflict.Body.String(), `"code":"idempotency_conflict"`) {
		t.Fatal(conflict.Body.String())
	}
	if live := f.read(original.ID); live.Position != 0 || live.Revision != original.Revision || !reflect.DeepEqual(beforeConflict, f.counts()) {
		t.Fatal("position-only key conflict changed current or durable state", live)
	}
	v.Position = 1000000
	changed := f.replace(original.ID, "position-move", 1, v)
	expect(t, changed, 200)
	if f.read(original.ID).Position != 1000000 {
		t.Fatal("position was not persisted")
	}
	noOp := f.replace(original.ID, "position-noop", 2, v)
	expect(t, noOp, 200)
	var noop projectmap.Receipt
	decode(t, noOp, &noop)
	if noop.Outcome != "unchanged" || noop.Revision != 2 {
		t.Fatal(noop)
	}
	before := f.counts()
	retry = f.raw("POST", f.base(), f.token, "position-original", explicit)
	expect(t, retry, 201)
	var finalReplay projectmap.Receipt
	decode(t, retry, &finalReplay)
	if finalReplay != original {
		t.Fatal("old replay lost its original receipt", finalReplay)
	}
	if !reflect.DeepEqual(before, f.counts()) || f.read(original.ID).Position != 1000000 {
		t.Fatal("old replay altered moved entry")
	}
	w := f.call("GET", f.base()+"/"+original.ID+"/history/1", f.reader, "", nil)
	expect(t, w, 200)
	var historical projectmap.Revision
	decode(t, w, &historical)
	encoded, _ := json.Marshal(historical.State)
	if string(encoded) != old || historical.State.Position != 0 {
		t.Fatal("legacy history bytes changed")
	}
	if err := f.validate(); err != nil {
		t.Fatal("canonical snapshot/import compatibility", err)
	}
}

func TestMapSectionPartialUpdatePreservesOmittedFields(t *testing.T) {
	f := setup(t)
	created := f.create("section", projectmap.Editable{
		Kind: "section", Title: "Narrative", Description: "Retained description", Position: 7,
		Links: []projectmap.Link{{Label: "Spec", URL: "https://example.test/spec"}},
	})
	path := f.base() + "/" + created.ID
	want := f.read(created.ID)
	patch := func(key string, changes map[string]any) projectmap.Entry {
		t.Helper()
		response := f.call("PATCH", path, f.token, key, map[string]any{"expected_revision": want.Revision, "changes": changes})
		expect(t, response, 200)
		return f.read(created.ID)
	}
	got := patch("section-title", map[string]any{"title": "Updated narrative"})
	want.Title = "Updated narrative"
	want.Revision = 2
	want.UpdatedAt = got.UpdatedAt
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("title-only update changed omitted section fields: got %+v, want %+v", got, want)
	}
	got = patch("section-zero-position", map[string]any{"position": 0})
	want.Position = 0
	want.Revision = 3
	want.UpdatedAt = got.UpdatedAt
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("explicit position zero was not persisted independently: got %+v, want %+v", got, want)
	}
}

func TestMapSectionAndPositionValidation(t *testing.T) {
	f := setup(t)
	before := f.counts()
	for i, raw := range []string{`{"kind":"section","title":"x","position":null}`, `{"kind":"section","title":"x","position":-1}`, `{"kind":"section","title":"x","position":1000001}`, `{"kind":"section","title":"x","position":1.5}`, `{"kind":"section","title":"x","where":"x"}`, `{"kind":"section","title":"x","next":"x"}`, `{"kind":"section","title":"x","trigger":"x"}`, `{"kind":"section","title":"x","phases":[{"id":"p","name":"x"}]}`} {
		expect(t, f.raw("POST", f.base(), f.token, fmt.Sprintf("bad-section-%d", i), []byte(raw)), 400)
	}
	if !reflect.DeepEqual(before, f.counts()) {
		t.Fatal("invalid input wrote")
	}
	v := projectmap.Editable{Kind: "section", Title: "Narrative", Description: "# Heading\n\nLiteral <script>markup</script> and **bold**", State: "Draft", Position: 4, Links: []projectmap.Link{{Label: "Spec", URL: "https://example.test/spec"}}}
	created := f.create("section", v)
	current := f.read(created.ID)
	if current.Kind != "section" || current.Description != v.Description || current.Position != 4 || current.Phases == nil {
		t.Fatal(current)
	}
	w := f.call("GET", f.base()+"?kind=section", f.reader, "", nil)
	expect(t, w, 200)
	var page projectmap.Page[projectmap.Summary]
	decode(t, w, &page)
	if len(page.Items) != 1 || page.Items[0].ID != created.ID {
		t.Fatal(page)
	}
	doc := importDocument()
	doc.Entries[0].Entry = v
	imported := f.applyImport(f.previewImport(doc), "section-import")
	if imported.Created != 1 {
		t.Fatal(imported)
	}
	record := f.importRecord(0)
	if record.Document.Entries[0].Entry.Position != 4 || record.Document.Entries[0].Entry.Kind != "section" {
		t.Fatal(record)
	}
	v.Kind = "return_point"
	expect(t, f.replace(created.ID, "section-kind-change", 1, v), 400)
	if err := f.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMapEditorialContinuationIncludesCompleteActiveSection(t *testing.T) {
	f := setup(t)
	firstEntry := workstream()
	firstEntry.Position = 7
	firstID := f.create("editorial-workstream-first", firstEntry).ID
	section := projectmap.Editable{
		Kind: "section", Title: "Editorial section", Position: 12,
		Description: "A complete section retained on a later page", State: "Draft",
		Links: []projectmap.Link{{Label: "Design", URL: "https://example.test/design"}},
	}
	sectionID := f.create("editorial-section-next", section).ID
	want := f.read(sectionID)

	path := "/api/v1/projects/" + f.project + "/map/editorial?limit=1"
	first := f.call(http.MethodGet, path, f.reader, "", nil)
	expect(t, first, http.StatusOK)
	var firstPage projectmap.Page[projectmap.Entry]
	decode(t, first, &firstPage)
	if len(firstPage.Items) != 1 || firstPage.Items[0].ID != firstID || !firstPage.HasMore || firstPage.Cursor == "" {
		t.Fatalf("editorial page did not start with the first workstream: %+v", firstPage)
	}
	second := f.call(http.MethodGet, path+"&cursor="+url.QueryEscape(firstPage.Cursor), f.reader, "", nil)
	expect(t, second, http.StatusOK)
	var secondPage projectmap.Page[projectmap.Entry]
	decode(t, second, &secondPage)
	if len(secondPage.Items) != 1 || !reflect.DeepEqual(secondPage.Items[0], want) || secondPage.HasMore || secondPage.Cursor != "" {
		t.Fatalf("editorial continuation did not return the complete section: %+v", secondPage)
	}
}

func TestMapEditorialEmptyPage(t *testing.T) {
	f := setup(t)
	v := workstream()
	v.Archived = true
	f.create("archived-only", v)
	w := f.call("GET", "/api/v1/projects/"+f.project+"/map/editorial", f.reader, "", nil)
	expect(t, w, 200)
	var page projectmap.Page[projectmap.Entry]
	decode(t, w, &page)
	if page.Items == nil || len(page.Items) != 0 || page.HasMore || page.Cursor != "" {
		t.Fatal(page)
	}
}

func TestMapEditorialOversizedStoredStateReturnsSafeUnavailableWithoutWrites(t *testing.T) {
	for _, mode := range []string{"first_page", "same_position_cursor", "later_position_cursor", "lookahead_probe"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			for i := range 2 {
				entry := workstream()
				if mode != "same_position_cursor" {
					entry.Position = int64(i)
				}
				f.create(fmt.Sprintf("entry-%d", i), entry)
			}
			endpoint := "/api/v1/projects/" + f.project + "/map/editorial"
			w := f.call("GET", endpoint+"?limit=2", f.reader, "", nil)
			expect(t, w, 200)
			var full projectmap.Page[projectmap.Entry]
			decode(t, w, &full)
			if len(full.Items) != 2 || full.HasMore {
				t.Fatal("fixture must have two ordered entries", full)
			}
			target, valid := full.Items[1], full.Items[0]
			path := endpoint + "?limit=1"
			if mode == "first_page" {
				target, valid = valid, target
			} else if mode != "lookahead_probe" {
				w = f.call("GET", path, f.reader, "", nil)
				expect(t, w, 200)
				var first projectmap.Page[projectmap.Entry]
				decode(t, w, &first)
				if !first.HasMore || first.Cursor == "" {
					t.Fatal("fixture must provide a real continuation cursor", first)
				}
				path += "&cursor=" + url.QueryEscape(first.Cursor)
			}
			// Deliberately damage retained storage; normal admission rejects it.
			// SQLite character length is small enough while UTF-8 bytes exceed
			// the full-entry bound, including when the row is only a probe.
			target.Description = strings.Repeat("界", 32000)
			raw, err := json.Marshal(target)
			if err != nil {
				t.Fatal(err)
			}
			if utf8.RuneCount(raw) >= 64<<10 || len(raw) <= 96000 {
				t.Fatal("fixture must distinguish character and byte bounds")
			}
			if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE project_map_entries SET state_json=? WHERE project_id=? AND id=?`, string(raw), f.project, target.ID); err != nil {
				t.Fatal(err)
			}
			before := f.importState()
			w = f.call("GET", path, f.reader, "", nil)
			if w.Code != 503 {
				t.Errorf("oversized editorial state status=%d, want503: %s", w.Code, w.Body.String())
			}
			want := fmt.Sprintf("{\"error\":{\"code\":\"storage_unavailable\",\"message\":\"Stored project-map state is unavailable.\"},\"request_id\":%q}\n", w.Header().Get("X-Request-ID"))
			if w.Header().Get("X-Request-ID") == "" || w.Body.String() != want {
				t.Errorf("editorial read must return the exact safe storage error: %s", w.Body.String())
			}
			// Other stored content and the unchanged retained revision remain usable.
			expect(t, f.call("GET", f.base()+"/"+valid.ID, f.reader, "", nil), 200)
			expect(t, f.call("GET", f.base()+"/"+target.ID+"/history/1", f.reader, "", nil), 200)
			expect(t, f.call("GET", f.base(), f.reader, "", nil), 200)
			if !reflect.DeepEqual(before, f.importState()) {
				t.Fatal("read changed retained entries, history, receipts, events or other application state")
			}
		})
	}
}
