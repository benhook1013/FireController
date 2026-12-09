package server_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/profile"
)

type retirementPreview struct {
	WorkerID  string `json:"worker_id"`
	Retired   bool   `json:"retired"`
	CanRetire bool   `json:"can_retire"`
	Blockers  struct {
		Jobs, Notes, Messages struct {
			Count int      `json:"count"`
			IDs   []string `json:"ids"`
		}
	} `json:"blockers"`
}

func retirementFixture(t *testing.T) (*fixture, string, string, string) {
	t.Helper()
	return retirementFixtureFrom(t, setup(t))
}

func retirementFixtureFrom(t *testing.T, f *fixture) (*fixture, string, string, string) {
	t.Helper()
	for _, ensure := range []func(context.Context, *core.Store) error{jobs.EnsureSchema, inbox.EnsureSchema} {
		if err := ensure(t.Context(), f.store); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	jobs.Register(mux, f.store)
	inbox.Register(mux, f.store)
	f.handler = mux
	project := f.project(t, "owner/one")
	return f, project, f.worker(t, project, "Actor"), f.worker(t, project, "Retiring")
}

func retirementJSON(t *testing.T, f *fixture, method, path, token, actor string, body any, status int) map[string]any {
	t.Helper()
	text := ""
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		text = string(data)
	}
	return require(t, request(f.handler, method, path, token, core.NewID("test"), actor, text), status)
}

