package instancehealth_test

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
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/backuphealth"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/fixturestore"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/instancehealth"
	"github.com/FireController-FireDevOps/FireController/internal/logring"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/server"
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
	if _, err := instancehealth.RecordBoot(t.Context(), f.store, now, instancehealth.BootServing); err != nil {
		t.Fatal(err)
	}
	restarted, err := instancehealth.RecordBoot(t.Context(), f.store, now, instancehealth.BootService)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.ReportPrevious(t.Context()); err != nil {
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
	// Each fault arrives with its triage bundle: the same fault class seen
	// earlier this week, matching log lines and a likely cause.
	if !strings.Contains(last, "Likely cause:") || !strings.Contains(last, "Deploys and restarts in the last 24h") {
		t.Fatal("fault alert has no triage", last)
	}
	third := "review_attempt_" + strings.Repeat("ef", 16)
	logring.Default.Write([]byte("2026/12/11 09:00:00 WARN import failed attempt=" + third + "\n"))
	if w := f.do(http.MethodPut, report, reporter, worker, map[string]string{"state": "open", "detail": "hosted_retained_recovery_unproven again", "reference": third}); w.Code != http.StatusOK {
		t.Fatal("third fault", w.Code, w.Body.String())
	}
	notices = pending(t, f.store, f.operator)
	last = notices[len(notices)-1]
	if !strings.Contains(last, "Same fault class earlier this week:\n- ") || !strings.Contains(last, "import failed attempt="+third) || !strings.Contains(last, "Recurring controller fault: hosted_retained_recovery_unproven") {
		t.Fatal("triage missed the earlier fault or the log line", last)
	}
	var thirdID string
	if err := f.store.DB().QueryRow(`SELECT id FROM instance_health_issues WHERE subject LIKE ?`, "%/"+third).Scan(&thirdID); err != nil {
		t.Fatal(err)
	}
	w := f.do(http.MethodGet, "/api/v1/projects/"+f.home+"/health/issues/"+thirdID+"?triage=true", f.admin, "", nil)
	var read instancehealth.Issue
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &read) != nil || read.Triage == nil || len(read.Triage.EarlierThisWeek) != 1 || read.Triage.FaultClass != "hosted_retained_recovery_unproven" || len(read.Triage.LogLines) != 1 {
		t.Fatal("issue read has no triage", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodGet, "/api/v1/projects/"+f.home+"/health/issues/"+thirdID, f.admin, "", nil); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "triage") {
		t.Fatal("triage sent without the opt-in", w.Code, w.Body.String())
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
	if err := seedExecutionConfig(t.Context(), f.store.DB(), f.home); err != nil {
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
	insert("op-normal", 2, "held", "hosted_chat_cooldown", at(20*time.Minute)) // retries once the chat cooldown passes.
	// A cooldown still held past any timer stalled #3461 with no notice.
	insert("op-chat-stuck", 9, "held", "hosted_chat_cooldown", at(80*time.Minute))
	insert("op-untimed", 10, "held", "hosted_allowance_cooldown", at(20*time.Minute))
	insert("op-fixes", 7, "held", "review_evidence_pending", at(20*time.Minute)) // accepted findings await the owner's fixes.
	insert("op-closed", 8, "held", "review_round_closed", at(20*time.Minute))    // lane closed on purpose (non-front slice).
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
	if open := check(); len(open) != 3 || !open["op-fault"] || !open["op-chat-stuck"] || !open["op-untimed"] {
		t.Fatal("only the fault stops should alert", open)
	}
	insert("op-retry", 1, "active", "", now.Format(time.RFC3339Nano))
	insert("op-retry-9", 9, "active", "", now.Format(time.RFC3339Nano))
	insert("op-retry-10", 10, "active", "", now.Format(time.RFC3339Nano))
	if open := check(); len(open) != 0 {
		t.Fatal("a newer review did not clear the fault", open)
	}
}

// TestStuckHostedActiveAlertsAfterAnHour: a triggered Hosted review alerts
// after an hour without a result, while other active work keeps the two-hour
// bound (FireMUD #3544 sat two hours unnoticed).
func TestStuckHostedActiveAlertsAfterAnHour(t *testing.T) {
	f := setup(t)
	worker := f.create("/api/v1/projects/"+f.home+"/workers", map[string]any{"name": "Reviewer"})
	now := time.Now().UTC()
	if err := seedExecutionConfig(t.Context(), f.store.DB(), f.home); err != nil {
		t.Fatal(err)
	}
	insert := func(id, channel string, age time.Duration) {
		t.Helper()
		at := now.Add(-age).Format(time.RFC3339Nano)
		if _, err := f.store.DB().Exec(`INSERT INTO review_operations (id,project_id,actor_id,worker_id,configuration_revision,pull_number,channel,head_sha,state,revision,reason,attempt_id,created_at,updated_at,capability_fingerprint,policy_revision) VALUES (?,?,'',?,1,1,?,?,'active',1,'trigger_recovered','',?,?,'',1)`,
			id, f.home, worker, channel, strings.Repeat("a", 40), at, at); err != nil {
			t.Fatal(err)
		}
	}
	insert("op-hosted", "hosted", 70*time.Minute)
	insert("op-hosted-fresh", "hosted", 30*time.Minute)
	insert("op-cli", "cli", 70*time.Minute)
	insert("op-cli-old", "cli", 3*time.Hour)
	m := instancehealth.New(f.store, instancehealth.Config{DataDir: f.dir, LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
		return backuphealth.LocalRecord{}, nil
	}})
	_ = m.Check(t.Context())
	open := map[string]bool{}
	for name, issue := range issues(t, f.store) {
		if issue.Kind == "stuck_review_operation" && strings.HasSuffix(name, "/open") {
			open[issue.Subject] = true
		}
	}
	if len(open) != 2 || !open["op-hosted"] || !open["op-cli-old"] {
		t.Fatal("want the hour-old Hosted review and the three-hour CLI review", open)
	}
}

