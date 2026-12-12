package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
)

func withJobs(t *testing.T, f *fixture) {
	t.Helper()
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	jobs.Register(f.handler.(*http.ServeMux), f.store)
}

func (f *fixture) grantWith(t *testing.T, project, token, body string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(token))
	value := require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/credentials", f.admin, core.NewID("key"), "", `{"token_sha256":"`+hex.EncodeToString(sum[:])+`",`+body+`}`), 200)
	return value["id"].(string)
}

func errorCode(t *testing.T, value map[string]any) string {
	t.Helper()
	failure, _ := value["error"].(map[string]any)
	code, _ := failure["code"].(string)
	return code
}

// A manager registers, shares, archives and deletes a project without the
// instance administrator; other credentials cannot.
func TestManagerProjectLifecycle(t *testing.T) {
	f := setup(t)
	withJobs(t, f)
	base := f.project(t, "owner/one")
	baseWorker := f.worker(t, base, "Claude")
	manager, writer, connector := "manager-token-0123456789abcdef0123456789", "writer-token-0123456789abcdef01234567890", "connector-token-0123456789abcdef012345678"
	managerID := f.grantWith(t, base, manager, `"permissions":["manage"]`)
	f.grant(t, base, writer, true)
	connectorID := f.grantWith(t, base, connector, `"permissions":["read","write"],"connector_worker_id":"`+baseWorker+`"`)
	create := `{"name":"Two","repository":"owner/two","worker_name":"Overseer"}`

	if code := errorCode(t, require(t, request(f.handler, "POST", "/api/v1/projects", writer, "c0", "", create), 403)); code != "forbidden" {
		t.Fatalf("writer created a project: %s", code)
	}
	require(t, request(f.handler, "POST", "/api/v1/projects", connector, "c0", "", create), 403)
	created := require(t, request(f.handler, "POST", "/api/v1/projects", manager, "c1", "", create), 200)
	project, overseer := created["id"].(string), created["worker_id"].(string)
	if created["manager_credential_id"] != managerID || overseer == "" {
		t.Fatalf("creation receipt: %v", created)
	}
	if again := require(t, request(f.handler, "POST", "/api/v1/projects", manager, "c1", "", create), 200); again["id"] != project {
		t.Fatal("replay created another project")
	}
	duplicate := require(t, request(f.handler, "POST", "/api/v1/projects", manager, "c2", "", `{"name":"One","repository":"owner/one"}`), 409)
	if errorCode(t, duplicate) != "repository_already_configured" || duplicate["error"].(map[string]any)["details"] != nil {
		t.Fatalf("a manager learned another project's identity: %v", duplicate)
	}
	if items := require(t, request(f.handler, "GET", "/api/v1/projects", manager, "", "", ""), 200)["items"].([]any); len(items) != 2 {
		t.Fatalf("manager sees %d projects", len(items))
	}
	if items := require(t, request(f.handler, "GET", "/api/v1/projects", writer, "", "", ""), 200)["items"].([]any); len(items) != 1 {
		t.Fatalf("writer sees %d projects", len(items))
	}

	// Add the existing connector to the new project as its worker.
	add := "/api/v1/projects/" + project + "/credentials/" + connectorID
	require(t, request(f.handler, "POST", add, manager, "a0", "", `{"permissions":["read","write"]}`), 400)
	require(t, request(f.handler, "POST", add, manager, "a1", "", `{"permissions":["read","write"],"worker_ids":["`+overseer+`"]}`), 200)
	require(t, request(f.handler, "POST", add, manager, "a2", "", `{"permissions":["read"],"worker_ids":["*"]}`), 409)
	require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/jobs", connector, "j1", overseer, `{"title":"hello"}`), 201)
	listed := require(t, request(f.handler, "GET", "/api/v1/projects/"+project+"/credentials", manager, "", "", ""), 200)["items"].([]any)
	if len(listed) != 2 {
		t.Fatalf("credentials: %v", listed)
	}
	require(t, request(f.handler, "GET", "/api/v1/projects/"+project+"/credentials", connector, "", overseer, ""), 403)

	// Labels name a credential everywhere it has access; they grant nothing.
	labelPath := "/api/v1/projects/" + project + "/credentials/" + connectorID + "/label"
	require(t, request(f.handler, "PUT", labelPath, writer, "l0", "", `{"label":"Generic"}`), 403)
	require(t, request(f.handler, "PUT", labelPath, manager, "l1", "", `{"label":" padded "}`), 400)
	require(t, request(f.handler, "PUT", labelPath, manager, "l2", "", `{"label":"Generic ChatGPT"}`), 200)
	for _, item := range require(t, request(f.handler, "GET", "/api/v1/projects/"+base+"/credentials", manager, "", "", ""), 200)["items"].([]any) {
		if row := item.(map[string]any); row["id"] == connectorID && row["label"] != "Generic ChatGPT" {
			t.Fatalf("label not shown in another project: %v", row)
		}
	}
	require(t, request(f.handler, "PUT", "/api/v1/projects/"+project+"/credentials/credential_missing/label", manager, "l3", "", `{"label":"x"}`), 404)

	// A credential the manager shares no project with stays hidden.
	other := f.project(t, "owner/three")
	strangerID := f.grantWith(t, other, "stranger-token-0123456789abcdef0123456789", `"permissions":["read"]`)
	require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/credentials/"+strangerID, manager, "a3", "", `{"permissions":["read"]}`), 404)

	// Archive: hidden and read-only, then restored.
	archived := require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/archive", manager, "r1", "", `{}`), 200)
	if archived["outcome"] != "archived" {
		t.Fatalf("archive: %v", archived)
	}
	if code := errorCode(t, require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/jobs", connector, "j2", overseer, `{"title":"x"}`), 409)); code != "project_archived" {
		t.Fatalf("archived write: %s", code)
	}
	require(t, request(f.handler, "GET", "/api/v1/projects/"+project+"/jobs", connector, "", overseer, ""), 200)
	if items := require(t, request(f.handler, "GET", "/api/v1/projects", manager, "", "", ""), 200)["items"].([]any); len(items) != 1 {
		t.Fatal("archived project still listed")
	}
	if items := require(t, request(f.handler, "GET", "/api/v1/projects?include_archived=true", manager, "", "", ""), 200)["items"].([]any); len(items) != 2 {
		t.Fatal("archived project missing with include_archived")
	}
	require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/restore", writer, "r2", "", `{}`), 403)
	require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/restore", manager, "r2", "", `{}`), 200)
	require(t, request(f.handler, "POST", "/api/v1/projects/"+project+"/jobs", connector, "j3", overseer, `{"title":"y"}`), 201)

	// Delete removes everything, including rows that retention triggers
	// guard and child rows without a project column, and nothing else.
	for _, statement := range []string{
		`CREATE TABLE zz_parent(id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id))`,
		`CREATE TABLE zz_child(parent_id TEXT NOT NULL REFERENCES zz_parent(id))`,
		`CREATE TRIGGER zz_child_retain BEFORE DELETE ON zz_child BEGIN SELECT RAISE(ABORT,'retained'); END`,
		`INSERT INTO zz_parent VALUES('gone','` + project + `'),('kept','` + base + `')`,
		`INSERT INTO zz_child VALUES('gone'),('kept')`,
	} {
		if _, err := f.store.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	onlyHere := f.grantWith(t, project, "only-here-token-0123456789abcdef012345678", `"permissions":["read"]`)
	require(t, request(f.handler, "DELETE", "/api/v1/projects/"+project, manager, "d0", "", `{"confirm_handle":"one"}`), 400)
	deleted := require(t, request(f.handler, "DELETE", "/api/v1/projects/"+project, manager, "d1", "", `{"confirm_handle":"two"}`), 200)
	if deleted["outcome"] != "deleted" {
		t.Fatalf("delete: %v", deleted)
	}
	if replay := require(t, request(f.handler, "DELETE", "/api/v1/projects/"+project, manager, "d1", "", `{"confirm_handle":"two"}`), 200); replay["snapshot"] != deleted["snapshot"] {
		t.Fatal("delete replay differs")
	}
	if _, err := os.Stat(filepath.Join(f.dir, deleted["snapshot"].(string))); err != nil {
		t.Fatalf("snapshot missing: %v", err)
	}
	for table, want := range map[string]int{"zz_parent": 1, "zz_child": 1, "projects": 2, "project_handles": 2} {
		if n := count(t, f.store, table); n != want {
			t.Fatalf("%s rows=%d want %d", table, n, want)
		}
	}
	var triggers, revoked int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name='zz_child_retain'`).Scan(&triggers); err != nil || triggers != 1 {
		t.Fatalf("retention trigger not restored: %d %v", triggers, err)
	}
	if err := f.store.DB().QueryRow(`SELECT revoked FROM credentials WHERE id=?`, onlyHere).Scan(&revoked); err != nil || revoked != 1 {
		t.Fatalf("orphaned credential not revoked: %d %v", revoked, err)
	}
	require(t, request(f.handler, "GET", "/api/v1/projects/"+base+"/jobs", connector, "", baseWorker, ""), 200)
	// The repository is free again.
	require(t, request(f.handler, "POST", "/api/v1/projects", manager, "c3", "", `{"name":"Two","repository":"owner/two"}`), 200)
}

func TestWorkerRestoreAndWakeClear(t *testing.T) {
	f := setup(t)
	withJobs(t, f)
	project := f.project(t, "owner/one")
	worker := f.worker(t, project, "Overseer")
	base := "/api/v1/projects/" + project + "/workers/" + worker
	require(t, request(f.handler, "PUT", base+"/wake-location", f.admin, "w1", worker, `{"kind":"codex","host":"h","target":"t"}`), 200)
	if cleared := require(t, request(f.handler, "DELETE", base+"/wake-location", f.admin, "w2", "", `{}`), 200); cleared["outcome"] != "cleared" {
		t.Fatalf("clear: %v", cleared)
	}
	if again := require(t, request(f.handler, "DELETE", base+"/wake-location", f.admin, "w3", "", `{}`), 200); again["outcome"] != "unchanged" {
		t.Fatalf("second clear: %v", again)
	}
	require(t, request(f.handler, "POST", base+"/retire", f.admin, "r1", "", `{}`), 200)
	f.worker(t, project, "Overseer")
	if code := errorCode(t, require(t, request(f.handler, "POST", base+"/restore", f.admin, "r2", "", `{}`), 409)); code != "worker_already_configured" {
		t.Fatalf("restore over an active name: %s", code)
	}
}

// A manager's browser session can use the settings lifecycle panels; a
// writer's cannot, and neither reaches them through another path.
func TestBrowserManagerLifecycleRoutes(t *testing.T) {
	f := browserActionsFixture(t)
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	project := f.project(t, "owner/one")
	manager, writer := "browser-lifecycle-manager-token-0123456789", "browser-lifecycle-writer-token-01234567890"
	f.grantWith(t, project, manager, `"permissions":["manage"]`)
	writerID := f.grantWith(t, project, writer, `"permissions":["read","write"]`)
	base := "/api/v1/projects/" + project
	writerCookie := browserActionsLogin(t, f, project, writer, strings.Repeat("a", 32), false)
	for _, call := range [][2]string{{"GET", base + "/credentials"}, {"POST", base + "/archive"}, {"POST", base + "/workers"}, {"DELETE", base + "/credentials/" + writerID}} {
		require(t, serveBrowserAction(f, browserActionRequest(f, call[0], call[1], strings.Repeat("a", 32), writerCookie, "", "w-"+call[0]+call[1][len(base):], `{"name":"X"}`)), 403)
	}
	cookie := browserActionsLogin(t, f, project, manager, strings.Repeat("b", 32), true)
	act := func(method, path, key, body string, status int) map[string]any {
		t.Helper()
		return require(t, serveBrowserAction(f, browserActionRequest(f, method, path, strings.Repeat("b", 32), cookie, "", key, body)), status)
	}
	if items := act("GET", base+"/credentials", "", "", 200)["items"].([]any); len(items) != 2 {
		t.Fatalf("credentials: %v", items)
	}
	worker := act("POST", base+"/workers", "m1", `{"name":"Helper"}`, 200)["id"].(string)
	act("POST", base+"/archive", "m2", `{}`, 200)
	act("POST", base+"/workers", "m3", `{"name":"Other"}`, 409)
	act("POST", base+"/restore", "m4", `{}`, 200)
	act("PUT", base+"/credentials/"+writerID+"/label", "m45", `{"label":"Writer"}`, 200)
	act("DELETE", base+"/credentials/"+writerID, "m5", `{}`, 200)
	act("POST", base+"/workers/"+worker+"/retire", "m6", `{}`, 200)
	act("POST", base+"/workers/"+worker+"/restore", "m7", `{}`, 200)
	if act("DELETE", base, "m8", `{"confirm_handle":"project"}`, 200)["outcome"] != "deleted" {
		t.Fatal("browser delete failed")
	}
}

// After a GitHub transfer or rename the project follows the new full name of
// the same repository ID; a different repository is refused and a writer
// cannot change it.
func TestProjectFollowsRepositoryTransfer(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	other := f.project(t, "owner/two")
	path := "/api/v1/projects/" + project + "/repository"
	writer := "writer-token-0123456789abcdef0123456789ab"
	f.grant(t, project, writer, true)
	require(t, request(f.handler, "POST", path, writer, "w1", "", `{"repository":"neworg/one"}`), 403)
	require(t, request(f.handler, "POST", path, f.admin, "b1", "", `{"repository":"no-slash"}`), 400)
	if code := errorCode(t, require(t, request(f.handler, "POST", path, f.admin, "m1", "", `{"repository":"owner/two"}`), 409)); code != "repository_identity_mismatch" {
		t.Fatal("other repository accepted:", code)
	}
	moved := require(t, request(f.handler, "POST", path, f.admin, "m2", "", `{"repository":"neworg/one"}`), 200)
	if moved["outcome"] != "updated" || moved["repository"] != "neworg/one" || moved["previous_repository"] != "owner/one" {
		t.Fatal("follow:", moved)
	}
	if again := require(t, request(f.handler, "POST", path, f.admin, "m3", "", `{"repository":"neworg/one"}`), 200); again["outcome"] != "unchanged" {
		t.Fatal("repeat:", again)
	}
	if got := require(t, request(f.handler, "GET", "/api/v1/projects/"+project, f.admin, "", "", ""), 200); got["repository"] != "neworg/one" {
		t.Fatal("project still shows", got["repository"])
	}
	if got := require(t, request(f.handler, "GET", "/api/v1/projects/"+other, f.admin, "", "", ""), 200); got["repository"] != "owner/two" {
		t.Fatal("other project changed", got["repository"])
	}
}