func retirementStatus(t *testing.T, f *fixture, path, token string) retirementPreview {
	t.Helper()
	w := request(f.handler, "GET", path, token, "", "", "")
	require(t, w, 200)
	var result retirementPreview
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestWorkerRetirementExplainsControllerNoticeCleanup(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	base := "/api/v1/projects/" + project
	retire := base + "/workers/" + target + "/retire"
	writer := "retirement-notice-writer"
	f.grant(t, project, writer, true)
	job := retirementJSON(t, f, "POST", base+"/jobs", writer, actor, map[string]any{"title": "Unfinished", "worker_id": target}, 201)["id"].(string)
	jobRefusal := require(t, request(f.handler, "POST", retire, writer, "retire-job", actor, `{}`), 409)
	if got := jobRefusal["error"].(map[string]any)["message"]; got != "Complete or reassign the listed jobs, then refresh the retirement preview." {
		t.Fatalf("job-only retirement guidance = %q", got)
	}

	var notice string
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		notice, err = inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: project, PrincipalID: "service-lifecycle-sync"}, "retirement-cleanup", target, "A Controller notice")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	note := retirementJSON(t, f, "POST", base+"/notes", writer, actor, map[string]any{"worker_id": target, "job_id": "", "phase": "", "kind": "reminder", "body": "Pending handoff"}, 201)["id"].(string)
	live := httptest.NewServer(f.handler)
	defer live.Close()
	fixtureCredential := filepath.Join(t.TempDir(), "fixture-credential")
	if err := os.WriteFile(fixtureCredential, []byte(writer), 0600); err != nil {
		t.Fatal(err)
	}
	bound, err := client.New(t.Context(), profile.Binding{Context: profile.Context{Profile: "fixture", ServerURL: live.URL, InstanceID: f.store.InstanceID(), ProjectID: project, WorkerID: actor}, CredentialFile: fixtureCredential})
	if err != nil {
		t.Fatal(err)
	}
	defer bound.Close()
	eventsBefore := count(t, f.store, "events")
	want := client.WorkerRetirementBlockers{
		Jobs:     client.WorkerRetirementBlocker{Count: 1, IDs: []string{job}},
		Notes:    client.WorkerRetirementBlocker{Count: 1, IDs: []string{note}},
		Messages: client.WorkerRetirementBlocker{Count: 1, IDs: []string{notice}},
	}
	_, err = bound.RetireWorker(t.Context(), "typed-retirement-blocked", target)
	var clientFailure *client.Error
	if !errors.As(err, &clientFailure) || clientFailure.Code != "worker_retirement_blocked" ||
		clientFailure.Status != http.StatusConflict || clientFailure.OutcomeUnknown || !reflect.DeepEqual(clientFailure.Details, want) {
		t.Fatalf("typed retirement did not retain a definite refusal with all blockers: %v", err)
	}
	if unchanged, err := bound.WorkerRetirement(t.Context(), target); err != nil || unchanged.Retired || unchanged.CanRetire ||
		!reflect.DeepEqual(unchanged.Blockers, want) || count(t, f.store, "events") != eventsBefore || count(t, f.store, "worker_retirements") != 0 {
		t.Fatalf("blocked typed retirement changed state: %+v, %v", unchanged, err)
	}
	retirementJSON(t, f, "PATCH", base+"/jobs/"+job, writer, actor, map[string]any{"expected_revision": 1, "status": "completed"}, 200)
	retirementJSON(t, f, "PATCH", base+"/notes/"+note, writer, actor, map[string]any{"expected_revision": 1, "status": "consumed"}, 200)

	refused := require(t, request(f.handler, "POST", retire, writer, "retire-notice", actor, `{}`), 409)
	failure := refused["error"].(map[string]any)
	message := failure["message"].(string)
	if failure["code"] != "worker_retirement_blocked" || len(message) > 512 ||
		strings.Contains(message, "listed jobs") || strings.Contains(message, "listed notes") ||
		!strings.Contains(message, "Idempotency-Key") ||
		!strings.Contains(message, "Read Controller notices with X-FC-Inbox-Origin: controller-v1") ||
		!strings.Contains(message, "Recipients acknowledge with {} when selected with X-FC-Worker") ||
		!strings.Contains(message, "a project manager sets X-FC-Worker to the acting worker") ||
		!strings.Contains(message, "puts the recipient ID in body field worker_id") ||
		!strings.Contains(message, "Refresh the retirement preview.") {
		t.Fatalf("missing Controller cleanup guidance: %#v", failure)
	}
	details, _ := failure["details"].(map[string]any)
	messages, _ := details["messages"].(map[string]any)
	ids, _ := messages["ids"].([]any)
	if messages["count"] != float64(1) || len(ids) != 1 || ids[0] != notice {
		t.Fatalf("retirement response did not identify the Controller notice blocker: %#v", details)
	}
	preview := retirementStatus(t, f, base+"/workers/"+target+"/retirement", writer)
	if preview.CanRetire || preview.Blockers.Messages.Count != 1 || !slices.Equal(preview.Blockers.Messages.IDs, []string{notice}) {
		t.Fatalf("Controller blocker missing from preview: %+v", preview)
	}
	messagePath := base + "/messages/" + notice
	require(t, request(f.handler, "GET", messagePath, writer, "", target, ""), 404)
	optIn := httptest.NewRequest("GET", messagePath, nil)
	optIn.Header.Set("Authorization", "Bearer "+writer)
	optIn.Header.Set("X-FC-Worker", target)
	optIn.Header.Set(core.InboxOriginHeader, "controller-v1")
	got := httptest.NewRecorder()
	f.handler.ServeHTTP(got, optIn)
	if require(t, got, 200)["origin_kind"] != "controller" {
		t.Fatalf("selected read did not identify Controller origin: %s", got.Body.String())
	}
	// A manager's dedicated connector acts as its own worker; the
	// explicitly selected recipient is separate from that binding.
	const manager = "retirement-notice-manager"
	credential := projectManagerGrant(t, f, project, manager)
	if _, err := f.store.DB().ExecContext(t.Context(), "INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)", credential, project, actor); err != nil {
		t.Fatal(err)
	}
	require(t, request(f.handler, "POST", messagePath+"/ack", manager, "ack-retirement-notice", actor, `{"worker_id":"`+target+`"}`), 200)
	if ready := retirementStatus(t, f, base+"/workers/"+target+"/retirement", writer); !ready.CanRetire || ready.Blockers.Messages.Count != 0 {
		t.Fatalf("manager acknowledgement did not clear the Controller blocker: %+v", ready)
	}
	require(t, request(f.handler, "POST", retire, writer, "retire-notice", actor, `{}`), 200)
}

