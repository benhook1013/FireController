package instancehealth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/backuphealth"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/fixturestore"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/instancehealth"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviews"
	"github.com/benhook1013/FireController/internal/server"
)

type fixture struct {
	t                  *testing.T
	dir                string
	store              *core.Store
	mux                *http.ServeMux
	admin              string
	home, other        string
	operator, observer string
}

func (f *fixture) do(method, path, token, worker string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+token)
	if worker != "" {
		r.Header.Set("X-FC-Worker", worker)
	}
	if method != http.MethodGet {
		r.Header.Set("Idempotency-Key", core.NewID("test"))
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}

func (f *fixture) create(path string, body any) string {
	f.t.Helper()
	w := f.do(http.MethodPost, path, f.admin, "", body)
	var out struct {
		ID string `json:"id"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.ID == "" {
		f.t.Fatal(w.Code, w.Body.String())
	}
	return out.ID
}

func (f *fixture) grant(project, token string, permissions ...string) {
	sum := sha256.Sum256([]byte(token))
	f.create("/api/v1/projects/"+project+"/credentials", map[string]any{"token_sha256": hex.EncodeToString(sum[:]), "permissions": permissions})
}

func setup(t *testing.T) *fixture {
	f := &fixture{t: t, dir: t.TempDir()}
	f.store = fixturestore.Open(t, filepath.Join(f.dir, "data"), "instancehealth", reviews.EnsureSchema, reviewexec.EnsureSchema, inbox.EnsureSchema, instancehealth.EnsureSchema)
	raw, err := os.ReadFile(filepath.Join(f.dir, "data", "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	f.admin = strings.TrimSpace(string(raw))
	repo := int64(100)
	f.mux = server.New(f.store, server.WithRepositoryResolver(func(_ context.Context, name string) (server.RepositoryIdentity, error) {
		repo++
		return server.RepositoryIdentity{ID: repo, FullName: name}, nil
	}))
	inbox.Register(f.mux, f.store)
	instancehealth.Register(f.mux, f.store, nil)
	f.home = f.create("/api/v1/projects", map[string]any{"name": "Home", "repository": "example/home"})
	f.other = f.create("/api/v1/projects", map[string]any{"name": "Other", "repository": "example/other"})
	f.operator = f.create("/api/v1/projects/"+f.home+"/workers", map[string]any{"name": "Operator"})
	f.observer = f.create("/api/v1/projects/"+f.home+"/workers", map[string]any{"name": "Observer"})
	return f
}

func issues(t *testing.T, store *core.Store) map[string]instancehealth.Issue {
	t.Helper()
	rows, err := store.DB().Query(`SELECT kind,subject,severity,state,notified_at,reminders,last_push_at,occurrences FROM instance_health_issues`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]instancehealth.Issue{}
	for rows.Next() {
		var i instancehealth.Issue
		if err = rows.Scan(&i.Kind, &i.Subject, &i.Severity, &i.State, &i.NotifiedAt, &i.Reminders, &i.LastPushAt, &i.Occurrences); err != nil {
			t.Fatal(err)
		}
		out[i.Name()+"/"+i.State] = i
	}
	return out
}

func pending(t *testing.T, store *core.Store, worker string) []string {
	t.Helper()
	rows, err := store.DB().Query(`SELECT m.body FROM inbox_messages m LEFT JOIN inbox_attention a ON a.project_id=m.project_id AND a.message_id=m.id
 WHERE m.recipient_worker_id=? AND COALESCE(a.inactive,0)=0 ORDER BY m.sequence`, worker)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var body string
		if err = rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		out = append(out, body)
	}
	return out
}

// TestInstanceHealthLifecycle covers detection, operator notices, reminders,
// supersession on resolve, crash records, pushes with retry and visibility.
func TestInstanceHealthLifecycle(t *testing.T) {
	f := setup(t)
	manager, outsider := "synthetic-home-manager-token", "synthetic-other-manager-token"
	f.grant(f.home, manager, "read", "write", "manage")
	f.grant(f.other, outsider, "read", "write", "manage")
	base := "/api/v1/projects/" + f.home + "/health"
	settings := map[string]any{"operations_home_project_id": f.home, "operators": []string{f.operator}}
	if w := f.do(http.MethodPut, base+"/settings", manager, "", settings); w.Code != http.StatusForbidden {
		t.Fatal("project manager changed instance settings", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPut, base+"/settings", f.admin, "", settings); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}

	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	proof := filepath.Join(f.dir, "proof")
	if err := os.Mkdir(proof, 0700); err != nil {
		t.Fatal(err)
	}
	proofFile := filepath.Join(proof, "restore-proof.json")
	writeProof := func(state string) {
		value := backuphealth.RestoreProof{Version: 1, InstanceID: f.store.InstanceID(), ObservedAt: now.Format(time.RFC3339Nano), State: state, LastAttemptAt: now.Format(time.RFC3339Nano)}
		if state == "succeeded" {
			value.LastSuccessAt = value.LastAttemptAt
		} else {
			value.Reason = "restore_failed"
		}
		raw, _ := json.Marshal(value)
		if err := os.WriteFile(proofFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cgroup := t.TempDir()
	for name, value := range map[string]string{"memory.max": "1000", "memory.current": "900", "memory.stat": "anon 800\ninactive_file 10\n"} {
		if err := os.WriteFile(filepath.Join(cgroup, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var pushes, failNext atomic.Int32
	var lastTitle atomic.Value
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext.Add(-1) >= 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		pushes.Add(1)
		lastTitle.Store(r.Header.Get("Title") + "|" + r.Header.Get("Priority"))
	}))
	defer receiver.Close()
	monitor := func() *instancehealth.Monitor {
		return instancehealth.New(f.store, instancehealth.Config{DataDir: f.dir, RestoreProofFile: proofFile, CgroupDir: cgroup, LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
			return backuphealth.LocalRecord{}, nil
		}, Pusher: instancehealth.NewPusher(receiver.URL, receiver.Client()), Now: clock})
	}

	// A boot that never shut down cleanly is reported by its successor.
	first := monitor()
	if err := first.Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := monitor().Boot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := issues(t, f.store)["unclean_restart/open"]; got.Severity != "warning" || got.NotifiedAt == "" {
		t.Fatal("unclean restart not opened and notified", got)
	}

	writeProof("failed")
	m := monitor()
	failNext.Store(1)
	if err := m.Check(t.Context()); err == nil {
		t.Fatal("failed push was not reported")
	}
	got := issues(t, f.store)
	if p := got["restore_proof/open"]; p.Severity != "critical" || p.LastPushAt != "" {
		t.Fatal("critical restore proof or push retry state wrong", p)
	}
	if _, open := got["memory_high/open"]; open {
		t.Fatal("memory warned before three high checks")
	}
	if err := m.Check(t.Context()); err != nil || pushes.Load() != 1 || issues(t, f.store)["restore_proof/open"].LastPushAt == "" {
		t.Fatal("push was not retried on the next check", err, pushes.Load())
	}
	if err := m.Check(t.Context()); err != nil || pushes.Load() != 1 {
		t.Fatal("pushed again within a day", err, pushes.Load())
	}
	if _, open := issues(t, f.store)["memory_high/open"]; !open {
		t.Fatal("memory not warned after three high checks")
	}
	if n := len(pending(t, f.store, f.operator)); n != 3 || len(pending(t, f.store, f.observer)) != 0 {
		t.Fatal("operator notices wrong", pending(t, f.store, f.operator))
	}

	// A day later the restore proof passes: it resolves, its pending open
	// notice is superseded with no resolved notice, and one clear push is sent.
	// The still-open memory issue gets its first reminder, which supersedes
	// its open notice; the unclean restart resolves after 24h quiet.
	now = now.Add(25 * time.Hour)
	writeProof("succeeded")
	if err := m.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	got = issues(t, f.store)
	if got["restore_proof/resolved"].State != "resolved" || got["unclean_restart/resolved"].State != "resolved" || got["memory_high/open"].Reminders != 1 {
		t.Fatal("resolve or reminder wrong", got)
	}
	if pushes.Load() != 2 || lastTitle.Load() != "FireController cleared: restore_proof|default" {
		t.Fatal("clear push wrong", pushes.Load(), lastTitle.Load())
	}
	bodies := strings.Join(pending(t, f.store, f.operator), "\n")
	if strings.Contains(bodies, "issue opened") || strings.Contains(bodies, "resolved") || !strings.Contains(bodies, "reminder 1 of 3") {
		t.Fatal("superseded notices still pending", bodies)
	}

	// Visibility: operator worker and home managers see issues; a manager of
	// another project does not; an instance administrator does anywhere.
	for _, c := range []struct {
		path, token, worker string
		want                int
	}{
		{base + "/issues?state=all", f.admin, "", http.StatusOK},
		{base + "/issues", manager, "", http.StatusOK},
		{"/api/v1/projects/" + f.other + "/health/issues", outsider, "", http.StatusOK},
		{"/api/v1/projects/" + f.other + "/health/settings", outsider, "", http.StatusForbidden},
		{"/api/v1/projects/" + f.other + "/health/issues", f.admin, "", http.StatusOK},
	} {
		if w := f.do(http.MethodGet, c.path, c.token, c.worker, nil); w.Code != c.want {
			t.Fatal(c.path, w.Code, w.Body.String())
		}
	}
	var list instancehealth.IssueList
	if w := f.do(http.MethodGet, "/api/v1/projects/"+f.other+"/health/issues", outsider, "", nil); json.Unmarshal(w.Body.Bytes(), &list) != nil || list.Visible || len(list.Issues) != 0 {
		t.Fatal("caller without access saw issues", w.Body.String())
	}
	if w := f.do(http.MethodGet, base+"/issues", manager, "", nil); json.Unmarshal(w.Body.Bytes(), &list) != nil || list.OperationsHomeProjectID != f.home || len(list.Issues) != 1 || list.Issues[0].Kind != "memory_high" {
		t.Fatal("open list wrong", w.Body.String())
	}
	w := f.do(http.MethodPost, base+"/issues/"+list.Issues[0].ID+"/resolve", manager, "", map[string]string{"note": "limit raised"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "closed manually: limit raised") {
		t.Fatal("manual resolve", w.Code, w.Body.String())
	}

	// A worker report maps onto one open issue: a repeat sends no second
	// notice, other kinds are refused, and resolving twice is a no-op.
	reporter := "synthetic-home-writer-token"
	f.grant(f.home, reporter, "read", "write")
	report := "/api/v1/projects/" + f.home + "/workers/" + f.observer + "/health-issues/"
	before := len(pending(t, f.store, f.operator))
	for i := 0; i < 2; i++ {
		if w := f.do(http.MethodPut, report+"wake_failed", reporter, "", map[string]string{"state": "open", "detail": "wake failed token=abcdefghijklmnopqrstuvwxyz0123"}); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "abcdefghijklmnop") {
			t.Fatal("report open", w.Code, w.Body.String())
		}
	}
	if n := len(pending(t, f.store, f.operator)); n != before+1 {
		t.Fatal("repeated report sent another notice", n-before)
	}
	if w := f.do(http.MethodPut, report+"disk_low", reporter, "", map[string]string{"state": "open"}); w.Code != http.StatusBadRequest {
		t.Fatal("unreported kind accepted", w.Code)
	}
	for _, want := range []string{`"outcome":"resolved"`, `"outcome":"unchanged"`} {
		if w := f.do(http.MethodPut, report+"wake_failed", reporter, "", map[string]string{"state": "resolved"}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Fatal("report resolve", w.Code, w.Body.String())
		}
	}
}

// TestControllerFaultReachesOperatorsFromAnyProject: an agent in another
// project reports a FireController fault without knowing who runs it. The
// operator gets one notice that keeps the IDs; each reference is its own issue.
func TestControllerFaultReachesOperatorsFromAnyProject(t *testing.T) {
	f := setup(t)
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.home+"/health/settings", f.admin, "", map[string]any{"operations_home_project_id": f.home, "operators": []string{f.operator}}); w.Code != http.StatusOK {
		t.Fatal("settings", w.Code, w.Body.String())
	}
	reporter := "synthetic-other-writer-token"
	f.grant(f.other, reporter, "read", "write")
	worker := f.create("/api/v1/projects/"+f.other+"/workers", map[string]any{"name": "Overseer"})
	report := "/api/v1/projects/" + f.other + "/workers/" + worker + "/health-issues/controller_fault"
	operation, capture := "review_operation_"+strings.Repeat("ab", 16), strings.Repeat("7", 64)
	before := len(pending(t, f.store, f.operator))
	detail := "hosted_retained_recovery_unproven for " + operation + " capture " + capture + " token=ABCdefGHIjklMNOpqrSTUvwxYZ0123"
	for i := 0; i < 2; i++ {
		if w := f.do(http.MethodPut, report, reporter, worker, map[string]string{"state": "open", "detail": detail, "reference": operation}); w.Code != http.StatusOK {
			t.Fatal("fault open", w.Code, w.Body.String())
		}
	}
	notices := pending(t, f.store, f.operator)
	if len(notices) != before+1 {
		t.Fatal("expected one notice", len(notices)-before)
	}
	last := notices[len(notices)-1]
	if !strings.Contains(last, "controller_fault:"+f.other+"/"+worker+"/"+operation) || !strings.Contains(last, capture) || strings.Contains(last, "ABCdefGHI") {
		t.Fatal("notice lost the IDs or kept a secret", last)
	}
	if w := f.do(http.MethodPut, report, reporter, worker, map[string]string{"state": "open", "detail": "another", "reference": "review_attempt_" + strings.Repeat("cd", 16)}); w.Code != http.StatusOK || len(pending(t, f.store, f.operator)) != before+2 {
		t.Fatal("a different reference must be its own issue", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPut, report, reporter, worker, map[string]string{"state": "open", "reference": "not an id"}); w.Code != http.StatusBadRequest {
		t.Fatal("bad reference accepted", w.Code)
	}
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.other+"/workers/"+worker+"/health-issues/wake_failed", reporter, worker, map[string]string{"state": "open", "reference": operation}); w.Code != http.StatusBadRequest {
		t.Fatal("reference accepted on a wake kind", w.Code)
	}
}

// TestFaultStopAlertsOnlyForRealFaults: a review lane left on a fault stop is
// reported after 15 minutes; normal waits, superseded stops and closed PRs are
// not, and the issue clears once a newer review runs.
func TestFaultStopAlertsOnlyForRealFaults(t *testing.T) {
	f := setup(t)
	worker := f.create("/api/v1/projects/"+f.home+"/workers", map[string]any{"name": "Reviewer"})
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }
	if _, err := f.store.DB().Exec(`INSERT INTO review_execution_config(project_id,revision,body_json) VALUES (?,1,'{}')`, f.home); err != nil {
		t.Fatal(err)
	}
	insert := func(id string, pull int64, state, reason, updated string) {
		t.Helper()
		if _, err := f.store.DB().Exec(`INSERT INTO review_operations (id,project_id,actor_id,worker_id,configuration_revision,pull_number,channel,head_sha,state,revision,reason,attempt_id,created_at,updated_at,capability_fingerprint,policy_revision) VALUES (?,?,'',?,1,?,'hosted',?,?,1,?,'',?,?,'',1)`,
			id, f.home, worker, pull, strings.Repeat("a", 40), state, reason, updated, updated); err != nil {
			t.Fatal(err)
		}
	}
	insert("op-fault", 1, "held", "hosted_allowance_unproven", at(20*time.Minute))
	insert("op-normal", 2, "held", "hosted_allowance_cooldown", at(20*time.Minute))
	insert("op-fresh", 3, "held", "workspace_unavailable", at(5*time.Minute))
	insert("op-old", 4, "held", "workspace_unavailable", at(30*time.Minute))
	insert("op-newer", 4, "queued", "", at(25*time.Minute))
	insert("op-history", 5, "held", "workspace_unavailable", at(5*24*time.Hour))
	insert("op-quota", 6, "held", "allowance_provider_lookup_failed", at(20*time.Minute)) // CLI, still on its retry schedule.
	if _, err := f.store.DB().Exec(`UPDATE review_operations SET channel='cli' WHERE id='op-quota'`); err != nil {
		t.Fatal(err)
	}
	m := instancehealth.New(f.store, instancehealth.Config{DataDir: f.dir, LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
		return backuphealth.LocalRecord{}, nil
	}})
	check := func() map[string]bool {
		t.Helper()
		_ = m.Check(t.Context())
		open := map[string]bool{}
		for name, issue := range issues(t, f.store) {
			if issue.Kind == "stuck_review_operation" && strings.HasSuffix(name, "/open") {
				open[issue.Subject] = true
			}
		}
		return open
	}
	if open := check(); len(open) != 1 || !open["op-fault"] {
		t.Fatal("only the fault stop should alert", open)
	}
	insert("op-retry", 1, "active", "", now.Format(time.RFC3339Nano))
	if open := check(); len(open) != 0 {
		t.Fatal("a newer review did not clear the fault", open)
	}
}
