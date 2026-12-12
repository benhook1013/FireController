package server_test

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
	"slices"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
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
	f := setup(t)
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
	var notice string
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		notice, err = inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: project, PrincipalID: "service-lifecycle-sync"}, "retirement-cleanup", target, "A Controller notice")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	refused := require(t, request(f.handler, "POST", retire, writer, "retire-notice", actor, `{}`), 409)
	failure := refused["error"].(map[string]any)
	if failure["code"] != "worker_retirement_blocked" || !strings.Contains(failure["message"].(string), "X-FC-Inbox-Origin: controller-v1") {
		t.Fatalf("missing Controller cleanup guidance: %#v", failure)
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
	require(t, request(f.handler, "POST", messagePath+"/ack", writer, "ack-retirement-notice", target, `{}`), 200)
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

func TestWorkerRetirementAdmissionRaceAndBoundedBlockers(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	base := "/api/v1/projects/" + project
	path := base + "/workers/" + target
	start := make(chan struct{})
	retire, assign := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() {
		<-start
		retire <- request(f.handler, "POST", path+"/retire", f.admin, "race-retire", actor, `{}`)
	}()
	go func() {
		<-start
		assign <- request(f.handler, "POST", base+"/jobs", f.admin, "race-job", actor, `{"title":"Racing assignment","worker_id":"`+target+`"}`)
	}()
	close(start)
	r, a := <-retire, <-assign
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

func TestWorkerRetirementBrowserOriginAndConcurrentReplay(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	writer := "retirement-browser-writer"
	f.grant(t, project, writer, true)
	path := "/api/v1/projects/" + project + "/workers/" + target + "/retire"
	sessionID := strings.Repeat("a", 32)
	cookie := browserActionsLogin(t, f, project, writer, sessionID, false)
	bad := browserActionRequest(f, "POST", path, sessionID, cookie, actor, "retire-cookie", `{}`)
	bad.Header.Set("Origin", "https://foreign.example")
	require(t, serveBrowserAction(f, bad), 403)
	original := serveBrowserAction(f, browserActionRequest(f, "POST", path, sessionID, cookie, actor, "retire-cookie", `{}`))
	require(t, original, 200)
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			results <- serveBrowserAction(f, browserActionRequest(f, "POST", path, sessionID, cookie, actor, "retire-cookie", `{}`))
		}()
	}
	for range 2 {
		replay := <-results
		if replay.Code != 200 || !bytes.Equal(original.Body.Bytes(), replay.Body.Bytes()) {
			t.Fatal("concurrent cookie replay changed original retirement", replay.Code, replay.Body.String())
		}
	}
	if count(t, f.store, "worker_retirements") != 1 {
		t.Fatal("concurrent retirement duplicated identity state")
	}
}