func TestWorkerRetirementBlockersCleanupHistoryAndActiveTargets(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	base := "/api/v1/projects/" + project
	path := base + "/workers/" + target
	writer, manager := "retirement-writer", "retirement-manager"
	f.grant(t, project, writer, true)
	projectManagerGrant(t, f, project, manager)
	replacement := f.worker(t, project, "Replacement")
	job := retirementJSON(t, f, "POST", base+"/jobs", writer, actor, map[string]any{"title": "Unfinished", "worker_id": target}, 201)["id"].(string)
	completed := retirementJSON(t, f, "POST", base+"/jobs", writer, actor, map[string]any{"title": "Historical", "worker_id": target, "status": "completed"}, 201)["id"].(string)
	createNote := func(worker, job string) string {
		return retirementJSON(t, f, "POST", base+"/notes", writer, actor, map[string]any{"worker_id": worker, "job_id": job, "phase": "", "kind": "reminder", "body": "Retained reminder"}, 201)["id"].(string)
	}
	direct, assigned, historical := createNote(target, ""), createNote("", job), createNote("", completed)
	message := retirementJSON(t, f, "POST", base+"/messages", writer, actor, map[string]any{"recipient_worker_id": target, "body": "Retained incoming message"}, 201)["id"].(string)
	preview := retirementStatus(t, f, path+"/retirement", writer)
	if preview.CanRetire || preview.Retired || preview.WorkerID != target || preview.Blockers.Jobs.Count != 1 || preview.Blockers.Notes.Count != 3 || preview.Blockers.Messages.Count != 1 || preview.Blockers.Jobs.IDs[0] != job || preview.Blockers.Messages.IDs[0] != message {
		t.Fatal("unfinished applicable work was omitted", preview, assigned)
	}
	before := count(t, f.store, "events")
	blocked := require(t, request(f.handler, "POST", path+"/retire", writer, "retire-target", actor, `{}`), 409)
	if blocked["error"].(map[string]any)["code"] != "worker_retirement_blocked" || count(t, f.store, "events") != before || count(t, f.store, "worker_retirements") != 0 {
		t.Fatal("blocked retirement changed state", blocked)
	}
	retirementJSON(t, f, "PATCH", base+"/jobs/"+job, writer, actor, map[string]any{"expected_revision": 1, "worker_id": replacement}, 200)
	preview = retirementStatus(t, f, path+"/retirement", writer)
	if preview.Blockers.Jobs.Count != 0 || preview.Blockers.Notes.Count != 2 {
		t.Fatal("job reassignment did not move its pending note applicability", preview)
	}
	for _, id := range []string{direct, historical} {
		retirementJSON(t, f, "PATCH", base+"/notes/"+id, writer, actor, map[string]any{"expected_revision": 1, "status": "consumed"}, 200)
	}
	ack := base + "/messages/" + message + "/ack"
	body := `{"worker_id":"` + target + `"}`
	require(t, request(f.handler, "POST", ack, writer, "not-manager", actor, body), 403)
	require(t, request(f.handler, "POST", ack, manager, "manager-ack", actor, body), 200)
	var principal, payload string
	if err := f.store.DB().QueryRow(`SELECT actor_id,payload_json FROM events WHERE project_id=? AND event_type='message.acknowledged' AND resource_id=?`, project, message).Scan(&principal, &payload); err != nil || principal == "" || !strings.Contains(payload, target) || !strings.Contains(payload, `"actor_worker_id":"`+actor+`"`) {
		t.Fatal("on-behalf acknowledgement lost actual actor or recipient", principal, payload, err)
	}
	preview = retirementStatus(t, f, path+"/retirement", writer)
	if !preview.CanRetire || preview.Blockers.Messages.Count != 0 || preview.Blockers.Notes.Count != 0 {
		t.Fatal("explicit cleanup did not permit retirement", preview)
	}
	if _, err := f.store.DB().Exec(`CREATE TRIGGER refuse_retirement_event BEFORE INSERT ON events WHEN NEW.event_type='workers.retired' BEGIN SELECT RAISE(ABORT,'synthetic retirement event failure'); END`); err != nil {
		t.Fatal(err)
	}
	require(t, request(f.handler, "POST", path+"/retire", writer, "retire-target", actor, `{}`), 500)
	if count(t, f.store, "worker_retirements") != 0 {
		t.Fatal("failed retirement event left a retired identity")
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER refuse_retirement_event`); err != nil {
		t.Fatal(err)
	}
	retired := request(f.handler, "POST", path+"/retire", writer, "retire-target", actor, `{}`)
	result := require(t, retired, 200)
	if result["id"] != target || result["revision"] != float64(2) || result["outcome"] != "retired" {
		t.Fatal(result)
	}
	before = count(t, f.store, "events")
	replay := request(f.handler, "POST", path+"/retire", writer, "retire-target", actor, `{}`)
	if replay.Code != 200 || !bytes.Equal(retired.Body.Bytes(), replay.Body.Bytes()) || count(t, f.store, "events") != before {
		t.Fatal("retirement replay changed original receipt or history", replay.Body.String())
	}
	unchanged := require(t, request(f.handler, "POST", path+"/retire", writer, "already-retired", actor, `{}`), 200)
	if unchanged["outcome"] != "unchanged" || count(t, f.store, "events") != before {
		t.Fatal("repeat retirement created another transition", unchanged)
	}
	preview = retirementStatus(t, f, path+"/retirement", writer)
	if !preview.Retired || preview.CanRetire {
		t.Fatal(preview)
	}
	active := request(f.handler, "GET", base+"/workers", writer, "", "", "")
	require(t, active, 200)
	if strings.Contains(active.Body.String(), target) || strings.Contains(active.Body.String(), `"retired":false`) {
		t.Fatal("retired worker remained an ordinary target", active.Body.String())
	}
	archive := request(f.handler, "GET", base+"/workers?include_retired=true", writer, "", "", "")
	require(t, archive, 200)
	if !strings.Contains(archive.Body.String(), target) || !strings.Contains(archive.Body.String(), `"retired":true`) {
		t.Fatal("archived worker disappeared", archive.Body.String())
	}
	if direct := require(t, request(f.handler, "GET", path, writer, "", target, ""), 200); direct["retired"] != true {
		t.Fatal("historical worker attribution/authentication was revoked", direct)
	}
	// Historical corrections stay available, while reopening/attaching new
	// unfinished work and sending to or from the retired identity are refused.
	retirementJSON(t, f, "PATCH", base+"/jobs/"+completed, writer, actor, map[string]any{"expected_revision": 1, "brief": "Historical correction"}, 200)
	for _, call := range []struct{ method, route, acting, body string }{
		{"POST", base + "/jobs", actor, `{"title":"New","worker_id":"` + target + `"}`},
		{"PATCH", base + "/jobs/" + completed, actor, `{"expected_revision":2,"status":"active"}`},
		{"PATCH", base + "/notes/" + direct, actor, `{"expected_revision":2,"status":"pending"}`},
		{"POST", base + "/notes", actor, `{"worker_id":"` + target + `","job_id":"","phase":"","kind":"reminder","body":"New"}`},
		{"POST", base + "/notes", actor, `{"worker_id":"","job_id":"` + completed + `","phase":"","kind":"reminder","body":"New"}`},
		{"POST", base + "/messages", actor, `{"recipient_worker_id":"` + target + `","body":"New"}`},
		{"POST", base + "/messages", target, `{"recipient_worker_id":"` + actor + `","body":"New"}`},
	} {
		value := require(t, request(f.handler, call.method, call.route, writer, core.NewID("refused"), call.acting, call.body), 409)
		if value["error"].(map[string]any)["code"] != "worker_retired" {
			t.Fatal("new retired target was not refused", value)
		}
	}
	retirementJSON(t, f, "PATCH", base+"/notes/"+direct, writer, actor, map[string]any{"expected_revision": 2, "body": "Historical note correction"}, 200)
	retirementJSON(t, f, "GET", base+"/jobs/"+completed+"/history", writer, target, nil, 200)
	var columns int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM pragma_table_info('workers')`).Scan(&columns); err != nil || columns != 3 {
		t.Fatal("retirement rewrote base worker history schema", columns, err)
	}
}

