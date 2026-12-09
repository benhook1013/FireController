package server_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/apiroutes"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/presentation"
	"github.com/benhook1013/FireController/internal/publicsite"
	"github.com/benhook1013/FireController/internal/server"
)

type fixture struct {
	store      *core.Store
	handler    http.Handler
	admin, dir string
	calls      atomic.Int64
	offline    atomic.Bool
}

func setup(t *testing.T) *fixture {
	t.Helper()
	return setupInDir(t, filepath.Join(t.TempDir(), "private"))
}

func setupInDir(t *testing.T, dir string) *fixture {
	t.Helper()
	f := &fixture{dir: dir}
	var err error
	f.store, err = core.Open(context.Background(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	data, err := os.ReadFile(filepath.Join(f.dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	f.admin = strings.TrimSpace(string(data))
	f.handler = server.New(f.store, server.WithRepositoryResolver(func(ctx context.Context, repository string) (server.RepositoryIdentity, error) {
		f.calls.Add(1)
		if f.offline.Load() {
			return server.RepositoryIdentity{}, errors.New("private provider failure")
		}
		id := int64(1)
		if repository == "owner/two" {
			id = 2
		}
		return server.RepositoryIdentity{ID: id, FullName: repository}, nil
	}))
	return f
}

func request(handler http.Handler, method, path, token, key, worker, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if worker != "" {
		r.Header.Set("X-FC-Worker", worker)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func require(t *testing.T, w *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status=%d want=%d response=%s", w.Code, status, w.Body.String())
	}
	var value map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func (f *fixture) project(t *testing.T, repository string) string {
	t.Helper()
	value := require(t, request(f.handler, "POST", "/api/v1/projects", f.admin, core.NewID("key"), "", `{"name":"project","repository":"`+repository+`"}`), 200)
	return value["id"].(string)
}
func (f *fixture) worker(t *testing.T, project, name string) string {
	t.Helper()
	value := require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/workers", f.admin, core.NewID("key"), "", `{"name":"`+name+`"}`), 200)
	return value["id"].(string)
}
func (f *fixture) grant(t *testing.T, project, token string, write bool) string {
	t.Helper()
	sum := sha256.Sum256([]byte(token))
	permissions := `["read"]`
	if write {
		permissions = `["write","read"]`
	}
	value := require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/credentials", f.admin, core.NewID("key"), "", `{"token_sha256":"`+hex.EncodeToString(sum[:])+`","permissions":`+permissions+`}`), 200)
	return value["id"].(string)
}
func count(t *testing.T, store *core.Store, table string) int {
	t.Helper()
	var n int
	if err := store.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBootstrapRestartAndUnknownSchema(t *testing.T) {
	f := setup(t)
	instance := f.store.InstanceID()
	info, err := os.Stat(filepath.Join(f.dir, "bootstrap-admin.token"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("bootstrap credential permissions: %v %v", info, err)
	}
	require(t, request(f.handler, "GET", "/healthz", "", "", "", ""), 200)
	require(t, request(f.handler, "GET", "/readyz", "", "", "", ""), 200)
	require(t, request(f.handler, "GET", "/api/v1/instance", "", "", "", ""), 401)
	value := require(t, request(f.handler, "GET", "/api/v1/instance", f.admin, "", "", ""), 200)
	if value["instance_id"] != instance {
		t.Fatal("instance mismatch")
	}
	project := f.project(t, "owner/one")
	f.worker(t, project, "Builder")
	scopeRequest := httptest.NewRequest("GET", "/", nil)
	scopeRequest.SetPathValue("project_id", project)
	scopeRequest.Header.Set("Authorization", "Bearer "+f.admin)
	scope, err := f.store.Scope(scopeRequest, "read")
	if err != nil {
		t.Fatal(err)
	}
	cursor := f.store.Cursor(scope, "restart-proof", "after-id")
	if err = f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.store, err = core.Open(context.Background(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if f.store.InstanceID() != instance || count(t, f.store, "projects") != 1 || count(t, f.store, "workers") != 1 || count(t, f.store, "receipts") != 2 || count(t, f.store, "events") != 2 {
		t.Fatal("durable state or identity lost")
	}
	if after, err := f.store.ParseCursor(scope, "restart-proof", cursor); err != nil || after != "after-id" {
		t.Fatal("restart lost cursor signing identity")
	}
	if _, err = f.store.DB().Exec("PRAGMA user_version=99"); err != nil {
		t.Fatal(err)
	}
	if err = f.store.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(f.dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	unexpected, err := core.Open(context.Background(), f.dir)
	if unexpected != nil {
		_ = unexpected.Close()
		t.Fatal("newer schema accepted")
	}
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "schema_unsupported" {
		t.Fatalf("schema refusal: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(f.dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("unsupported schema database changed")
	}
}

func TestProjectCreationAuthenticatesAndReplaysBeforeProvider(t *testing.T) {
	f := setup(t)
	body := `{"name":"project","repository":"owner/one"}`
	require(t, request(f.handler, "POST", "/api/v1/projects", "", "first", "", body), 401)
	if f.calls.Load() != 0 {
		t.Fatal("unauthenticated provider call")
	}
	f.offline.Store(true)
	require(t, request(f.handler, "POST", "/api/v1/projects", f.admin, "first", "", body), 503)
	if count(t, f.store, "projects") != 0 || count(t, f.store, "events") != 0 || count(t, f.store, "receipts") != 0 {
		t.Fatal("failed verification wrote state")
	}
	f.offline.Store(false)
	first := request(f.handler, "POST", "/api/v1/projects", f.admin, "first", "", body)
	require(t, first, 200)
	calls := f.calls.Load()
	f.offline.Store(true)
	replay := request(f.handler, "POST", "/api/v1/projects", f.admin, "first", "", body)
	require(t, replay, 200)
	if first.Body.String() != replay.Body.String() || f.calls.Load() != calls {
		t.Fatal("replay changed receipt or called provider")
	}
	changed := request(f.handler, "POST", "/api/v1/projects", f.admin, "first", "", `{"name":"changed","repository":"owner/one"}`)
	require(t, changed, 409)
	if f.calls.Load() != calls || count(t, f.store, "projects") != 1 || count(t, f.store, "events") != 1 || count(t, f.store, "receipts") != 1 {
		t.Fatal("conflict called provider or changed state")
	}
	f.offline.Store(false)
	duplicate := require(t, request(f.handler, "POST", "/api/v1/projects", f.admin, "alias", "", `{"name":"alias","repository":"owner/renamed"}`), 409)
	if duplicate["error"].(map[string]any)["code"] != "repository_already_configured" {
		t.Fatal("stable repository identity not enforced")
	}
	require(t, request(server.New(f.store), "POST", "/api/v1/projects", f.admin, "missing", "", body), 503)
}

func TestProjectCreationPreservesOnlyTypedRepositoryNotFound(t *testing.T) {
	f := setup(t)
	const privateDetail = "private-resolver-detail"
	missing := server.New(f.store, server.WithRepositoryResolver(func(context.Context, string) (server.RepositoryIdentity, error) {
		return server.RepositoryIdentity{}, &core.Error{Code: "repository_not_found", Message: privateDetail, Status: http.StatusNotFound, Details: map[string]string{"secret": "must-not-escape"}}
	}))
	response := request(missing, "POST", "/api/v1/projects", f.admin, "missing-project", "", `{"name":"missing","repository":"owner/missing"}`)
	value := require(t, response, http.StatusNotFound)
	if value["error"].(map[string]any)["code"] != "repository_not_found" || strings.Contains(response.Body.String(), privateDetail) || strings.Contains(response.Body.String(), "must-not-escape") {
		t.Fatalf("unsafe or incorrect not-found response: %s", response.Body.String())
	}
	if count(t, f.store, "projects") != 0 || count(t, f.store, "events") != 0 || count(t, f.store, "receipts") != 0 {
		t.Fatal("not-found resolver wrote project state")
	}
	transient := server.New(f.store, server.WithRepositoryResolver(func(context.Context, string) (server.RepositoryIdentity, error) {
		return server.RepositoryIdentity{}, &core.Error{Code: "provider_rate_limited", Message: privateDetail, Status: http.StatusTooManyRequests}
	}))
	response = request(transient, "POST", "/api/v1/projects", f.admin, "transient-project", "", `{"name":"retry","repository":"owner/retry"}`)
	value = require(t, response, http.StatusServiceUnavailable)
	if value["error"].(map[string]any)["code"] != "provider_unavailable" || strings.Contains(response.Body.String(), privateDetail) {
		t.Fatalf("transient resolver failure was not safely normalized: %s", response.Body.String())
	}
	if count(t, f.store, "projects") != 0 || count(t, f.store, "events") != 0 || count(t, f.store, "receipts") != 0 {
		t.Fatal("transient resolver failure wrote project state")
	}
}

func TestProjectClientsWorkersAttributionAndRevocation(t *testing.T) {
	f := setup(t)
	p, q := f.project(t, "owner/one"), f.project(t, "owner/two")
	workerP, workerQ := f.worker(t, p, "Builder"), f.worker(t, q, "Builder")
	readToken, writeToken := "synthetic-read-credential-00000000000", "synthetic-write-credential-0000000000"
	f.grant(t, p, readToken, false)
	credential := f.grant(t, p, writeToken, true)
	calls := f.calls.Load()
	path := "/api/v1/projects/" + p + "/workers"
	require(t, request(f.handler, "GET", path, readToken, "", "", ""), 200)
	require(t, request(f.handler, "GET", "/api/v1/projects/"+q+"/workers", readToken, "", "", ""), 403)
	require(t, request(f.handler, "GET", path+"/"+workerQ, readToken, "", "", ""), 404)
	require(t, request(f.handler, "GET", path, writeToken, "", workerQ, ""), 404)
	require(t, request(f.handler, "POST", path, readToken, "read-only", "", `{"name":"other"}`), 403)
	require(t, request(f.handler, "POST", "/api/v1/projects", writeToken, "admin-denied", "", `{"name":"third","repository":"owner/third"}`), 403)
	require(t, request(f.handler, "GET", "/api/v1/instance", writeToken, "", "", ""), 200)
	first := request(f.handler, "POST", path, writeToken, "worker-create", "", `{"name":"other"}`)
	require(t, first, 200)
	changedActor := request(f.handler, "POST", path, writeToken, "worker-create", workerP, `{"name":"other"}`)
	require(t, changedActor, 409)
	beforeEvents := count(t, f.store, "events")
	require(t, request(f.handler, "DELETE", "/api/v1/projects/"+p+"/credentials/"+credential, f.admin, "revoke", "", ""), 200)
	require(t, request(f.handler, "POST", path, writeToken, "worker-create", "", `{"name":"other"}`), 401)
	require(t, request(f.handler, "GET", path, writeToken, "", "", ""), 401)
	if count(t, f.store, "events") != beforeEvents+1 || f.calls.Load() != calls {
		t.Fatal("revoked replay wrote state or ordinary operation called provider")
	}
	for _, token := range []string{f.admin, readToken, writeToken} {
		if strings.Contains(first.Body.String(), token) {
			t.Fatal("receipt exposed credential")
		}
	}
}

func TestStrictRequestsAndScopedPagination(t *testing.T) {
	f := setup(t)
	p, q := f.project(t, "owner/one"), f.project(t, "owner/two")
	path := "/api/v1/projects/" + p + "/workers"
	for _, body := range []string{`{"name":"one","name":"two"}`, `{"Name":"one"}`, `{"name":"one","secret":"PRIVATE_BODY"}`, `{"name":"one"}{}`, `{"name":"bad-\ud800"}`, `{"name":"bad-\udfff"}`, "{\"name\":\"bad-" + string([]byte{255}) + "\"}", `null`, strings.Repeat(" ", (256<<10)+1)} {
		w := request(f.handler, "POST", path, f.admin, core.NewID("key"), "", body)
		require(t, w, 400)
		if strings.Contains(w.Body.String(), "PRIVATE_BODY") || strings.Contains(w.Body.String(), f.admin) {
			t.Fatal("diagnostic exposed request or credential")
		}
	}
	if count(t, f.store, "workers") != 0 {
		t.Fatal("invalid request wrote worker")
	}
	f.worker(t, p, "one")
	f.worker(t, p, "two")
	value := require(t, request(f.handler, "GET", path+"?limit=1", f.admin, "", "", ""), 200)
	cursor := value["cursor"].(string)
	if value["has_more"] != true || cursor == "" {
		t.Fatal("missing bounded page cursor")
	}
	require(t, request(f.handler, "GET", "/api/v1/projects/"+q+"/workers?cursor="+cursor, f.admin, "", "", ""), 400)
	token := "synthetic-page-credential-00000000000"
	f.grant(t, p, token, false)
	require(t, request(f.handler, "GET", path+"?cursor="+cursor, token, "", "", ""), 400)
	require(t, request(f.handler, "GET", path+"?limit=101", f.admin, "", "", ""), 400)
	require(t, request(f.handler, "GET", path+"?limit=1&limit=2", f.admin, "", "", ""), 400)
	require(t, request(f.handler, "GET", path+"?cursor="+cursor, f.admin, "", "", ""), 200)
}

func TestProjectAndWorkerListsShareExactPaginationContract(t *testing.T) {
	f := setup(t)
	p, q := f.project(t, "owner/one"), f.project(t, "owner/two")
	w1, w2 := f.worker(t, p, "one"), f.worker(t, p, "two")
	f.worker(t, q, "other-project")
	calls := f.calls.Load()
	events, receipts := count(t, f.store, "events"), count(t, f.store, "receipts")
	for _, tc := range []struct {
		name, path string
		ids        []string
	}{
		{"projects", "/api/v1/projects", []string{p, q}},
		{"workers", "/api/v1/projects/" + p + "/workers", []string{w1, w2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := slices.Clone(tc.ids)
			if tc.name == "projects" {
				slices.Sort(want)
			}
			cursor := ""
			for page := range 2 {
				path := tc.path + "?limit=1"
				if cursor != "" {
					path += "&cursor=" + cursor
				}
				value := require(t, request(f.handler, "GET", path, f.admin, "", "", ""), 200)
				if (page == 0 && len(value) != 3) || (page == 1 && len(value) != 2) {
					t.Fatalf("pagination response has extra or missing fields: %v", value)
				}
				items, ok := value["items"].([]any)
				if !ok || len(items) != 1 {
					t.Fatalf("expected one item on page %d: %v", page, value)
				}
				item := items[0].(map[string]any)
				if item["id"] != want[page] {
					t.Fatalf("item skipped, duplicated or out of order: %v", item)
				}
				if tc.name == "workers" && (item["project_id"] != p || (item["name"] != "one" && item["name"] != "two")) {
					t.Fatalf("worker list escaped selected project: %v", item)
				}
				if tc.name == "projects" && (item["name"] != "project" || (item["repository"] != "owner/one" && item["repository"] != "owner/two")) {
					t.Fatalf("project item lost metadata: %v", item)
				}
				cursor, ok = value["cursor"].(string)
				if (page == 0 && !ok) || (page == 1 && value["cursor"] != nil) {
					t.Fatal("cursor must be present only when another page is available")
				}
				if value["has_more"] != (page == 0) || (page == 0 && cursor == "") || (page == 1 && cursor != "") {
					t.Fatalf("incorrect continuation on page %d: %v", page, value)
				}
			}
			for _, query := range []string{
				"status=active", "worker_id=unknown", "unknown=PRIVATE_FILTER", "limit=1&limit=2", "limit=1&limit=1",
				"cursor=&cursor=", "cursor=first&cursor=second", "cursor=&%63ursor=", "limit=1&%6cimit=2",
				"cursor=%zz", "limit=1;cursor=", "cursor=" + strings.Repeat("a", 4097), "cursor=" + strings.Repeat("a", (16<<10)+1),
			} {
				value := require(t, request(f.handler, "GET", tc.path+"?"+query, f.admin, "", "", ""), 400)
				if value["error"].(map[string]any)["code"] != "validation_failed" {
					t.Fatalf("unexpected query error: %v", value)
				}
			}
		})
	}
	if f.calls.Load() != calls || count(t, f.store, "events") != events || count(t, f.store, "receipts") != receipts {
		t.Fatal("list/pagination/query failures invoked provider or changed durable state")
	}
}

func TestWorkerFirstPageBindsOrdinaryPresentationRevision(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	id := f.worker(t, project, "Alpha")
	f.worker(t, project, "Beta")
	path := "/api/v1/projects/" + project + "/workers?limit=1"
	first := require(t, request(f.handler, "GET", path+"&presentation_revision=0", f.admin, "", "", ""), 200)
	if first["items"].([]any)[0].(map[string]any)["id"] != id || first["cursor"] == nil {
		t.Fatal(first)
	}
	require(t, request(f.handler, "GET", path+"&cursor="+first["cursor"].(string), f.admin, "", "", ""), 200)
	refused := require(t, request(f.handler, "GET", path+"&presentation_revision=1", f.admin, "", "", ""), 409)
	if refused["error"].(map[string]any)["code"] != "project_presentation_revision_conflict" {
		t.Fatal(refused)
	}
}

func TestWorkerListRetainsStableLegacyPagesWhenAppearanceIsUnavailable(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	ids := []string{f.worker(t, project, "one"), f.worker(t, project, "two")}
	slices.Sort(ids)
	if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE workers SET name=CASE WHEN id=? THEN 'Zulu' ELSE 'Alpha' END WHERE project_id=?`, ids[0], project); err != nil {
		t.Fatal(err)
	}
	if err := presentation.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/" + project + "/workers?limit=1"
	display := require(t, request(f.handler, "GET", path, f.admin, "", "", ""), 200)
	if item := display["items"].([]any)[0].(map[string]any); item["id"] != ids[1] {
		t.Fatalf("fixture did not put display order opposite to legacy order: %v", display)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO project_presentations(project_id,revision,state_json) VALUES(?,1,?)`, project, strings.Repeat(" ", 256<<10)); err != nil {
		t.Fatal(err)
	}
	require(t, request(f.handler, "GET", path+"&cursor="+display["cursor"].(string), f.admin, "", "", ""), 503)
	page := require(t, request(f.handler, "GET", path, f.admin, "", "", ""), 200)
	if item := page["items"].([]any)[0].(map[string]any); item["id"] != ids[0] {
		t.Fatalf("fallback did not start in legacy order: %v", page)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `DELETE FROM project_presentations WHERE project_id=?`, project); err != nil {
		t.Fatal(err)
	}
	page = require(t, request(f.handler, "GET", path+"&cursor="+page["cursor"].(string), f.admin, "", "", ""), 200)
	if item := page["items"].([]any)[0].(map[string]any); item["id"] != ids[1] || page["has_more"] != false {
		t.Fatalf("display recovery changed the established fallback walk: %v", page)
	}
}

func TestConcurrentKeysAndRepositoryBindingAreAtomic(t *testing.T) {
	f := setup(t)
	const contenders = 8
	var group sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, contenders)
	for i := 0; i < contenders; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			results <- request(f.handler, "POST", "/api/v1/projects", f.admin, core.NewID("key"), "", `{"name":"same","repository":"owner/one"}`)
		}()
	}
	group.Wait()
	close(results)
	winners := 0
	project := ""
	for result := range results {
		if result.Code == 200 {
			winners++
			project = require(t, result, 200)["id"].(string)
		} else {
			require(t, result, 409)
		}
	}
	if winners != 1 || count(t, f.store, "projects") != 1 || count(t, f.store, "events") != 1 || count(t, f.store, "receipts") != 1 {
		t.Fatal("repository race created partial or duplicate state")
	}
	results = make(chan *httptest.ResponseRecorder, contenders)
	for i := 0; i < contenders; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			results <- request(f.handler, "POST", "/api/v1/projects/"+project+"/workers", f.admin, "shared-key", "", `{"name":"Builder"}`)
		}()
	}
	group.Wait()
	close(results)
	first := ""
	for result := range results {
		require(t, result, 200)
		if first == "" {
			first = result.Body.String()
		} else if result.Body.String() != first {
			t.Fatal("concurrent key receipt differed")
		}
	}
	if count(t, f.store, "workers") != 1 || count(t, f.store, "events") != 2 || count(t, f.store, "receipts") != 2 {
		t.Fatal("same-key race created duplicate domain state")
	}
}

func TestStartupMigrationAndMutationFailuresRollback(t *testing.T) {
	f := setup(t)
	if err := f.store.EnsureSchema(context.Background(), "startup_probe", []string{"CREATE TABLE startup_probe(id INTEGER)", "INVALID DDL"}); err == nil {
		t.Fatal("failed startup schema succeeded")
	}
	var exists int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM sqlite_master WHERE name='startup_probe'").Scan(&exists); err != nil || exists != 0 {
		t.Fatal("partial startup schema")
	}
	p := f.project(t, "owner/one")
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("project_id", p)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	scope, err := f.store.Scope(r, "write")
	if err != nil {
		t.Fatal(err)
	}
	beforeEvents, beforeReceipts := count(t, f.store, "events"), count(t, f.store, "receipts")
	for _, encodeFailure := range []bool{false, true} {
		_, err = f.store.Mutate(context.Background(), scope, core.Mutation{Operation: "proof.fail", Target: "workers", Key: core.NewID("key"), Request: struct{}{}}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			if _, err := tx.ExecContext(ctx, "INSERT INTO workers(project_id,id,name) VALUES(?,?,?)", p, core.NewID("worker"), "rollback"); err != nil {
				return nil, err
			}
			if err := core.AppendEvent(ctx, tx, scope, "proof.failed", "rollback", 1, struct{}{}); err != nil {
				return nil, err
			}
			if encodeFailure {
				return make(chan int), nil
			}
			return nil, core.Fail("validation_failed", "Synthetic failure.", 400)
		})
		if err == nil {
			t.Fatal("failed mutation succeeded")
		}
	}
	if count(t, f.store, "workers") != 0 || count(t, f.store, "events") != beforeEvents || count(t, f.store, "receipts") != beforeReceipts {
		t.Fatal("failure left partial state/event/receipt")
	}
	_, err = f.store.Mutate(context.Background(), core.Scope{PrincipalID: scope.PrincipalID, ProjectID: p}, core.Mutation{Operation: "proof.forged", Target: "workers", Key: "forged", Request: struct{}{}}, func(context.Context, *sql.Tx) (any, error) { t.Fatal("forged scope callback"); return nil, nil })
	if err == nil {
		t.Fatal("forged unauthenticated scope accepted")
	}
}

func TestBusyWriteFailsBoundedlyAndRetrySucceeds(t *testing.T) {
	f := setup(t)
	p := f.project(t, "owner/one")
	conn, err := f.store.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	path := "/api/v1/projects/" + p + "/workers"
	start := time.Now()
	w := request(f.handler, "POST", path, f.admin, "busy-key", "", `{"name":"Builder"}`)
	value := require(t, w, 503)
	if value["error"].(map[string]any)["code"] != "overloaded" || time.Since(start) > time.Second {
		t.Fatal("busy write did not fail promptly")
	}
	if _, err = conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	require(t, request(f.handler, "POST", path, f.admin, "busy-key", "", `{"name":"Builder"}`), 200)
	if count(t, f.store, "workers") != 1 || count(t, f.store, "events") != 2 || count(t, f.store, "receipts") != 2 {
		t.Fatal("busy failure persisted partial state")
	}
}

func TestAdmissionCancellationAndCursorFilterBinding(t *testing.T) {
	f := setup(t)
	p := f.project(t, "owner/one")
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("project_id", p)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	scope, err := f.store.Scope(r, "write")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := f.store.Mutate(context.Background(), scope, core.Mutation{Operation: "proof.hold", Target: "probe", Key: "hold", Request: struct{}{}}, func(context.Context, *sql.Tx) (any, error) { close(entered); <-release; return struct{}{}, nil })
		done <- err
	}()
	defer func() {
		close(release)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("holder deadline")
		}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("holder did not enter")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = f.store.Mutate(ctx, scope, core.Mutation{Operation: "proof.cancel", Target: "probe", Key: "cancel", Request: struct{}{}}, func(context.Context, *sql.Tx) (any, error) {
		t.Error("cancelled admission called callback")
		return nil, nil
	})
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "overloaded" || time.Since(start) > time.Second {
		t.Fatalf("admission cancellation: %v", err)
	}
	cursor := f.store.Cursor(scope, "proof.cursor", "after-id")
	if _, err = f.store.ParseCursor(scope, "different-filter", cursor); err == nil {
		t.Fatal("filter-unbound cursor")
	}
	if value, err := f.store.ParseCursor(scope, "proof.cursor", cursor); err != nil || value != "after-id" {
		t.Fatal("cursor did not round trip")
	}
}

func TestExpectedInstanceGuardsReadsMutationsAndProviderWork(t *testing.T) {
	f := setup(t)
	p := f.project(t, "owner/one")
	worker := f.worker(t, p, "Builder")
	token := strings.Repeat("guard-token-", 4)
	f.grant(t, p, token, true)
	calls := f.calls.Load()
	events, receipts := count(t, f.store, "events"), count(t, f.store, "receipts")
	call := func(method, path, credential, body string, expected ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+credential)
		r.Header.Set("Idempotency-Key", "guard-key")
		for _, value := range expected {
			r.Header.Add("X-FC-Instance", value)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	paths := []struct{ method, path, credential, body string }{
		{"GET", "/api/v1/instance", token, ""},
		{"GET", "/api/v1/projects/" + p + "/workers/" + worker, token, ""},
		{"POST", "/api/v1/projects/" + p + "/workers", token, `{"name":"Unwanted"}`},
		{"POST", "/api/v1/projects", f.admin, `{"name":"Unwanted","repository":"owner/two"}`},
	}
	for _, tc := range paths {
		bad := require(t, call(tc.method, tc.path, tc.credential, tc.body, "instance-replaced"), 409)
		if bad["error"].(map[string]any)["code"] != "instance_mismatch" {
			t.Fatal("mismatch code missing")
		}
		for _, expected := range [][]string{{""}, {" padded "}, {"malformed instance"}, {"malformed\tinstance"}, {"malformed\u00a0instance"}, {string([]byte{255})}, {strings.Repeat("x", 129)}, {f.store.InstanceID(), f.store.InstanceID()}} {
			require(t, call(tc.method, tc.path, tc.credential, tc.body, expected...), 400)
		}
	}
	require(t, call("GET", "/api/v1/instance", "wrong-credential", "", "instance-replaced"), 401)
	require(t, call("GET", "/api/v1/instance", token, "", f.store.InstanceID()), 200)
	require(t, call("GET", "/api/v1/projects/"+p+"/workers/"+worker, token, "", f.store.InstanceID()), 200)
	// Existing bootstrap/raw API calls without a bound expected-instance header remain valid.
	require(t, call("GET", "/api/v1/instance", token, ""), 200)
	if f.calls.Load() != calls || count(t, f.store, "workers") != 1 || count(t, f.store, "projects") != 1 || count(t, f.store, "events") != events || count(t, f.store, "receipts") != receipts {
		t.Fatal("guard denial changed domain/provider state")
	}
}
func TestWriteDeadlineInterruptsStagedSQLiteAndKeepsKeyRetryable(t *testing.T) {
	// Run the expensive statement only in an externally bounded child. Losing
	// propagation to SQLite must fail this proof, never hang the parent suite.
	if len(os.Args) == 0 || os.Args[len(os.Args)-1] != "--write-deadline-child" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		child := exec.CommandContext(ctx, executable, "-test.run=^TestWriteDeadlineInterruptsStagedSQLiteAndKeepsKeyRetryable$", "-test.timeout=8s", "--", "--write-deadline-child")
		child.WaitDelay = time.Second
		if output, err := child.CombinedOutput(); err != nil {
			t.Fatalf("bounded write deadline child failed: %v: %s", err, output)
		}
		return
	}
	f := setup(t)
	project := f.project(t, "owner/one")
	calls := f.calls.Load()
	for _, shortParent := range []bool{false, true} {
		// workers.create stages its worker first, then AppendEvent executes this
		// trigger. Both staged domain and event work must disappear on expiry.
		domain := core.NewID("deadline")
		createTrigger := []string{`CREATE TRIGGER deadline_probe AFTER INSERT ON events WHEN NEW.event_type='workers.created' BEGIN
SELECT sum(x) FROM (WITH RECURSIVE counter(x) AS (VALUES(0) UNION ALL SELECT x+1 FROM counter WHERE x<1000000000) SELECT x FROM counter);
END`}
		if err := f.store.EnsureSchema(context.Background(), domain, createTrigger); err != nil {
			t.Fatal(err)
		}
		beforeWorkers, beforeEvents, beforeReceipts := count(t, f.store, "workers"), count(t, f.store, "events"), count(t, f.store, "receipts")
		key := core.NewID("key")
		body := `{"name":"` + key + `"}`
		path := "/api/v1/projects/" + project + "/workers"
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+f.admin)
		r.Header.Set("Idempotency-Key", key)
		ctx := context.Background()
		cancel := func() {}
		if shortParent {
			ctx, cancel = context.WithTimeout(ctx, 25*time.Millisecond)
		}
		r = r.WithContext(ctx)
		response := httptest.NewRecorder()
		start := time.Now()
		f.handler.ServeHTTP(response, r)
		elapsed := time.Since(start)
		cancel()
		value := require(t, response, 503)
		if value["error"].(map[string]any)["code"] != "overloaded" || elapsed > 4*time.Second || shortParent && elapsed > time.Second {
			t.Fatalf("write deadline did not return a prompt safe overload: %s", response.Body.String())
		}
		if !shortParent && elapsed < time.Second {
			t.Fatal("default deadline proof did not exercise the two-second write budget")
		}
		if count(t, f.store, "workers") != beforeWorkers || count(t, f.store, "events") != beforeEvents || count(t, f.store, "receipts") != beforeReceipts {
			t.Fatal("expired write left domain state, event or receipt")
		}
		if err := f.store.EnsureSchema(context.Background(), domain, createTrigger, []string{"DROP TRIGGER deadline_probe"}); err != nil {
			t.Fatal(err)
		}
		first := request(f.handler, "POST", path, f.admin, key, "", body)
		require(t, first, 200)
		replayed := request(f.handler, "POST", path, f.admin, key, "", body)
		require(t, replayed, 200)
		if first.Body.String() != replayed.Body.String() || count(t, f.store, "workers") != beforeWorkers+1 || count(t, f.store, "events") != beforeEvents+1 || count(t, f.store, "receipts") != beforeReceipts+1 {
			t.Fatal("same-key retry after expiry duplicated or lost atomic state")
		}
	}
	if f.calls.Load() != calls {
		t.Fatal("deadline/retry proof performed provider work")
	}
}

func TestCanceledCallbacksAndRealStorageFailureStayDistinct(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	scope, err := f.store.Scope(r, "write")
	if err != nil {
		t.Fatal(err)
	}
	mutation := core.Mutation{Operation: "proof.deadline", Target: "workers", Key: "cancel-before", Request: struct{}{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = f.store.Mutate(ctx, scope, mutation, func(context.Context, *sql.Tx) (any, error) {
		t.Fatal("pre-canceled mutation called callback")
		return nil, nil
	})
	assert := func(err error, code string, status int) {
		t.Helper()
		response := httptest.NewRecorder()
		core.WriteError(response, err)
		value := require(t, response, status)
		if value["error"].(map[string]any)["code"] != code || strings.Contains(response.Body.String(), "PRIVATE_SQL") {
			t.Fatalf("unsafe/wrong failure class: %s", response.Body.String())
		}
	}
	assert(err, "overloaded", 503)
	for _, returnError := range []bool{false, true} {
		beforeWorkers, beforeEvents, beforeReceipts := count(t, f.store, "workers"), count(t, f.store, "events"), count(t, f.store, "receipts")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		mutation.Key = core.NewID("key")
		_, err = f.store.Mutate(ctx, scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
			if _, err := tx.ExecContext(ctx, "INSERT INTO workers(project_id,id,name) VALUES(?,?,?)", project, core.NewID("worker"), mutation.Key); err != nil {
				return nil, err
			}
			if err := core.AppendEvent(ctx, tx, scope, "proof.staged", "worker", 1, struct{}{}); err != nil {
				return nil, err
			}
			<-ctx.Done()
			if returnError {
				return nil, sql.ErrTxDone
			}
			return struct{}{}, nil
		})
		cancel()
		assert(err, "overloaded", 503)
		if count(t, f.store, "workers") != beforeWorkers || count(t, f.store, "events") != beforeEvents || count(t, f.store, "receipts") != beforeReceipts {
			t.Fatal("callback expiry left partial state")
		}
		_, err = f.store.Mutate(context.Background(), scope, mutation, func(context.Context, *sql.Tx) (any, error) { return struct{}{}, nil })
		if err != nil {
			t.Fatalf("expired key could not retry: %v", err)
		}
	}
	mutation.Key = "real-storage-failure"
	_, err = f.store.Mutate(context.Background(), scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
		_, err := tx.ExecContext(ctx, "INSERT INTO PRIVATE_SQL_missing_table(id) VALUES(1)")
		return nil, err
	})
	assert(err, "storage_unavailable", 500)
	mutation.Key = "unexpected-completed-transaction"
	_, err = f.store.Mutate(context.Background(), scope, mutation, func(context.Context, *sql.Tx) (any, error) { return nil, sql.ErrTxDone })
	assert(err, "storage_unavailable", 500)
}

func TestProjectCreationAssignsCanonicalHandleInSameMutation(t *testing.T) {
	f := setup(t)
	const body = `{"name":"Release Tools","repository":"owner/one"}`
	path := "/api/v1/projects"
	const key = "canonical-project-handle"
	beforeEvents, beforeReceipts := count(t, f.store, "events"), count(t, f.store, "receipts")
	if _, err := f.store.DB().Exec(`CREATE TRIGGER fail_project_handle BEFORE INSERT ON project_handles BEGIN SELECT RAISE(ABORT,'synthetic project handle failure'); END`); err != nil {
		t.Fatal(err)
	}
	fault := require(t, request(f.handler, "POST", path, f.admin, key, "", body), http.StatusInternalServerError)
	if fault["error"].(map[string]any)["code"] != "storage_unavailable" {
		t.Fatal("handle insert fault was mistaken for a handle collision", fault)
	}
	if count(t, f.store, "projects") != 0 || count(t, f.store, "project_handles") != 0 || count(t, f.store, "events") != beforeEvents || count(t, f.store, "receipts") != beforeReceipts {
		t.Fatal("failed handle insertion did not roll back the project, event, and receipt")
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER fail_project_handle`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`CREATE TRIGGER fail_project_event BEFORE INSERT ON events WHEN NEW.event_type='projects.created' BEGIN SELECT RAISE(ABORT,'synthetic project event failure'); END`); err != nil {
		t.Fatal(err)
	}
	require(t, request(f.handler, "POST", path, f.admin, key, "", body), 500)
	if count(t, f.store, "projects") != 0 || count(t, f.store, "project_handles") != 0 {
		t.Fatal("failed project mutation did not roll back its rows")
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER fail_project_event`); err != nil {
		t.Fatal(err)
	}
	first := request(f.handler, "POST", path, f.admin, key, "", body)
	id := require(t, first, 200)["id"].(string)
	var handle string
	if err := f.store.DB().QueryRow(`SELECT handle FROM project_handles WHERE project_id=?`, id).Scan(&handle); err != nil || handle != "release-tools" {
		t.Fatal("new project did not receive its canonical handle", handle, err)
	}
	f.offline.Store(true)
	replay := request(f.handler, "POST", path, f.admin, key, "", body)
	if replay.Code != 200 || replay.Body.String() != first.Body.String() || count(t, f.store, "project_handles") != 1 {
		t.Fatal("exact project creation replay changed handle or receipt", replay.Code, replay.Body.String())
	}
}

func TestProjectHandleStaysStableAcrossExactReplay(t *testing.T) {
	f := setup(t)
	const path = "/api/v1/projects"
	handles := make(map[string]struct{})
	for _, repo := range []string{"owner/one", "owner/two"} {
		body := `{"name":"Release Tools","repository":"` + repo + `"}`
		key := core.NewID("key")
		first := request(f.handler, "POST", path, f.admin, key, "", body)
		id := require(t, first, 200)["id"].(string)
		read := func() string {
			t.Helper()
			var stored string
			err := f.store.DB().QueryRowContext(t.Context(), "SELECT handle FROM project_handles WHERE project_id=?", id).Scan(&stored)
			if err != nil || stored == "" {
				t.Fatalf("project creation did not store its handle: %q, %v", stored, err)
			}
			return stored
		}
		handle := read()
		replay := request(f.handler, "POST", path, f.admin, key, "", body)
		if replay.Code != 200 || replay.Body.String() != first.Body.String() || read() != handle {
			t.Fatal("ordinary project creation replay changed the receipt or stored handle")
		}
		handles[handle] = struct{}{}
	}
	if _, basic := handles["release-tools"]; !basic || len(handles) != 2 {
		t.Fatalf("distinct projects did not expose canonical disambiguated handles: %v", handles)
	}
}

func TestWorkerCreationReusesOnlyRetiredNames(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	path := "/api/v1/projects/" + project + "/workers"
	writer := "worker-name-reuse-writer"
	f.grant(t, project, writer, true)
	const body = `{"name":"Retiring"}`
	create := func(key string) *httptest.ResponseRecorder {
		return request(f.handler, "POST", path, writer, key, actor, body)
	}
	checkConflict := func(key string) {
		t.Helper()
		got := require(t, create(key), 409)
		if got["error"].(map[string]any)["code"] != "worker_already_configured" {
			t.Fatal("wrong active-name conflict", got)
		}
	}
	checkConflict("original-active")
	require(t, request(f.handler, "POST", path+"/"+target+"/retire", writer, "retire-original", actor, `{}`), 200)
	first := create("create-replacement")
	id := require(t, first, 200)["id"].(string)
	if id == target || id == "" {
		t.Fatal("replacement must receive a different retained worker identity", id)
	}
	replay := create("create-replacement")
	if replay.Code != 200 || replay.Body.String() != first.Body.String() {
		t.Fatal("exact replacement replay changed receipt", replay.Code, replay.Body.String())
	}
	checkConflict("replacement-active")
	for _, tc := range []struct {
		query string
		want  []string
	}{{"", []string{id}}, {"?include_retired=true", []string{id, target}}} {
		page := require(t, request(f.handler, "GET", path+tc.query, writer, "", "", ""), 200)
		var got []string
		for _, raw := range page["items"].([]any) {
			worker := raw.(map[string]any)
			if worker["name"] == "Retiring" {
				got = append(got, worker["id"].(string))
			}
		}
		slices.Sort(got)
		slices.Sort(tc.want)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("worker identities for query %q = %v, want %v", tc.query, got, tc.want)
		}
	}

	var total, retired int
	if err := f.store.DB().QueryRow(`SELECT count(*),count(r.worker_id) FROM workers w LEFT JOIN worker_retirements r ON r.project_id=w.project_id AND r.worker_id=w.id WHERE w.project_id=? AND w.name=?`, project, "Retiring").Scan(&total, &retired); err != nil || total != 2 || retired != 1 {
		t.Fatal("worker identities were not retained independently", total, retired, err)
	}
}

func TestProjectLocalConnectorRevocationPreservesAnotherProject(t *testing.T) {
	f := setup(t)
	a, b := f.project(t, "owner/one"), f.project(t, "owner/two")
	workerA, workerB := f.worker(t, a, "Worker A"), f.worker(t, b, "Worker B")
	const token = "synthetic-scoped-revocation-connector"
	credential := f.grant(t, a, token, true)
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO grants
		(credential_id,project_id,can_read,can_write,can_manage) VALUES(?,?,1,1,0)`, credential, b); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO connector_credentials
		(credential_id,project_id,worker_id) VALUES(?,?,?),(?,?,?)`, credential, a, workerA, credential, b, workerB); err != nil {
		t.Fatal(err)
	}
	projectRequest := func(method, project, worker, key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/v1/projects/"+project+"/workers", strings.NewReader(body)).WithContext(t.Context())
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-FC-Instance", f.store.InstanceID())
		r.Header.Set("X-FC-Worker", worker)
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	require(t, projectRequest("GET", a, workerA, "", ""), 200)
	require(t, projectRequest("GET", b, workerB, "", ""), 200)
	require(t, request(f.handler, "DELETE", "/api/v1/projects/"+a+"/credentials/"+credential, f.admin, "revoke-one-project", "", ""), 200)
	require(t, projectRequest("GET", a, workerA, "", ""), 401)
	require(t, projectRequest("GET", b, workerB, "", ""), 200)
	require(t, projectRequest("POST", b, workerB, "retained-project-write", `{"name":"Still authorized"}`), 200)
}

func TestControllerOriginProjectionAcrossMessageEventTransports(t *testing.T) {
	f, project, _, recipient, managerWorker := messageSetup(t)
	cursor := snapshotRequest(t, f, project, recipient)
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	server.RegisterMessageStream(mux, f.store, t.Context())
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	base := s.URL + "/api/v1/projects/" + project + "/message-events"

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	request := func(stream, controller bool) *http.Response {
		t.Helper()
		path := base
		if stream {
			path += "/stream"
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, path+"?cursor="+url.QueryEscape(cursor), nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+eventClientToken)
		r.Header.Set("X-FC-Worker", recipient)
		if controller {
			r.Header.Set(core.InboxOriginHeader, "controller-v1")
		}
		response, err := s.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != http.StatusOK || response.Header.Get("Vary") != core.InboxOriginHeader {
			t.Fatalf("message event response: %d, vary %q", response.StatusCode, response.Header.Get("Vary"))
		}
		return response
	}

	active := request(true, true)
	defer active.Body.Close()
	reader := bufio.NewReader(active.Body)
	if ready := readPage(t, reader); len(ready.Items) != 0 {
		t.Fatalf("new stream delivered history: %+v", ready)
	}

	const privateBody = "synthetic private controller notice"
	var notice string
	err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		notice, err = inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: project, PrincipalID: "service-test"}, "test-stream-controller-notice", recipient, privateBody)
		return err
	})
	if err != nil || notice == "" {
		t.Fatal("publish test notice", err)
	}
	assertControllerPage := func(page core.EventPage) {
		t.Helper()
		if len(page.Items) != 1 || page.Items[0].ResourceID != notice || page.Items[0].Type != "message.sent" {
			t.Fatalf("controller-origin notice missing: %+v", page)
		}
		var payload map[string]any
		err := json.Unmarshal(page.Items[0].Payload, &payload)
		if err != nil || payload["origin_kind"] != "controller" || strings.Contains(string(page.Items[0].Payload), privateBody) {
			t.Fatalf("unexpected origin projection: %s (%v)", page.Items[0].Payload, err)
		}
	}
	sent := readPage(t, reader)
	assertControllerPage(sent)

	defaultStream := request(true, false)
	if page := readPage(t, bufio.NewReader(defaultStream.Body)); len(page.Items) != 0 {
		t.Fatalf("default stream included controller notice: %+v", page)
	}
	defaultStream.Body.Close()

	for _, controller := range []bool{false, true} {
		response := request(false, controller)
		var page core.EventPage
		err := json.NewDecoder(response.Body).Decode(&page)
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if controller {
			assertControllerPage(page)
		} else if len(page.Items) != 0 {
			t.Fatalf("default replay included controller notice: %+v", page)
		}
	}
	// Manager acknowledgement naturally persists actor attribution, unlike the
	// send event's inbox body. Both deliveries must still project it away.
	cursor = sent.Cursor
	const manager = "controller-event-manager"
	projectManagerGrant(t, f, project, manager)
	ackPath := "/api/v1/projects/" + project + "/messages/" + notice + "/ack"
	retirementJSON(t, f, http.MethodPost, ackPath, manager, managerWorker, map[string]string{"worker_id": recipient}, http.StatusOK)
	var storedActor string
	if err := f.store.DB().QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.actor_worker_id') FROM events WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`, project, notice).Scan(&storedActor); err != nil || storedActor != managerWorker {
		t.Fatalf("ordinary acknowledgement did not retain acting worker: got %q, err %v", storedActor, err)
	}
	assertAcknowledged := func(page core.EventPage) {
		t.Helper()
		if len(page.Items) != 1 || page.Items[0].Type != "message.acknowledged" || page.Items[0].ResourceID != notice {
			t.Fatalf("expected Controller acknowledgement: %+v", page)
		}
		var payload map[string]any
		if err := json.Unmarshal(page.Items[0].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, hasActor := payload["actor_worker_id"]; hasActor || payload["origin_kind"] != "controller" {
			t.Fatalf("acknowledgement projection did not redact actor attribution: %s", page.Items[0].Payload)
		}
	}
	assertAcknowledged(readPage(t, reader))
	replayed := request(false, true)
	defer replayed.Body.Close()
	var page core.EventPage
	if err := json.NewDecoder(replayed.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	assertAcknowledged(page)

	defaultReplay := request(false, false)
	defer defaultReplay.Body.Close()
	var defaultPage core.EventPage
	if err := json.NewDecoder(defaultReplay.Body).Decode(&defaultPage); err != nil {
		t.Fatal(err)
	}
	if len(defaultPage.Items) != 0 {
		t.Fatalf("default replay included Controller acknowledgement: %+v", defaultPage)
	}
}

func TestAssignmentSelectionAcrossMessageEventTransports(t *testing.T) {
	f, project, sender, recipient, dispatcher := messageSetup(t)
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	cursor := snapshotRequest(t, f, project, recipient)
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	server.RegisterMessageStream(mux, f.store, t.Context())
	server.RegisterProjectStream(mux, f.store, t.Context())
	jobs.Register(mux, f.store)
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()

	requestWithOrigin := func(path, selection string, controller bool, wantStatus int) *http.Response {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/api/v1/projects/"+project+"/"+path+"?cursor="+url.QueryEscape(cursor)+selection, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+eventClientToken)
		r.Header.Set("X-FC-Worker", recipient)
		if controller {
			r.Header.Set(core.InboxOriginHeader, "controller-v1")
		}
		resp, err := s.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		if resp.StatusCode != wantStatus {
			t.Fatalf("%s%s: status %d, want %d", path, selection, resp.StatusCode, wantStatus)
		}
		return resp
	}

	request := func(path, selection string, wantStatus int) *http.Response {
		t.Helper()
		return requestWithOrigin(path, selection, true, wantStatus)
	}

	const streamPath = "message-events/stream"
	var activeStreams []*http.Response
	var activeReaders []*bufio.Reader
	for _, controller := range []bool{false, true} {
		active := requestWithOrigin(streamPath, "&include_assignments=true", controller, http.StatusOK)
		reader := bufio.NewReader(active.Body)
		// The ready page is emitted only after the stream subscribes. Neither
		// stream can satisfy this check by replaying a precommitted assignment.
		if page := readPage(t, reader); len(page.Items) != 0 {
			t.Fatalf("unexpected readiness page (controller origin %t): %+v", controller, page)
		}
		activeStreams = append(activeStreams, active)
		activeReaders = append(activeReaders, reader)
	}

	create := func(worker, key string) string {
		t.Helper()
		body, err := json.Marshal(map[string]string{"title": "Fixture assignment", "worker_id": worker})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/projects/"+project+"/jobs", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+eventClientToken)
		r.Header.Set("X-FC-Worker", dispatcher)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		value := require(t, w, http.StatusCreated)
		id, ok := value["id"].(string)
		if !ok || id == "" {
			t.Fatal("assignment receipt lacks a job ID")
		}
		return id
	}
	create(sender, "assignment-for-other-worker")
	jobID := create(recipient, "assignment-for-selected-worker")

	assertAssignment := func(page core.EventPage) {
		t.Helper()
		if len(page.Items) != 1 || page.Items[0].Type != "job.assigned" || page.Items[0].ResourceID != jobID {
			t.Fatalf("expected only selected worker's assignment: %+v", page)
		}
	}
	for i, reader := range activeReaders {
		assertAssignment(readPage(t, reader))
		activeStreams[i].Body.Close()
	}
	t.Run("supported selections with and without Controller origin", func(t *testing.T) {
		for _, controller := range []bool{false, true} {
			for _, selection := range []string{"", "&include_assignments=false", "&include_assignments=true"} {
				resp := requestWithOrigin("message-events", selection, controller, http.StatusOK)
				var page core.EventPage
				if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if selection == "&include_assignments=true" {
					assertAssignment(page)
				} else if len(page.Items) != 0 {
					t.Fatalf("assignment escaped message-only selection %q (controller origin %t): %+v", selection, controller, page)
				}
			}
		}
		type messageOnlyStream struct {
			response   *http.Response
			reader     *bufio.Reader
			selection  string
			controller bool
		}
		var excluded []messageOnlyStream
		for _, controller := range []bool{false, true} {
			for _, selection := range []string{"", "&include_assignments=false"} {
				stream := requestWithOrigin(streamPath, selection, controller, http.StatusOK)
				streamReader := bufio.NewReader(stream.Body)
				if page := readPage(t, streamReader); len(page.Items) != 0 {
					t.Fatalf("message-only stream %q (controller origin %t) replayed an assignment: %+v", selection, controller, page)
				}
				excluded = append(excluded, messageOnlyStream{stream, streamReader, selection, controller})
			}
		}
		create(recipient, "assignment-after-message-only-readiness")
		message := sendMessage(t, f, project, sender, recipient, "Included after assignments", "message-only-stream-fixture")
		for _, stream := range excluded {
			if page := readPage(t, stream.reader); len(page.Items) != 1 || page.Items[0].Type != "message.sent" || page.Items[0].ResourceID != message.ID {
				t.Fatalf("message-only stream %q (controller origin %t) did not continue past excluded assignments: %+v", stream.selection, stream.controller, page)
			}
			stream.response.Body.Close()
		}
	})
	t.Run("selection validation", func(t *testing.T) {
		for _, selection := range []string{"&include_assignments=", "&include_assignments=TRUE", "&include_assignments=1", "&include_assignments=true&include_assignments=false"} {
			for _, path := range []string{"message-events", streamPath} {
				request(path, selection, http.StatusBadRequest).Body.Close()
			}
		}
		cursor = projectStreamCursor(t, f, project, recipient, eventClientToken)
		projectFeed := request("project-events/stream", "", http.StatusOK)
		readProjectStreamPage(t, bufio.NewReader(projectFeed.Body))
		projectFeed.Body.Close()
		request("project-events/stream", "&include_assignments=true", http.StatusBadRequest).Body.Close()
	})
}

func TestAssignmentReplayRecoversAcrossInboxImport(t *testing.T) {
	f, project, sender, recipient, _ := messageSetup(t)
	original := snapshotRequest(t, f, project, recipient)
	root := "/api/v1/projects/" + project
	snapshotRoute := root + "/inbox/" + recipient + "/snapshot"
	eventsRoute := root + "/message-events"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	scope := core.Scope{ProjectID: project, PrincipalID: "service-test"}
	append := func(kind, id, worker string, revision int64) {
		t.Helper()
		if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if kind == "inbox.resync" {
				return core.AppendInboxResync(ctx, tx, scope, worker, revision)
			}
			return core.AppendEvent(ctx, tx, scope, kind, id, revision, map[string]string{
				"recipient_worker_id": worker,
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	finite := func(cursor, options string, status int) core.EventPage {
		t.Helper()
		w := request(f.handler, http.MethodGet, eventsRoute+"?cursor="+url.QueryEscape(cursor)+options, eventClientToken, "", recipient, "")
		require(t, w, status)
		var page core.EventPage
		if status == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
		}
		return page
	}
	check := func(page core.EventPage, id, kind string, more bool) {
		t.Helper()
		if len(page.Items) != 1 || page.Items[0].ResourceID != id || page.Items[0].Type != kind ||
			page.HasMore != more || page.Cursor == "" {
			t.Fatalf("unexpected %s page: %+v", id, page)
		}
	}
	var preSnapshotMessage string
	recovery := func(cursor string) string {
		t.Helper()
		w := request(f.handler, http.MethodGet, snapshotRoute+"?assignment_after="+url.QueryEscape(cursor), eventClientToken, "", recipient, "")
		value := require(t, w, http.StatusOK)
		if preSnapshotMessage != "" {
			var snapshot struct {
				Inbox struct{ Items []struct{ ID string } }
			}
			if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, item := range snapshot.Inbox.Items {
				found = found || item.ID == preSnapshotMessage
			}
			if !found {
				t.Fatal("assignment recovery dropped the pre-snapshot inbox message")
			}
		}
		if got, _ := value["event_cursor"].(string); got != "" {
			return got
		}
		t.Fatal("recovery snapshot omitted its event cursor")
		return ""
	}

	append("job.assigned", "prefix", recipient, 1)
	append("inbox.resync", "", recipient, 1)
	append("job.unassigned", "first-gap", recipient, 2)
	append("job.assigned", "second-gap", recipient, 3)
	append("job.assigned", "different-worker", sender, 1)
	olderMessage := sendMessage(t, f, project, sender, recipient, "Included by the next snapshot page", "recovery-older-message").ID
	preSnapshotMessage = sendMessage(t, f, project, sender, recipient, "Included by snapshot, not replay", "recovery-old-message").ID
	const assignment = "&include_assignments=true"
	prefix := finite(original, assignment, http.StatusOK)
	check(prefix, "prefix", "job.assigned", true)
	barrier := request(f.handler, http.MethodGet, eventsRoute+"?cursor="+url.QueryEscape(prefix.Cursor)+assignment, eventClientToken, "", recipient, "")
	barrierValue := require(t, barrier, http.StatusConflict)
	if failure, ok := barrierValue["error"].(map[string]any); !ok || failure["code"] != "resync_required" {
		t.Fatalf("import barrier lost recovery signal: %+v", barrierValue)
	}
	split := recovery(prefix.Cursor)
	// Recovery retains inbox pagination. A previous inbox item omitted
	// by limit=1 is still reachable on the next snapshot page, not replay.
	type inboxPage struct {
		Inbox struct {
			Items   []struct{ ID string }
			Cursor  string
			HasMore bool `json:"has_more"`
		}
		EventCursor string `json:"event_cursor"`
	}
	readRecoveryPage := func(query, wantID string) inboxPage {
		t.Helper()
		w := request(f.handler, http.MethodGet, snapshotRoute+"?newest=true&limit=1&"+query, eventClientToken, "", recipient, "")
		require(t, w, http.StatusOK)
		var page inboxPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Inbox.Items) != 1 || page.Inbox.Items[0].ID != wantID {
			t.Fatalf("unexpected recovery inbox page: %+v (%v)", page, err)
		}
		return page
	}
	firstPage := readRecoveryPage("assignment_after="+url.QueryEscape(prefix.Cursor), preSnapshotMessage)
	if !firstPage.Inbox.HasMore || firstPage.Inbox.Cursor == "" || firstPage.EventCursor != split {
		t.Fatalf("recovery lost the split replay position or inbox continuation: %+v", firstPage)
	}
	readRecoveryPage("cursor="+url.QueryEscape(firstPage.Inbox.Cursor), olderMessage)
	legacy := snapshotRequest(t, f, project, recipient)
	if legacy == split {
		t.Fatal("opt-in recovery lost the old assignment position")
	}
	if page := finite(legacy, assignment, http.StatusOK); len(page.Items) != 0 || page.Cursor != legacy {
		t.Fatalf("legacy snapshot unexpectedly replayed old attention: %+v", page)
	}
	finite(split, "", http.StatusBadRequest)
	finite(split, "&include_assignments=false", http.StatusBadRequest)
	require(t, request(f.handler, http.MethodGet, snapshotRoute+"?assignment_after=", eventClientToken, "", recipient, ""), http.StatusBadRequest)
	require(t, request(f.handler, http.MethodGet, snapshotRoute+"?assignment_after=bad", eventClientToken, "", recipient, ""), http.StatusBadRequest)
	require(t, request(f.handler, http.MethodGet, root+"/inbox/"+sender+"/snapshot?assignment_after="+url.QueryEscape(split), eventClientToken, "", sender, ""), http.StatusBadRequest)

	append("job.assigned", "after-snapshot", recipient, 4)
	message := sendMessage(t, f, project, sender, recipient, "Recorded after the recovery snapshot", "recovery-new-message")
	expired := time.Now().UTC().Add(-8 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := f.store.DB().ExecContext(ctx, "UPDATE events SET created_at=? WHERE project_id=? AND event_type='message.sent' AND resource_id=?", expired, project, preSnapshotMessage); err != nil {
		t.Fatal(err)
	}
	first := finite(split, assignment+"&limit=1", http.StatusOK)
	check(first, "first-gap", "job.unassigned", true)
	second := finite(first.Cursor, assignment+"&limit=1", http.StatusOK)
	check(second, "second-gap", "job.assigned", true)
	third := finite(second.Cursor, assignment+"&limit=1&wait_ms=100", http.StatusOK)
	check(third, "after-snapshot", "job.assigned", true)
	last := finite(third.Cursor, assignment+"&limit=1", http.StatusOK)
	check(last, message.ID, "message.sent", false)
	if page := finite(last.Cursor, "", http.StatusOK); len(page.Items) != 0 || page.Cursor != last.Cursor {
		t.Fatalf("converged cursor did not return to ordinary mode: %+v", page)
	}

	h := streamServer(t, f, t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.URL+eventsRoute+"/stream?cursor="+url.QueryEscape(first.Cursor)+assignment+"&limit=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+eventClientToken)
	req.Header.Set("X-FC-Worker", recipient)
	resp, err := h.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("split cursor stream status %d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	check(readPage(t, reader), "second-gap", "job.assigned", true)
	check(readPage(t, reader), "after-snapshot", "job.assigned", true)
	check(readPage(t, reader), message.ID, "message.sent", false)
	resp.Body.Close()

	append("inbox.resync", "", recipient, 2)
	append("job.unassigned", "second-import-gap", recipient, 5)
	// Replay the old split before requesting a recovery snapshot. It must
	// deliver only entries before the second import marker, then signal it.
	beforeImport := finite(first.Cursor, assignment+"&limit=1", http.StatusOK)
	check(beforeImport, "second-gap", "job.assigned", true)
	beforeImport = finite(beforeImport.Cursor, assignment+"&limit=1", http.StatusOK)
	check(beforeImport, "after-snapshot", "job.assigned", true)
	beforeImport = finite(beforeImport.Cursor, assignment+"&limit=1", http.StatusOK)
	check(beforeImport, message.ID, "message.sent", true)
	secondBarrier := request(f.handler, http.MethodGet, eventsRoute+"?cursor="+url.QueryEscape(beforeImport.Cursor)+assignment, eventClientToken, "", recipient, "")
	if failure, ok := require(t, secondBarrier, http.StatusConflict)["error"].(map[string]any); !ok || failure["code"] != "resync_required" {
		t.Fatalf("second import did not request recovery: %+v", failure)
	}
	again := recovery(first.Cursor)
	again1 := finite(again, assignment+"&limit=1", http.StatusOK)
	check(again1, "second-gap", "job.assigned", true)
	again2 := finite(again1.Cursor, assignment+"&limit=1", http.StatusOK)
	check(again2, "after-snapshot", "job.assigned", true)
	check(finite(again2.Cursor, assignment+"&limit=1", http.StatusOK), "second-import-gap", "job.unassigned", false)
	if _, err := f.store.DB().ExecContext(ctx, "UPDATE events SET created_at=? WHERE project_id=? AND resource_id='first-gap'", expired, project); err != nil {
		t.Fatal(err)
	}
	// Replay cached a floor before the fixture aged this event directly. Reopen the
	// same store so the expiry assertion reads the retained timestamps afresh.
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f = setupInDir(t, f.dir)
	registerMessages(t, f)
	expiredReplay := request(f.handler, http.MethodGet, eventsRoute+"?cursor="+url.QueryEscape(split)+assignment, eventClientToken, "", recipient, "")
	value := require(t, expiredReplay, http.StatusConflict)
	if failure, ok := value["error"].(map[string]any); !ok || failure["code"] != "resync_required" {
		t.Fatalf("split cursor expiry lost recovery signal: %+v", value)
	}
	expiredSnapshot := request(f.handler, http.MethodGet, snapshotRoute+"?assignment_after="+url.QueryEscape(split), eventClientToken, "", recipient, "")
	recoveryFailure := require(t, expiredSnapshot, http.StatusConflict)
	if failure, ok := recoveryFailure["error"].(map[string]any); !ok || failure["code"] != "resync_required" {
		t.Fatalf("expired snapshot recovery lost resync signal: %+v", recoveryFailure)
	}
	if _, hasCursor := recoveryFailure["event_cursor"]; hasCursor {
		t.Fatalf("expired snapshot recovery returned a cursor: %+v", recoveryFailure)
	}
	fresh := snapshotRequest(t, f, project, recipient)
	if page := finite(fresh, assignment, http.StatusOK); len(page.Items) != 0 || page.Cursor != fresh {
		t.Fatalf("fresh recovery reused the expired assignment position: %+v", page)
	}
	if err := jobs.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	jobRoutes := http.NewServeMux()
	jobs.Register(jobRoutes, f.store)
	listURL := root + "/jobs?worker_id=" + url.QueryEscape(recipient)
	require(t, request(jobRoutes, http.MethodGet, listURL, eventClientToken, "", recipient, ""), http.StatusOK)
	created := require(t, request(jobRoutes, http.MethodPost, root+"/jobs", f.admin, "fresh-recovery-job", "", `{"title":"Assignment after reconciliation","worker_id":"`+recipient+`"}`), http.StatusCreated)
	id, ok := created["id"].(string)
	if !ok || id == "" {
		t.Fatalf("missing new job ID: %+v", created)
	}
	check(finite(fresh, assignment, http.StatusOK), id, "job.assigned", false)
}

func TestAssignmentRecoveryKeepsFirstSnapshotCursorAndReconcilesNativeJobs(t *testing.T) {
	f, project, sender, recipient, _ := messageSetup(t)
	root := "/api/v1/projects/" + project
	snapshotRoute := root + "/inbox/" + recipient + "/snapshot"
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	jobRoutes := http.NewServeMux()
	jobs.Register(jobRoutes, f.store)
	createJob := func(key, owner string) string {
		t.Helper()
		body, err := json.Marshal(map[string]string{"title": key, "worker_id": owner})
		if err != nil {
			t.Fatal(err)
		}
		value := require(t, request(jobRoutes, http.MethodPost, root+"/jobs", f.admin, key, "", string(body)), http.StatusCreated)
		id, _ := value["id"].(string)
		if id == "" {
			t.Fatalf("job creation did not return an ID: %+v", value)
		}
		return id
	}
	type inboxPage struct {
		Inbox struct {
			Items   []struct{ ID string }
			Cursor  string
			HasMore bool `json:"has_more"`
		}
		EventCursor string `json:"event_cursor"`
	}
	readPage := func(query string) inboxPage {
		t.Helper()
		w := request(f.handler, http.MethodGet, snapshotRoute+"?newest=true&limit=1&"+query, eventClientToken, "", recipient, "")
		require(t, w, http.StatusOK)
		var page inboxPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.EventCursor == "" {
			t.Fatalf("snapshot page omitted its replay position: %+v (%v)", page, err)
		}
		return page
	}
	replay := func(cursor string) []core.Event {
		t.Helper()
		path := root + "/message-events?include_assignments=true&cursor=" + url.QueryEscape(cursor)
		w := request(f.handler, http.MethodGet, path, eventClientToken, "", recipient, "")
		require(t, w, http.StatusOK)
		var page core.EventPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.HasMore {
			t.Fatalf("expected a complete replay page: %+v (%v)", page, err)
		}
		return page.Items
	}

	prior := snapshotRequest(t, f, project, recipient)
	older := core.NewID("msg")
	imported := inbox.PreparedMessage{
		SourceKey: "first-page-older", SenderWorkerID: sender, RecipientWorkerID: recipient,
		Body: "Older imported message", CreatedAt: "2024-02-02T15:05:06Z",
	}
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		if err := inbox.InsertPreparedMessage(ctx, tx, project, older, core.NewID("conv"), "", imported); err != nil {
			return err
		}
		return core.AppendInboxResync(ctx, tx, core.Scope{ProjectID: project, PrincipalID: "service-test"}, recipient, 1)
	}); err != nil {
		t.Fatal(err)
	}
	eventRoute := root + "/message-events?cursor=" + url.QueryEscape(prior)
	blocked := request(f.handler, http.MethodGet, eventRoute+"&include_assignments=true", eventClientToken, "", recipient, "")
	require(t, blocked, http.StatusConflict)
	if !strings.Contains(blocked.Body.String(), "assignment_after") || !strings.Contains(blocked.Body.String(), "include_assignments=true") {
		t.Fatal("import barrier did not explain assignment-preserving recovery")
	}
	messageOnly := request(f.handler, http.MethodGet, eventRoute, eventClientToken, "", recipient, "")
	require(t, messageOnly, http.StatusConflict)
	if strings.Contains(messageOnly.Body.String(), "assignment_after") {
		t.Fatal("message-only import barrier changed recovery guidance")
	}
	existingJob := createJob("assignment-before-recovery", recipient)
	newer := sendMessage(t, f, project, sender, recipient, "Newest at snapshot", "first-page-newer")
	first := readPage("assignment_after=" + url.QueryEscape(prior))
	if len(first.Inbox.Items) != 1 || first.Inbox.Items[0].ID != newer.ID || !first.Inbox.HasMore || first.Inbox.Cursor == "" {
		t.Fatalf("first snapshot did not capture the newest message: %+v", first)
	}

	between := sendMessage(t, f, project, sender, recipient, "Arrived between pages", "between-pages")
	continuation := readPage("cursor=" + url.QueryEscape(first.Inbox.Cursor))
	if len(continuation.Inbox.Items) != 1 || continuation.Inbox.Items[0].ID != older || continuation.EventCursor == first.EventCursor {
		t.Fatalf("continuation must page older items with a separate replay position: %+v", continuation)
	}
	if got := replay(first.EventCursor); len(got) != 2 || got[0].Type != "job.assigned" || got[0].ResourceID != existingJob ||
		got[1].Type != "message.sent" || got[1].ResourceID != between.ID {
		t.Fatalf("first snapshot cursor did not preserve the pending assignment and inter-page message: %+v", got)
	}
	if got := replay(continuation.EventCursor); len(got) != 0 {
		t.Fatalf("continuation cursor replayed events already covered by its own snapshot: %+v", got)
	}

	// An unrelated job in the same project must not appear in reconciliation.
	createJob("other-worker-before-reconciliation", sender)
	// A fresh snapshot has no prior assignment position. Reconcile existing
	// ownership from the native jobs read, then replay only later changes.
	fresh := snapshotRequest(t, f, project, recipient)
	listURL := root + "/jobs?worker_id=" + url.QueryEscape(recipient)
	w := request(jobRoutes, http.MethodGet, listURL, eventClientToken, "", recipient, "")
	require(t, w, http.StatusOK)
	var listed struct{ Items []struct{ ID string } }
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Items) != 1 || listed.Items[0].ID != existingJob {
		t.Fatalf("reconciliation did not return native job %s: %+v (%v)", existingJob, listed, err)
	}
	laterJob := createJob("assignment-after-reconciliation", recipient)
	if got := replay(fresh); laterJob == existingJob || len(got) != 1 || got[0].Type != "job.assigned" || got[0].ResourceID != laterJob {
		t.Fatalf("fresh replay did not deliver only the later native assignment: %+v", got)
	}
}

func TestRecordedPublicationManagementRoutesAreNotAdvertised(t *testing.T) {
	f := setup(t)
	routes := apiroutes.New()
	publicsite.New(f.store, nil).Register(routes, t.Context())

	const base = "/api/v1/projects/{project_id}/publication"
	advertised := routes.Index().Routes
	for _, management := range []apiroutes.Route{
		{Method: http.MethodGet, Path: base},
		{Method: http.MethodPost, Path: base + "/preview"},
		{Method: http.MethodPut, Path: base},
		{Method: http.MethodPost, Path: base + "/unpublish"},
	} {
		if slices.Contains(advertised, management) {
			t.Errorf("publication management route was advertised: %v", management)
		}
	}
}

func TestRecordedPublicationRoutesRetainAnonymousReadAndStream(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	worker := f.worker(t, project, "publisher")
	if err := publicsite.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	routes := apiroutes.New()
	publicsite.New(f.store, nil).Register(routes, t.Context())
	if want := (apiroutes.Route{Method: http.MethodGet, Path: "/api/v1/public/projects/{slug}/events"}); !slices.Contains(routes.Index().Routes, want) {
		t.Fatalf("missing advertised public event stream %v", want)
	}
	base := "/api/v1/projects/" + project + "/publication"
	content := `"expected_revision":0,"enabled":true,"manifest":{"slug":"test-public","presentation":{"name":"Public test"},"description":"Approved"}`
	preview := require(t, request(routes, "POST", base+"/preview", f.admin, "", worker, "{"+content+"}"), http.StatusOK)
	require(t, request(routes, "PUT", base, f.admin, "publish-anonymous-fixture", worker, "{"+content+`,"preview_sha256":"`+preview["preview_sha256"].(string)+`"}`), http.StatusOK)

	publicPath := "/api/v1/public/projects/test-public"
	snapshot := require(t, request(routes, "GET", publicPath, "", "", "", ""), http.StatusOK)
	httpServer := httptest.NewServer(routes)
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+publicPath+"/events?cursor="+url.QueryEscape(snapshot["cursor"].(string)), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpServer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("anonymous recorded stream returned status %d and type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != ": ready\n" {
		t.Fatalf("expected native SSE readiness, got %q: %v", line, err)
	}
}

func TestRecordedMessageStreamUsesSelectedControllerSnapshotAndSkipsAssignments(t *testing.T) {
	f, project, _, recipient, _ := messageSetup(t)
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	routes := apiroutes.New()
	inbox.Register(routes, f.store)
	server.RegisterMessageStream(routes, f.store, t.Context())
	if want := (apiroutes.Route{Method: http.MethodGet, Path: "/api/v1/projects/{project_id}/message-events/stream"}); !slices.Contains(routes.Index().Routes, want) {
		t.Fatalf("missing advertised message event stream %v", want)
	}
	base := "/api/v1/projects/" + project
	snapshotReq := httptest.NewRequest(http.MethodGet, base+"/inbox/"+recipient+"/snapshot", nil)
	snapshotReq.Header.Set("Authorization", "Bearer "+eventClientToken)
	snapshotReq.Header.Set("X-FC-Worker", recipient)
	snapshotReq.Header.Set(core.InboxOriginHeader, "controller-v1")
	snapshot := httptest.NewRecorder()
	routes.ServeHTTP(snapshot, snapshotReq)
	cursor := require(t, snapshot, http.StatusOK)["event_cursor"].(string)
	jobRoutes := http.NewServeMux()
	jobs.Register(jobRoutes, f.store)
	require(t, request(jobRoutes, http.MethodPost, base+"/jobs", f.admin, "stream-filtered-job", "", `{"title":"Filtered assignment","worker_id":"`+recipient+`"}`), http.StatusCreated)
	var notice string
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		notice, err = inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: project, PrincipalID: "controller-fixture"}, "selected-stream-proof", recipient, "Controlled notice after assignment")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(routes)
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+base+"/message-events/stream?limit=1&include_assignments=false&cursor="+url.QueryEscape(cursor), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+eventClientToken)
	req.Header.Set("X-FC-Worker", recipient)
	req.Header.Set(core.InboxOriginHeader, "controller-v1")
	res, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("selected stream returned %d", res.StatusCode)
	}
	page := readPage(t, bufio.NewReader(res.Body))
	if len(page.Items) != 1 || page.Items[0].Type != "message.sent" || page.Items[0].ResourceID != notice ||
		!strings.Contains(string(page.Items[0].Payload), `"origin_kind":"controller"`) || page.Cursor == cursor {
		t.Fatalf("selected stream lost the Controller notice or emitted a filtered assignment: %+v", page)
	}
}