// A review lane held on parent_moved is an owned condition: the PR's owner
// is told at once, reminded after an hour and then every four hours with the
// time blocked, and the operators never hear of it. A new head
// clears the old condition and opens a fresh one; an idle lane clears it.
func TestBlockedReviewRemindsOnlyTheOwner(t *testing.T) {
	f := setup(t)
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.home+"/health/settings", f.admin, "", map[string]any{"operations_home_project_id": f.home, "operators": []string{f.operator}}); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	owner := f.create("/api/v1/projects/"+f.other+"/workers", map[string]any{"name": "Owner"})
	start := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	now := start
	if _, err := f.store.DB().Exec(`INSERT INTO review_pr_followers(project_id,pull_number,worker_id,mode,revision,updated_at) VALUES(?,7,?,'auto',1,?)`, f.other, owner, start.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	decide := func(head string) {
		t.Helper()
		body := fmt.Sprintf(`{"sequence":0,"phase":"selection","outcome":"held","reason":"parent_moved","candidates":[{"pull_number":7,"head_sha":"%s","outcome":"held","reason":"parent_moved"}],"first_seen_at":"","last_seen_at":"","occurrences":0}`, head)
		if _, err := f.store.DB().Exec(`INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,'hosted','selection',?,?,?,?,1)`, f.other, head, body, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	m := instancehealth.New(f.store, instancehealth.Config{DataDir: f.dir, Now: func() time.Time { return now }, LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
		return backuphealth.LocalRecord{}, nil
	}})
	step := func(d time.Duration) {
		t.Helper()
		now = start.Add(d)
		if _, err := f.store.DB().Exec(`UPDATE review_selection_decision_history SET last_seen_at=?`, now.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if err := m.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	count := func(worker, text string) int {
		t.Helper()
		var n int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE recipient_worker_id=? AND instr(body,?)>0`, worker, text).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	headA, headB := strings.Repeat("a", 40), strings.Repeat("b", 40)
	decide(headA)
	step(0)
	if count(owner, "FireController: blocked.") != 1 || count(owner, "PR #7 at aaaaaaaaaaaa") != 1 || count(f.operator, "review_blocked") != 0 {
		t.Fatal("open notice must reach only the owner", pending(t, f.store, owner), pending(t, f.store, f.operator))
	}
	step(30 * time.Minute)
	if count(owner, "reminder") != 0 {
		t.Fatal("reminded before an hour")
	}
	step(61 * time.Minute)
	if count(owner, "still blocked after") != 1 {
		t.Fatal("no one-hour reminder", pending(t, f.store, owner))
	}
	step(4 * time.Hour)
	if count(owner, "reminder") != 1 {
		t.Fatal("second reminder came early")
	}
	step(5*time.Hour + 2*time.Minute)
	if count(owner, "reminder") != 2 || len(pending(t, f.store, owner)) != 1 {
		t.Fatal("four-hourly reminder missing or older notices still pending", pending(t, f.store, owner))
	}
	// An agent work wait never escalates: no operator notice, no critical
	// row, and it is not in the health issue list at any age.
	step(24*time.Hour + time.Minute)
	step(25 * time.Hour)
	var severity string
	if err := f.store.DB().QueryRow(`SELECT severity FROM instance_health_issues WHERE kind='review_blocked' AND state='open'`).Scan(&severity); err != nil || severity != "warning" ||
		count(f.operator, "review_blocked") != 0 || count(f.operator, "escalation") != 0 {
		t.Fatal("owned wait escalated", severity, err, pending(t, f.store, f.operator))
	}
	if w := f.do(http.MethodGet, "/api/v1/projects/"+f.home+"/health/issues?state=all", f.admin, "", nil); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "review_blocked") {
		t.Fatal("agent work wait listed as a health issue", w.Code, w.Body.String())
	}
	// A new push: the old head's condition clears and the new head opens.
	decide(headB)
	step(26 * time.Hour)
	open := 0
	for name := range issues(t, f.store) {
		if strings.HasSuffix(name, "/open") {
			open++
			if !strings.Contains(name, "bbbbbbbbbbbb") {
				t.Fatal("old head still open", name)
			}
		}
	}
	if open != 1 || count(owner, "PR #7 at bbbbbbbbbbbb") != 1 || len(pending(t, f.store, owner)) != 1 {
		t.Fatal("new head did not restart the condition", issues(t, f.store), pending(t, f.store, owner))
	}
	// The lane stops scanning the PR: its decision goes stale and clears it.
	now = start.Add(27 * time.Hour)
	if err := m.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name := range issues(t, f.store) {
		if strings.HasSuffix(name, "/open") {
			t.Fatal("idle lane kept the condition open", name)
		}
	}
	if len(pending(t, f.store, owner)) != 0 {
		t.Fatal("cleared condition left a pending notice", pending(t, f.store, owner))
	}
}

func TestReviewIdleMonitorOwnsExistingScheduleAndClears(t *testing.T) {
	f := setup(t)
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.home+"/health/settings", f.admin, "", map[string]any{"operations_home_project_id": f.home, "operators": []string{f.operator}}); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	owner := f.create("/api/v1/projects/"+f.other+"/workers", map[string]any{"name": "Review owner"})
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	scope := core.Scope{ProjectID: f.other, PrincipalID: "service-lifecycle-sync"}
	publish := func(ci string, draft bool, initialize bool) {
		t.Helper()
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			var repo int64
			if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, f.other).Scan(&repo); err != nil {
				return err
			}
			if initialize {
				if err := seedExecutionConfig(ctx, tx, scope.ProjectID, 7, 8); err != nil {
					return err
				}
				if _, err := reviews.PublishExecutionQueue(ctx, tx, scope, nil, []int64{7, 8}, 0); err != nil {
					return err
				}
				for _, n := range []int64{7, 8} {
					if err := reviews.AutoFollow(ctx, tx, core.Scope{ProjectID: f.other, WorkerID: owner}, n); err != nil {
						return err
					}
				}
			}
			pins, err := reviews.PinSourceMetadata(ctx, tx, f.other, []int64{7, 8})
			if err != nil {
				return err
			}
			hiddenDraft := true
			_, err = reviews.PublishSourceStatus(ctx, tx, scope, repo, pins, []reviews.SourceStatus{
				{Pull: reviews.PullInput{Number: 7, Title: "Review due", State: "open", HeadSHA: head, BaseSHA: base, BaseRef: "main", IsDraft: &draft}, CIState: ci},
				{Pull: reviews.PullInput{Number: 8, Title: "Draft has no review debt", State: "open", HeadSHA: head, BaseSHA: base, BaseRef: "main", IsDraft: &hiddenDraft}, CIState: "failure"},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	publish("failure", false, true)
	start := time.Now().UTC()
	now := start
	m := instancehealth.New(f.store, instancehealth.Config{
		DataDir: f.dir, Now: func() time.Time { return now }, Report: func(err error) { t.Errorf("monitor: %v", err) },
		LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
			return backuphealth.LocalRecord{}, nil
		},
	})
	step := func(d time.Duration) {
		t.Helper()
		now = start.Add(d)
		if err := m.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	count := func(worker, text string) int {
		t.Helper()
		var n int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE recipient_worker_id=? AND instr(body,?)>0`, worker, text).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	step(59 * time.Minute)
	if got := count(owner, "PR #7 at aaaaaaaaaaaa still needs attention"); got != 0 {
		t.Fatalf("reminder before one hour: %d", got)
	}
	// While the base branch main is itself red, the PR's failing CI is held.
	if _, err := f.store.DB().Exec(`INSERT INTO instance_health_issues(id,kind,subject,severity,state,first_seen_at,last_seen_at,occurrences,detail,resolved_at,resolution_note,notified_at,reminders,last_reminder_at,last_push_at,clear_pushed_at)
VALUES('health_issue_base','branch_ci_failed',?,'warning','open','x','x',1,'base red','','','x',0,'','','')`, f.other+" main"); err != nil {
		t.Fatal(err)
	}
	step(time.Hour + time.Minute)
	if got := count(owner, "PR #7 at aaaaaaaaaaaa still needs attention"); got != 0 {
		t.Fatalf("PR CI reminded while its base branch is red: %d", got)
	}
	if _, err := f.store.DB().Exec(`DELETE FROM instance_health_issues WHERE id='health_issue_base'`); err != nil {
		t.Fatal(err)
	}
	step(time.Hour + time.Minute)
	if count(owner, "PR #7 at aaaaaaaaaaaa still needs attention") != 1 || count(owner, "PR #8 at aaaaaaaaaaaa still needs attention") != 0 || count(f.operator, "PR #7 at aaaaaaaaaaaa still needs attention") != 0 {
		t.Fatal("initial notice must reach only the owner and must skip draft CI")
	}
	// A partial observation keeps the issue open without authorizing a
	// reminder. Restore the exact metadata and continue the same cadence.
	var revision int64
	var metadata string
	if err := f.store.DB().QueryRow(`SELECT version_revision,metadata_json FROM review_pull_versions
WHERE project_id=? AND number=7 ORDER BY version_revision DESC LIMIT 1`, f.other).Scan(&revision, &metadata); err != nil {
		t.Fatal(err)
	}
	replaceDraftFact := func(value string) {
		t.Helper()
		if _, err := f.store.DB().Exec(`UPDATE review_pull_versions SET metadata_json=? WHERE project_id=? AND number=7 AND version_revision=?`,
			value, f.other, revision); err != nil {
			t.Fatal(err)
		}
	}
	replaceDraftFact("{}")
	step(2*time.Hour + time.Minute)
	if got := count(owner, "reminder: still blocked"); got != 0 || len(pending(t, f.store, owner)) == 0 {
		t.Fatalf("unknown facts must keep the current episode silently: %d reminders", got)
	}
	replaceDraftFact(metadata)
	for _, h := range []int{2, 6, 10, 14, 18, 22} {
		step(time.Duration(h)*time.Hour + 2*time.Minute)
	}
	if got := count(owner, "reminder: still blocked"); got != 6 || count(f.operator, "escalation") != 0 {
		t.Fatalf("owned four-hour schedule or escalation: %d reminders", got)
	}
	step(25*time.Hour + time.Minute)
	if count(f.operator, "escalation") != 0 || count(f.operator, "still needs attention") != 0 {
		t.Fatal("owner episode reached the operators")
	}
	// PR #7 targets main, so it is at the front of its queue, and its owner
	// ignored several reminders: one stuck work line, still not an issue.
	var list instancehealth.IssueList
	if w := f.do(http.MethodGet, "/api/v1/projects/"+f.home+"/health/issues?stuck_work=true", f.admin, "", nil); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(list.Issues) != 0 || len(list.StuckWork) != 1 || list.StuckWork[0].PullNumber != 7 || list.StuckWork[0].ProjectID != f.other {
		t.Fatalf("stuck work: %+v", list)
	}
	if w := f.do(http.MethodGet, "/api/v1/projects/"+f.home+"/health/issues", f.admin, "", nil); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "stuck_work") {
		t.Fatal("stuck_work must be opt-in for strict clients", w.Body.String())
	}
	before := count(owner, "PR #7 at aaaaaaaaaaaa still needs attention")
	publish("success", false, false)
	// A pending route-policy refresh is an incomplete view of a different
	// reason. It must keep an old mixed issue, but not a stale CI-only one.
	if _, err := f.store.DB().Exec(`INSERT INTO review_route_policy_invalidations
VALUES(?,7,'fixture-route')`, f.other); err != nil {
		t.Fatal(err)
	}
	const issueFilter = " WHERE kind='review_blocked' AND subject LIKE 'owner-idle PR #7 %' AND state='open'"
	var ciDetail string
	if err := f.store.DB().QueryRow("SELECT detail FROM instance_health_issues" + issueFilter).Scan(&ciDetail); err != nil {
		t.Fatal(err)
	}
	const ciReason = "address failing required CI."
	setDetail := func(detail string) {
		t.Helper()
		if _, err := f.store.DB().Exec("UPDATE instance_health_issues SET detail=?"+issueFilter, detail); err != nil {
			t.Fatal(err)
		}
	}
	setDetail(strings.TrimSuffix(ciDetail, ciReason) + "handle incoming findings; " + ciReason)
	step(26 * time.Hour)
	var mixed string
	if err := f.store.DB().QueryRow("SELECT detail FROM instance_health_issues" + issueFilter).Scan(&mixed); err != nil ||
		!strings.Contains(mixed, "handle incoming findings") || count(owner, "PR #7 at aaaaaaaaaaaa still needs attention") != before {
		t.Fatalf("partial review facts must retain mixed issue silently: %q, %v", mixed, err)
	}
	setDetail(ciDetail)
	step(26*time.Hour + time.Minute)
	if count(owner, "PR #7 at aaaaaaaaaaaa still needs attention") != before {
		t.Fatal("resolved issue must clear without a new reminder")
	}
	for _, body := range pending(t, f.store, owner) {
		if strings.Contains(body, "still needs attention") {
			t.Fatal("resolved owner reminder is still pending", body)
		}
	}
	var state string
	if err := f.store.DB().QueryRow(`SELECT state FROM instance_health_issues WHERE kind='review_blocked' AND subject LIKE 'owner-idle PR #7 %'`).Scan(&state); err != nil || state != "resolved" {
		t.Fatalf("cleared CI episode: state=%q err=%v", state, err)
	}
}

func TestRetiredOwnedEscalationsMigrate(t *testing.T) {
	f := setup(t)
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.home+"/health/settings", f.admin, "", map[string]any{"operations_home_project_id": f.home, "operators": []string{f.operator}}); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	owner := f.create("/api/v1/projects/"+f.other+"/workers", map[string]any{"name": "Owner"})
	at := time.Now().UTC().Format(time.RFC3339Nano)
	insert := func(id, subject, severity, project, recipient, escalated string) {
		t.Helper()
		if _, err := f.store.DB().Exec(`INSERT INTO instance_health_issues(id,kind,subject,severity,state,first_seen_at,last_seen_at,occurrences,detail,resolved_at,resolution_note,notified_at,reminders,last_reminder_at,last_push_at,clear_pushed_at,project_id,recipient,escalated_at)
VALUES(?,'review_blocked',?,?,'open',?,?,1,'wait','','',?,3,?,?,'',?,?,?)`, id, subject, severity, at, at, at, at, at, project, recipient, escalated); err != nil {
			t.Fatal(err)
		}
	}
	escalated, ownerless := "health_issue_"+strings.Repeat("1", 32), "health_issue_"+strings.Repeat("2", 32)
	insert(escalated, "owner-idle PR #9 x", "critical", f.other, owner, at)
	insert(ownerless, f.other+" #8 aaaaaaaaaaaa parent_moved", "warning", "", "", "")
	m := instancehealth.New(f.store, instancehealth.Config{DataDir: f.dir, LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
		return backuphealth.LocalRecord{}, nil
	}})
	if err := m.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	var severity, escalatedAt, state, ownerlessState string
	if err := f.store.DB().QueryRow(`SELECT severity,escalated_at,state FROM instance_health_issues WHERE id=?`, escalated).Scan(&severity, &escalatedAt, &state); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DB().QueryRow(`SELECT state FROM instance_health_issues WHERE id=?`, ownerless).Scan(&ownerlessState); err != nil {
		t.Fatal(err)
	}
	// The owner-idle row may clear (its PR is not in any queue); either way
	// it is no longer escalated. The ownerless wait clears: no lane holds it.
	if severity != "warning" || escalatedAt != "" || ownerlessState != "resolved" {
		t.Fatal("migration", severity, escalatedAt, state, ownerlessState)
	}
}