// Named callers let the test distinguish the two handlers in the admission
// wait, rather than mistaking an unrelated writer or goroutine for a contender.
func retirementRaceRequest(f *fixture, path, actor string) *httptest.ResponseRecorder {
	return request(f.handler, "POST", path+"/retire", f.admin, "race-retire", actor, "{}")
}

func retirementRaceAssignment(f *fixture, base, actor, target string) *httptest.ResponseRecorder {
	return request(f.handler, "POST", base+"/jobs", f.admin, "race-job", actor, `{"title":"Racing assignment","worker_id":"`+target+`"}`)
}

func TestWorkerRetirementAdmissionRaceAndBoundedBlockers(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	base := "/api/v1/projects/" + project
	path := base + "/workers/" + target
	req := httptest.NewRequest("POST", "/", nil)
	req.SetPathValue("project_id", project)
	req.Header.Set("Authorization", "Bearer "+f.admin)
	scope, err := f.store.Scope(req, "write")
	if err != nil {
		t.Fatal(err)
	}
	entered, release, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var releaseOnce sync.Once
	releaseWriter := func() { releaseOnce.Do(func() { close(release) }) }
	var writers sync.WaitGroup
	defer func() {
		releaseWriter()
		allDone := make(chan struct{})
		go func() { writers.Wait(); close(allDone) }()
		select {
		case <-allDone:
		case <-time.After(3 * time.Second):
			t.Error("test writers did not exit after admission release")
		}
	}()
	writers.Add(1)
	go func() {
		defer writers.Done()
		_, err := f.store.Mutate(t.Context(), scope, core.Mutation{
			Operation: "proof.retirement_hold", Target: target, Key: "hold-retirement-race", Request: struct{}{},
		}, func(context.Context, *sql.Tx) (any, error) {
			close(entered)
			<-release
			return struct{}{}, nil
		})
		held <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("test writer did not acquire admission")
	}
	retire, assign := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	writers.Add(2)
	go func() { defer writers.Done(); retire <- retirementRaceRequest(f, path, actor) }()
	go func() { defer writers.Done(); assign <- retirementRaceAssignment(f, base, actor, target) }()
	// Go 1.27's runtime.Stack wait labels are test instrumentation only.
	// Match two separately owned handlers and Store.Mutate, not file offsets
	// or a global goroutine count. Fail closed if the pinned format changes.
	stack := make([]byte, 64<<10)
	deadline := time.Now().Add(time.Second)
	for {
		retirementWaiting, assignmentWaiting := false, false
		n := runtime.Stack(stack, true)
		if n == len(stack) {
			stack = make([]byte, 2*len(stack))
			continue
		}
		for _, trace := range strings.Split(string(stack[:n]), "\n\n") {
			firstLine, _, _ := strings.Cut(trace, "\n")
			if !strings.Contains(firstLine, "[select]") || !strings.Contains(trace, "internal/core.(*Store).Mutate(") {
				continue
			}
			retirementWaiting = retirementWaiting || strings.Contains(trace, ".retirementRaceRequest(")
			assignmentWaiting = assignmentWaiting || strings.Contains(trace, ".retirementRaceAssignment(")
		}
		if retirementWaiting && assignmentWaiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("did not observe both requests waiting for write admission: retirement=%t assignment=%t", retirementWaiting, assignmentWaiting)
		}
		time.Sleep(time.Millisecond)
	}
	releaseWriter()
	select {
	case err := <-held:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("test writer did not return")
	}
	result := func(name string, response <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		select {
		case got := <-response:
			return got
		case <-time.After(3 * time.Second):
			t.Fatalf("%s did not return after write admission was released", name)
			return nil
		}
	}
	r, a := result("retirement", retire), result("assignment", assign)
	if !(r.Code == 200 && a.Code == 409 || r.Code == 409 && a.Code == 201) {
		t.Fatal("retirement and new assignment both succeeded or lost state", r.Code, r.Body.String(), a.Code, a.Body.String())
	}
	bounded := f.worker(t, project, "Many notes")
	for i := range 21 {
		retirementJSON(t, f, "POST", base+"/notes", f.admin, actor, map[string]any{"worker_id": bounded, "job_id": "", "phase": "", "kind": "reminder", "body": fmt.Sprintf("Pending %d", i)}, 201)
	}
	preview := retirementStatus(t, f, base+"/workers/"+bounded+"/retirement", f.admin)
	if preview.Blockers.Notes.Count != 21 || len(preview.Blockers.Notes.IDs) != 20 || preview.CanRetire {
		t.Fatal("blocker response truncated its actual count or exceeded ID bound", preview)
	}
}