func TestWorkerRetirementACKRequiresActingWorker(t *testing.T) {
	for _, tc := range []struct {
		name              string
		onBehalf          bool
		explicitRecipient bool
	}{
		{name: "manager", onBehalf: true, explicitRecipient: true},
		{name: "administrator", onBehalf: true, explicitRecipient: true},
		{name: "writer-default"},
		{name: "writer-explicit", explicitRecipient: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, project, sender, recipient := retirementFixture(t)
			base := "/api/v1/projects/" + project
			writer := "synthetic-ack-writer-token"
			f.grant(t, project, writer, true)
			token := writer
			switch tc.name {
			case "manager":
				token = "synthetic-ack-manager-token"
				projectManagerGrant(t, f, project, token)
			case "administrator":
				token = f.admin
			}
			actor := recipient
			if tc.onBehalf {
				actor = sender
			}
			body := `{}`
			if tc.explicitRecipient {
				body = `{"worker_id":"` + recipient + `"}`
			}
			sent := retirementJSON(t, f, "POST", base+"/messages", writer, sender, map[string]any{"recipient_worker_id": recipient, "body": "Synthetic pending acknowledgement"}, http.StatusCreated)
			message, conversation := sent["id"].(string), sent["conversation_id"].(string)
			path := base + "/messages/" + message + "/ack"
			type receiptState struct {
				receipts, events   int
				seen, acknowledged bool
				revision           int64
			}
			snapshot := func() receiptState {
				t.Helper()
				state := receiptState{receipts: count(t, f.store, "receipts"), events: count(t, f.store, "events")}
				if err := f.store.DB().QueryRow(`SELECT seen,acknowledged,revision FROM inbox_recipient_state WHERE project_id=? AND message_id=? AND worker_id=?`, project, message, recipient).Scan(&state.seen, &state.acknowledged, &state.revision); err != nil {
					t.Fatal(err)
				}
				return state
			}
			before := snapshot()
			if before.seen || before.acknowledged || before.revision != 1 {
				t.Fatalf("unexpected initial recipient state: %+v", before)
			}
			reject := func(token, actor, key string, status int, code string) {
				t.Helper()
				result := require(t, request(f.handler, "POST", path, token, key, actor, body), status)
				if result["error"].(map[string]any)["code"] != code {
					t.Fatal("unexpected acknowledgement refusal", result)
				}
			}
			reject(token, "", "ack", http.StatusBadRequest, "validation_failed")
			if got := snapshot(); got != before {
				t.Fatalf("missing acting worker changed durable state: before=%+v after=%+v", before, got)
			}
			if tc.onBehalf {
				reject(writer, actor, "writer-ack", http.StatusForbidden, "forbidden")
				if got := snapshot(); got != before {
					t.Fatalf("ordinary writer changed another recipient's state: %+v", got)
				}
			}

			// A rejected request must not reserve its key or poison a corrected retry.
			first := request(f.handler, "POST", path, token, "ack", actor, body)
			result := require(t, first, http.StatusOK)
			if result["id"] != message || result["conversation_id"] != conversation || result["outcome"] != "acknowledged" {
				t.Fatalf("unexpected acknowledgement receipt: %+v", result)
			}
			want := before
			want.receipts++
			want.events++
			want.seen, want.acknowledged = true, true
			want.revision++
			if got := snapshot(); got != want {
				t.Fatalf("acknowledgement did not commit exactly one transition: want=%+v got=%+v", want, got)
			}

			var eventActor, payloadJSON, principal string
			var revision int64
			if err := f.store.DB().QueryRow(`SELECT actor_id,payload_json,revision FROM events WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`, project, message).Scan(&eventActor, &payloadJSON, &revision); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte(token))
			if err := f.store.DB().QueryRow(`SELECT principal_id FROM credentials WHERE token_sha256=?`, hex.EncodeToString(sum[:])).Scan(&principal); err != nil {
				t.Fatal(err)
			}
			var payload map[string]string
			if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
				t.Fatal(err)
			}
			if eventActor != principal || revision != want.revision || payload["recipient_worker_id"] != recipient || payload["conversation_id"] != conversation {
				t.Fatalf("acknowledgement lost principal or recipient attribution: actor=%q revision=%d payload=%v", eventActor, revision, payload)
			}
			actingWorker, hasActingWorker := payload["actor_worker_id"]
			if tc.onBehalf && (!hasActingWorker || actingWorker != actor) || !tc.onBehalf && hasActingWorker {
				t.Fatalf("acting-worker audit attribution changed: %v", payload)
			}

			replay := request(f.handler, "POST", path, token, "ack", actor, body)
			require(t, replay, http.StatusOK)
			if !bytes.Equal(replay.Body.Bytes(), first.Body.Bytes()) {
				t.Fatal("exact-key replay changed the original acknowledgement receipt")
			}
			if got := snapshot(); got != want {
				t.Fatalf("exact-key replay changed durable state: %+v", got)
			}
			reject(token, "", "ack", http.StatusBadRequest, "validation_failed")
			if got := snapshot(); got != want {
				t.Fatalf("replay without acting worker changed durable state: %+v", got)
			}
		})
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
	got := retirementStatus(t, f, base+"/workers/"+target+"/retirement", f.admin).Blockers.Notes
	if got.Count != len(want) || !slices.Equal(got.IDs, want) {
		t.Fatalf("pending note blockers: got %v, want sorted unique IDs %v", got, want)
	}
}