func TestUnownedWaitsGoStraightToStuckWork(t *testing.T) {
	f := setup(t)
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.home+"/health/settings", f.admin, "", map[string]any{"operations_home_project_id": f.home, "operators": []string{f.operator}}); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	scope := core.Scope{ProjectID: f.other, PrincipalID: "service-lifecycle-sync"}
	draft := false
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var repo int64
		if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, f.other).Scan(&repo); err != nil {
			return err
		}
		if err := seedExecutionConfig(ctx, tx, scope.ProjectID, 7); err != nil {
			return err
		}
		if _, err := reviews.PublishExecutionQueue(ctx, tx, scope, nil, []int64{7}, 0); err != nil {
			return err
		}
		pins, err := reviews.PinSourceMetadata(ctx, tx, f.other, []int64{7})
		if err != nil {
			return err
		}
		// Not on main and no queued parent: stuck work for an unowned PR
		// does not depend on its place in the queue anyway.
		_, err = reviews.PublishSourceStatus(ctx, tx, scope, repo, pins, []reviews.SourceStatus{
			{Pull: reviews.PullInput{Number: 7, Title: "No owner", State: "open", HeadSHA: head, BaseSHA: base, BaseRef: "feature", IsDraft: &draft}, CIState: "failure"},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC()
	now := start
	body := fmt.Sprintf(`{"sequence":0,"phase":"selection","outcome":"held","reason":"parent_moved","candidates":[{"pull_number":7,"head_sha":"%s","outcome":"held","reason":"parent_moved"}],"first_seen_at":"","last_seen_at":"","occurrences":0}`, head)
	if _, err := f.store.DB().Exec(`INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,'hosted','selection','x',?,?,?,1)`, f.other, body, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	m := instancehealth.New(f.store, instancehealth.Config{DataDir: f.dir, Now: func() time.Time { return now }, Report: func(err error) { t.Errorf("monitor: %v", err) },
		LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
			return backuphealth.LocalRecord{}, nil
		}})
	for _, d := range []time.Duration{0, time.Hour + time.Minute, 2 * time.Hour} {
		now = start.Add(d)
		if _, err := f.store.DB().Exec(`UPDATE review_selection_decision_history SET last_seen_at=?`, now.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if err := m.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var rows, notices int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM instance_health_issues WHERE state='open' AND kind='review_blocked' AND recipient=''`).Scan(&rows); err != nil || rows != 2 {
		t.Fatal("want an unowned blocked row and an unowned idle row", rows, err, issues(t, f.store))
	}
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages`).Scan(&notices); err != nil || notices != 0 {
		t.Fatal("unowned waits must send no notice", notices, err)
	}
	var list instancehealth.IssueList
	if w := f.do(http.MethodGet, "/api/v1/projects/"+f.home+"/health/issues?stuck_work=true", f.admin, "", nil); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(list.Issues) != 0 || len(list.StuckWork) != 1 || !list.StuckWork[0].Unowned || list.StuckWork[0].PullNumber != 7 || list.StuckWork[0].ProjectID != f.other {
		t.Fatalf("stuck work: %+v", list)
	}
}

// An explicit review request that went stale (held target_changed: the PR
// moved before the review started) tells its requester once, and never the
// operators; an automatic request's scheduler asks again by itself.
func TestStaleExplicitRequestTellsItsRequesterOnce(t *testing.T) {
	f := setup(t)
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.home+"/health/settings", f.admin, "", map[string]any{"operations_home_project_id": f.home, "operators": []string{f.operator}}); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	requester := f.create("/api/v1/projects/"+f.other+"/workers", map[string]any{"name": "Requester"})
	start := time.Now().UTC()
	now := start
	if err := seedExecutionConfig(t.Context(), f.store.DB(), f.other); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO review_operations (id,project_id,actor_id,worker_id,configuration_revision,pull_number,channel,head_sha,state,revision,reason,attempt_id,created_at,updated_at,capability_fingerprint,policy_revision) VALUES ('op-stale',?,'',?,1,9,'hosted',?,'held',2,'target_changed','',?,?,'',1)`,
		f.other, requester, strings.Repeat("c", 40), start.Format(time.RFC3339Nano), start.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	m := instancehealth.New(f.store, instancehealth.Config{DataDir: f.dir, Now: func() time.Time { return now }, LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
		return backuphealth.LocalRecord{}, nil
	}})
	count := func(worker, text string) int {
		t.Helper()
		var n int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE recipient_worker_id=? AND instr(body,?)>0`, worker, text).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, d := range []time.Duration{0, 20 * time.Minute, 55 * time.Minute, 2 * time.Hour, 6 * time.Hour} {
		now = start.Add(d)
		if err := m.Check(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if count(requester, "ask again for the current head") != 1 || count(requester, "reminder") != 0 || count(f.operator, "review_blocked") != 0 {
		t.Fatal("stale request must reach its requester exactly once", pending(t, f.store, requester), pending(t, f.store, f.operator))
	}
}

type configWriter interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// seedExecutionConfig stores a minimal execution configuration with the queue
// as the product writes it: a reference to its retained membership version.
func seedExecutionConfig(ctx context.Context, db configWriter, project string, queue ...int64) error {
	if queue == nil {
		queue = []int64{}
	}
	body, err := reviews.StoredQueueConfiguration(ctx, db, project, `{}`, queue)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO review_execution_config(project_id,revision,body_json) VALUES (?,1,?)`, project, body)
	return err
}