func TestWorkerRetirementManagementAckReplayReauthorizesAndIsolates(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	base := "/api/v1/projects/" + project
	writer, manager := "ack-writer", "ack-manager"
	f.grant(t, project, writer, true)
	id := projectManagerGrant(t, f, project, manager)
	message := retirementJSON(t, f, "POST", base+"/messages", writer, actor, map[string]any{"recipient_worker_id": target, "body": "Incoming"}, 201)["id"].(string)
	path := base + "/messages/" + message + "/ack"
	body := `{"worker_id":"` + target + `"}`
	for _, invalid := range []string{`{"worker_id":null}`, `{"worker_id":""}`} {
		require(t, request(f.handler, "POST", path, writer, core.NewID("invalid-ack"), actor, invalid), 400)
	}
	require(t, request(f.handler, "POST", path, writer, "ordinary-other-ack", actor, body), 403)
	original := request(f.handler, "POST", path, manager, "managed-ack", actor, body)
	require(t, original, 200)
	if _, err := f.store.DB().Exec(`UPDATE grants SET can_manage=0 WHERE credential_id=? AND project_id=?`, id, project); err != nil {
		t.Fatal(err)
	}
	require(t, request(f.handler, "POST", path, manager, "managed-ack", actor, body), 403)
	if _, err := f.store.DB().Exec(`UPDATE grants SET can_manage=1 WHERE credential_id=? AND project_id=?`, id, project); err != nil {
		t.Fatal(err)
	}
	replay := request(f.handler, "POST", path, manager, "managed-ack", actor, body)
	if replay.Code != 200 || !bytes.Equal(original.Body.Bytes(), replay.Body.Bytes()) {
		t.Fatal("recovery changed the original explicit acknowledgement", replay.Body.String())
	}
	// Default and explicit-own acknowledgement preserve ordinary writer access.
	for i, ackBody := range []string{`{}`, body} {
		message := retirementJSON(t, f, "POST", base+"/messages", writer, actor, map[string]any{"recipient_worker_id": target, "body": "Own incoming"}, 201)["id"].(string)
		require(t, request(f.handler, "POST", base+"/messages/"+message+"/ack", writer, fmt.Sprintf("own-%d", i), target, ackBody), 200)
	}
	other := f.project(t, "owner/two")
	foreign := f.worker(t, other, "Foreign")
	require(t, request(f.handler, "GET", base+"/workers/"+foreign+"/retirement", writer, "", "", ""), 404)
	require(t, request(f.handler, "POST", base+"/workers/"+foreign+"/retire", writer, "foreign-retire", actor, `{}`), 404)
	require(t, request(f.handler, "POST", "/api/v1/projects/"+other+"/workers/"+foreign+"/retire", writer, "other-project-retire", "", `{}`), 403)
	reader := "retirement-reader"
	f.grant(t, project, reader, false)
	require(t, request(f.handler, "GET", base+"/workers/"+target+"/retirement", reader, "", "", ""), 200)
	require(t, request(f.handler, "POST", base+"/workers/"+target+"/retire", reader, "reader-retire", "", `{}`), 403)
}

func TestWorkerListRawQueryBound(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/query-bound")
	base := "/api/v1/projects/" + project + "/workers?"
	// Leading zeroes retain a valid page limit, distinguishing the raw byte
	// bound from cursor/value validation.
	for _, size := range []int{16 << 10, (16 << 10) + 1} {
		query := "limit=" + strings.Repeat("0", size-len("limit=1")) + "1"
		status := 200
		if size > 16<<10 {
			status = 400
		}
		require(t, request(f.handler, "GET", base+query, f.admin, "", "", ""), status)
	}
}
func TestWorkerRetirementNoteBlockersDeduplicateAndKeepScope(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	base := "/api/v1/projects/" + project
	other := f.worker(t, project, "Other")
	job := func(worker string) string {
		return retirementJSON(t, f, "POST", base+"/jobs", f.admin, actor, map[string]any{"title": "Retained job", "worker_id": worker, "status": "completed"}, 201)["id"].(string)
	}
	note := func(worker, job string) string {
		return retirementJSON(t, f, "POST", base+"/notes", f.admin, actor, map[string]any{"worker_id": worker, "job_id": job, "phase": "", "kind": "reminder", "body": "Retained note"}, 201)["id"].(string)
	}
	owned, unrelated, unassigned := job(target), job(other), job("")
	both := note(target, owned)
	direct := note(target, "")
	jobOnly := note("", owned)
	directOtherJob := note(target, unrelated)
	note(other, unrelated)
	note("", unassigned)
	dismissed := note(target, owned)
	retirementJSON(t, f, "PATCH", base+"/notes/"+dismissed, f.admin, actor, map[string]any{"expected_revision": 1, "status": "consumed"}, 200)

	foreign := f.project(t, "owner/two")
	foreignWorker := f.worker(t, foreign, "Foreign")
	retirementJSON(t, f, "POST", "/api/v1/projects/"+foreign+"/notes", f.admin, foreignWorker, map[string]any{"worker_id": foreignWorker, "job_id": "", "phase": "", "kind": "reminder", "body": "Other project note"}, 201)

	want := []string{both, direct, jobOnly, directOtherJob}
	slices.Sort(want)
	refused := require(t, request(f.handler, "POST", base+"/workers/"+target+"/retire", f.admin, "retire-note-blockers", actor, `{}`), 409)
	if got := refused["error"].(map[string]any)["message"]; got != "Reassign only this worker's completed jobs; don't reopen. Clear listed notes only with stable ownership. Refresh the retirement preview." {
		t.Fatalf("note retirement guidance = %q", got)
	}
	got := retirementStatus(t, f, base+"/workers/"+target+"/retirement", f.admin).Blockers.Notes
	if got.Count != len(want) || !slices.Equal(got.IDs, want) {
		t.Fatalf("pending note blockers: got %v, want sorted unique IDs %v", got, want)
	}
}
