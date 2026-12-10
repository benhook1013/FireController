package jobs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/server"
)

type pauseValue struct {
	WorkerID string `json:"worker_id"`
	Revision int64  `json:"revision"`
	Paused   bool   `json:"paused"`
	Reason   string `json:"reason"`
}
type pauseEntry struct {
	WorkerID      string `json:"worker_id"`
	Revision      int64  `json:"revision"`
	Paused        bool   `json:"paused"`
	Reason        string `json:"reason"`
	ActorID       string `json:"actor_id"`
	ActorWorkerID string `json:"actor_worker_id"`
	CreatedAt     string `json:"created_at"`
}
type pausePage struct {
	Items   []pauseEntry `json:"items"`
	Cursor  string       `json:"cursor"`
	HasMore bool         `json:"has_more"`
}

func pausePath(project, worker string) string {
	return "/api/v1/projects/" + project + "/workers/" + worker + "/pause"
}
func pauseRequest(revision int64, paused bool, reason string) map[string]any {
	return map[string]any{"expected_revision": revision, "paused": paused, "reason": reason}
}
func pauseRead(t *testing.T, a *testAPI, path, token string) pauseValue {
	t.Helper()
	r := a.call("GET", path, token, "", nil)
	progressOK(t, r, 200)
	var value pauseValue
	decodeResponse(t, r, &value)
	return value
}
func pauseCounts(t *testing.T, a *testAPI) map[string]int {
	t.Helper()
	out := primaryCounts(t, a)
	for _, table := range []string{"worker_pause_state", "worker_pause_history"} {
		var n int
		if err := a.store.DB().QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		out[table] = n
	}
	return out
}

func TestWorkerPauseIndependentLifecycleAndQuietReads(t *testing.T) {
	a, p, token, w, other, j1, _ := primaryFixture(t)
	path := pausePath(p, w)
	base := "/api/v1/projects/" + p
	for _, ensure := range []func(context.Context, *core.Store) error{inbox.EnsureSchema, reviewexec.EnsurePolicySchema} {
		if err := ensure(t.Context(), a.store); err != nil {
			t.Fatal(err)
		}
	}
	inbox.Register(a.mux, a.store)
	engine, err := reviewexec.New(a.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine.Register(a.mux)
	progressOK(t, a.callWorker("POST", base+"/messages", token, other, "private-message", map[string]any{"recipient_worker_id": w, "body": "Pending coordination"}), 201)
	progressOK(t, a.call("POST", base+"/reviews/policy", a.admin, "review-policy", map[string]any{"expected_revision": 0, "required_channels": []string{"hosted", "cli"}, "paused_channels": []string{}, "max_review_files": 0}), 200)
	progressOK(t, a.call("PUT", primaryPath(p, w), token, "focus", primaryRequest(0, j1)), 200)
	routes := []string{base + "/jobs/" + j1, base + "/jobs/" + j1 + "/history", base + "/jobs/" + j1 + "/checkpoints", base + "/jobs/" + j1 + "/updates", base + "/jobs/" + j1 + "/checklist", primaryPath(p, w), base + "/inbox/" + w, base + "/reviews/policy"}
	stable := map[string]string{}
	for _, route := range routes {
		r := a.call("GET", route, token, "", nil)
		progressOK(t, r, 200)
		stable[route] = r.Body.String()
	}
	before := pauseCounts(t, a)
	if current := pauseRead(t, a, path, token); current != (pauseValue{WorkerID: w}) {
		t.Fatal(current)
	}
	history := a.call("GET", path+"/history", token, "", nil)
	progressOK(t, history, 200)
	var empty pausePage
	decodeResponse(t, history, &empty)
	if empty.Items == nil || len(empty.Items) != 0 || !reflect.DeepEqual(before, pauseCounts(t, a)) {
		t.Fatal("default read was not quiet", empty)
	}
	clear := a.call("PUT", path, token, "initial-resume", pauseRequest(0, false, ""))
	progressOK(t, clear, 200)
	var receipt receipt
	decodeResponse(t, clear, &receipt)
	if receipt.Revision != 0 || receipt.Outcome != "unchanged" {
		t.Fatal(receipt)
	}
	before["receipts"]++
	if !reflect.DeepEqual(before, pauseCounts(t, a)) {
		t.Fatal("initial resume invented state/history")
	}
	reason := "  Wait <literal> 雪\n\tFor direction  "
	first := a.callWorker("PUT", path, token, other, "pause-original", pauseRequest(0, true, reason))
	progressOK(t, first, 200)
	decodeResponse(t, first, &receipt)
	if receipt.ID != w || receipt.Revision != 1 || receipt.Outcome != "updated" || strings.Contains(first.Body.String(), "direction") {
		t.Fatal("bad/noncompact pause receipt", receipt)
	}
	if got := pauseRead(t, a, path, token); got.Reason != reason || !got.Paused || got.Revision != 1 {
		t.Fatal("reason normalized", got)
	}
	before = pauseCounts(t, a)
	progressOK(t, a.call("PUT", path, token, "same-pause", pauseRequest(1, true, reason)), 200)
	before["receipts"]++
	if !reflect.DeepEqual(before, pauseCounts(t, a)) {
		t.Fatal("identical pause changed state/event/history")
	}
	progressOK(t, a.call("PUT", path, token, "correct-reason", pauseRequest(1, true, "Corrected source")), 200)
	progressOK(t, a.call("PUT", path, token, "resume", pauseRequest(2, false, "")), 200)
	if got := pauseRead(t, a, path, token); got.Paused || got.Reason != "" || got.Revision != 3 {
		t.Fatal(got)
	}
	before = pauseCounts(t, a)
	replay := a.callWorker("PUT", path, token, other, "pause-original", pauseRequest(0, true, reason))
	progressOK(t, replay, 200)
	if replay.Body.String() != first.Body.String() || !reflect.DeepEqual(before, pauseCounts(t, a)) {
		t.Fatal("historical replay repeated effects")
	}
	primaryError(t, a.callWorker("PUT", path, token, other, "pause-original", pauseRequest(0, true, "Changed request")), 409, "idempotency_conflict")
	for route, want := range stable {
		if a.call("GET", route, token, "", nil).Body.String() != want {
			t.Fatal("pause/resume changed unrelated coordination", route)
		}
	}
	// The pause is durable coordination state, not a write gate or review pause.
	progressOK(t, a.call("PUT", path, token, "paused-again", pauseRequest(3, true, "")), 200)
	progressOK(t, a.call("POST", base+"/jobs", token, "new-assignment", map[string]any{"title": "New assignment", "worker_id": w}), 201)
	progressOK(t, a.call("PATCH", base+"/jobs/"+j1, token, "blocked-while-paused", map[string]any{"expected_revision": 1, "status": "blocked"}), 200)
	progressOK(t, a.callWorker("PATCH", base+"/jobs/"+j1, token, w, "progress-while-paused", map[string]any{"expected_revision": 2, "progress": map[string]any{"summary": "Still coordinated", "next": "Wait"}}), 200)
	if got := readWorking(t, a, base+"/jobs/"+j1, token); got.Revision != 3 || got.Progress.Summary != "Still coordinated" || got.Progress.Next != "Wait" {
		t.Fatalf("paused worker progress was not persisted: %+v", got)
	}

	if got := pauseRead(t, a, path, token); !got.Paused || got.Revision != 4 || got.Reason != "" {
		t.Fatal("ordinary writes resumed worker", got)
	}
	for _, route := range []string{primaryPath(p, w), base + "/inbox/" + w, base + "/reviews/policy"} {
		if a.call("GET", route, token, "", nil).Body.String() != stable[route] {
			t.Fatal("paused writes changed unrelated state", route)
		}
	}
	r := a.call("GET", path+"/history", token, "", nil)
	progressOK(t, r, 200)
	var page pausePage
	decodeResponse(t, r, &page)
	if len(page.Items) != 4 || page.Items[3].Reason != reason || page.Items[3].ActorWorkerID != other || page.Items[3].ActorID == "" {
		t.Fatal(page)
	}
	rows, err := a.store.DB().Query(`SELECT payload_json FROM events WHERE event_type='worker.pause_changed'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var body string
		if err = rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if json.Unmarshal([]byte(body), &payload) != nil || len(payload) != 2 || payload["worker_id"] != w {
			t.Fatal("pause event leaked fields", body)
		}
		if _, ok := payload["paused"].(bool); !ok {
			t.Fatal(payload)
		}
		count++
	}
	if err = rows.Err(); err != nil || count != 4 || a.lookups != 1 {
		t.Fatal("events/provider work", count, err, a.lookups)
	}
}

func TestWorkerPauseValidationAuthorizationAndCursorBinding(t *testing.T) {
	a, p, token, w, other, _, _ := primaryFixture(t)
	path := pausePath(p, w)
	before := pauseCounts(t, a)
	zero := a.call("PUT", path, token, "stale-zero", pauseRequest(1, true, ""))
	primaryError(t, zero, 409, "worker_pause_revision_conflict")
	if !strings.Contains(zero.Body.String(), `"current_revision":0`) {
		t.Fatal(zero.Body.String())
	}
	invalid := []string{`{}`, `{"expected_revision":0,"paused":true}`, `{"expected_revision":0,"reason":""}`, `{"paused":true,"reason":""}`, `{"expected_revision":null,"paused":true,"reason":""}`, `{"expected_revision":0,"paused":null,"reason":""}`, `{"expected_revision":0,"paused":true,"reason":null}`, `{"expected_revision":-1,"paused":true,"reason":""}`, `{"expected_revision":9223372036854775807,"paused":true,"reason":""}`, `{"expected_revision":0.0,"paused":true,"reason":""}`, `{"expected_revision":0,"paused":false,"reason":"Not cleared"}`, `{"expected_revision":0,"paused":true,"reason":"","extra":true}`, `{"expected_revision":0,"Paused":true,"reason":""}`, `{"expected_revision":0,"paused":true,"reason":"","reason":""}`}
	for i, raw := range invalid {
		r := a.call("PUT", path, token, fmt.Sprint("invalid", i), json.RawMessage(raw))
		progressOK(t, r, 400)
	}
	for i, reason := range []string{"\x00", "\r", "\x7f", "\u0085", strings.Repeat("a", 1025), strings.Repeat("雪", 342)} {
		progressOK(t, a.call("PUT", path, token, fmt.Sprint("invalid-text", i), pauseRequest(0, true, reason)), 400)
	}
	if !reflect.DeepEqual(before, pauseCounts(t, a)) {
		t.Fatal("invalid mutation changed state")
	}
	primaryError(t, a.call("GET", pausePath(p, "worker_missing"), token, "", nil), 404, "worker_not_found")
	primaryError(t, a.call("PUT", pausePath(p, "worker_missing"), token, "missing", pauseRequest(0, true, "")), 404, "worker_not_found")
	readonly := a.grant(p, "pause-readonly", "read")
	primaryError(t, a.call("PUT", path, readonly, "readonly", pauseRequest(0, true, "")), 403, "forbidden")
	progressOK(t, a.call("GET", path, readonly, "", nil), 200)
	p2 := a.createProject("pause-other", "synthetic/pause-other")
	foreign := a.grant(p2, "pause-foreign", "read", "write")
	fw := a.createWorker(p2, "Builder")
	primaryError(t, a.call("GET", path, foreign, "", nil), 403, "forbidden")
	primaryError(t, a.call("PUT", path, foreign, "cross", pauseRequest(0, true, "")), 403, "forbidden")
	primaryError(t, a.call("GET", pausePath(p, fw), token, "", nil), 404, "worker_not_found")
	// Default paging is one page; explicit continuation is revision based even
	// when a new change arrives after the first page.
	for i := int64(0); i < 21; i++ {
		progressOK(t, a.callWorker("PUT", path, token, other, fmt.Sprint("revision", i), pauseRequest(i, true, fmt.Sprint("Reason ", i))), 200)
	}
	response := a.call("GET", path+"/history", token, "", nil)
	progressOK(t, response, 200)
	var page pausePage
	decodeResponse(t, response, &page)
	if len(page.Items) != 20 || page.Items[0].Revision != 21 || page.Items[19].Revision != 2 || !page.HasMore || page.Cursor == "" {
		t.Fatal(page)
	}
	progressOK(t, a.call("PUT", path, token, "newer", pauseRequest(21, false, "")), 200)
	cursor := "?cursor=" + url.QueryEscape(page.Cursor)
	response = a.call("GET", path+"/history"+cursor, token, "", nil)
	progressOK(t, response, 200)
	var rest pausePage
	decodeResponse(t, response, &rest)
	if len(rest.Items) != 1 || rest.Items[0].Revision != 1 || rest.HasMore || rest.Items[0].ActorWorkerID != other {
		t.Fatal(rest)
	}
	for _, test := range []struct{ route, token string }{{pausePath(p, other) + "/history" + cursor, token}, {pausePath(p2, fw) + "/history" + cursor, foreign}, {path + "/history" + cursor, a.admin}, {primaryPath(p, w) + "/history" + cursor, token}, {path + "/history?limit=101", token}, {path + "/history?limit=0", token}, {path + "/history?limit=1&limit=2", token}, {path + "/history?cursor=%zz", token}, {path + "?limit=1", token}} {
		progressOK(t, a.call("GET", test.route, test.token, "", nil), 400)
	}
	// The maximum valid reason is accepted literally, even when JSON escaping
	// makes the current response larger than the primary focus response budget.
	reason := strings.Repeat("<", 1024)
	progressOK(t, a.call("PUT", path, token, "maximum-text", pauseRequest(22, true, reason)), 200)
	if got := pauseRead(t, a, path, token); got.Reason != reason || got.Revision != 23 {
		t.Fatal("maximum reason was truncated")
	}
	sum := sha256.Sum256([]byte(token))
	var credential string
	if err := a.store.DB().QueryRow(`SELECT id FROM credentials WHERE token_sha256=?`, fmt.Sprintf("%x", sum)).Scan(&credential); err != nil {
		t.Fatal(err)
	}
	progressOK(t, a.call("DELETE", "/api/v1/projects/"+p+"/credentials/"+credential, a.admin, "revoke", nil), 200)
	primaryError(t, a.callWorker("PUT", path, token, other, "revision0", pauseRequest(0, true, "Reason 0")), 401, "unauthorized")
}

func TestWorkerPauseRacesAtomicRollbackAndRevisionBounds(t *testing.T) {
	a, p, token, w, _, _, _ := primaryFixture(t)
	path := pausePath(p, w)
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			responses <- a.call("PUT", path, token, fmt.Sprint("race", i), pauseRequest(0, true, fmt.Sprint("Reason", i)))
		}(i)
	}
	close(start)
	wg.Wait()
	close(responses)
	successes, conflicts := 0, 0
	for r := range responses {
		if r.Code == 200 {
			successes++
		} else {
			primaryError(t, r, 409, "worker_pause_revision_conflict")
			conflicts++
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatal(successes, conflicts)
	}
	selected := pauseRead(t, a, path, token)
	before := pauseCounts(t, a)
	if _, err := a.store.DB().Exec(`CREATE TRIGGER fail_pause BEFORE INSERT ON events WHEN NEW.event_type='worker.pause_changed' BEGIN SELECT RAISE(ABORT,'owned fixture failure');END`); err != nil {
		t.Fatal(err)
	}
	failed := a.call("PUT", path, token, "fault-key", pauseRequest(1, false, ""))
	if failed.Code < 500 {
		t.Fatal(failed.Code)
	}
	if !reflect.DeepEqual(before, pauseCounts(t, a)) || pauseRead(t, a, path, token) != selected {
		t.Fatal("event fault left staged pause/history/receipt")
	}
	if _, err := a.store.DB().Exec(`DROP TRIGGER fail_pause`); err != nil {
		t.Fatal(err)
	}
	progressOK(t, a.call("PUT", path, token, "fault-key", pauseRequest(1, false, "")), 200)
	if _, err := a.store.DB().Exec(`UPDATE worker_pause_state SET revision=? WHERE project_id=? AND worker_id=?`, int64(math.MaxInt64-1), p, w); err != nil {
		t.Fatal(err)
	}
	original := a.call("PUT", path, token, "last-revision", pauseRequest(math.MaxInt64-1, true, "Last revision"))
	progressOK(t, original, 200)
	if value := pauseRead(t, a, path, token); value.Revision != math.MaxInt64 {
		t.Fatal(value)
	}
	before = pauseCounts(t, a)
	primaryError(t, a.call("PUT", path, token, "overflow", pauseRequest(math.MaxInt64, true, "Last revision")), 400, "invalid_revision")
	replay := a.call("PUT", path, token, "last-revision", pauseRequest(math.MaxInt64-1, true, "Last revision"))
	progressOK(t, replay, 200)
	if replay.Body.String() != original.Body.String() || !reflect.DeepEqual(before, pauseCounts(t, a)) {
		t.Fatal("overflow/replay altered durable state")
	}
}

func TestWorkerPauseJobsFourMigrationAndRestart(t *testing.T) {
	a, p, token, w, _, j1, _ := primaryFixture(t)
	path := pausePath(p, w)
	progressOK(t, a.call("PUT", primaryPath(p, w), token, "retained-focus", primaryRequest(0, j1)), 200)
	if _, err := a.store.DB().Exec(`DROP INDEX IF EXISTS jobs_project_worker_status_order; DROP TABLE IF EXISTS job_blockers; DROP TABLE job_progress_history; DROP TABLE job_progress; DROP TABLE job_summary_history; DROP TABLE job_summaries; DROP TABLE note_revisions; DROP TABLE notes; DROP TABLE worker_pause_history;DROP TABLE worker_pause_state;UPDATE metadata SET value='4' WHERE key='schema:jobs'`); err != nil {
		t.Fatal(err)
	}
	stable := primaryCounts(t, a)
	focus := a.call("GET", primaryPath(p, w), token, "", nil).Body.String()
	var dbfile string
	if err := a.store.DB().QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&dbfile); err != nil {
		t.Fatal(err)
	}
	reopen := func() {
		if err := a.store.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := core.Open(t.Context(), filepath.Dir(dbfile))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		if err = jobs.EnsureSchema(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		a.store = s
		a.mux = server.New(s)
		jobs.Register(a.mux, s)
	}
	reopen()
	if !reflect.DeepEqual(stable, primaryCounts(t, a)) || a.call("GET", primaryPath(p, w), token, "", nil).Body.String() != focus {
		t.Fatal("migration changed existing focus/jobs/receipt/event")
	}
	if value := pauseRead(t, a, path, token); value != (pauseValue{WorkerID: w}) {
		t.Fatal("migration synthesized pause", value)
	}
	original := a.call("PUT", path, token, "restart-pause", pauseRequest(0, true, "Retained pause"))
	progressOK(t, original, 200)
	expected := pauseRead(t, a, path, token)
	history := a.call("GET", path+"/history", token, "", nil).Body.String()
	before := pauseCounts(t, a)
	reopen()
	if pauseRead(t, a, path, token) != expected || a.call("GET", path+"/history", token, "", nil).Body.String() != history {
		t.Fatal("restart changed pause")
	}
	replay := a.call("PUT", path, token, "restart-pause", pauseRequest(0, true, "Retained pause"))
	progressOK(t, replay, 200)
	if replay.Body.String() != original.Body.String() || !reflect.DeepEqual(before, pauseCounts(t, a)) {
		t.Fatal("restart replay changed effects")
	}
}

func TestWorkerPauseInitialAuthorizationBoundsReaderAdmission(t *testing.T) {
	a, p, token, w, other, _, _ := primaryFixture(t)
	a.store.DB().SetMaxOpenConns(1)
	conn, err := a.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	path, key := pausePath(p, w), "pause-reader-budget"
	body := pauseRequest(0, true, "Synthetic reader capacity test")
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "PUT", path, bytes.NewReader(encoded))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-FC-Instance", a.store.InstanceID())
	req.Header.Set("X-FC-Worker", other)
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Content-Type", "application/json")
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		out := httptest.NewRecorder()
		a.mux.ServeHTTP(out, req)
		reply <- out
	}()
	select {
	case got := <-reply:
		primaryError(t, got, 503, "overloaded")
	case <-time.After(5 * time.Second):
		cancel()
		conn.Close()
		t.Fatal("pause authorization did not stop waiting for reader admission")
	}

	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	progressOK(t, a.callWorker("PUT", path, token, other, key, body), 200)
}

func TestRetiredWorkerFocusAndPauseRemainReadableButRejectWrites(t *testing.T) {
	a, p, token, w, _, j1, j2 := primaryFixture(t)
	focus, pause := primaryPath(p, w), pausePath(p, w)
	progressOK(t, a.call("PUT", focus, token, "focus-before-retirement", primaryRequest(0, j1)), 200)
	progressOK(t, a.call("PUT", pause, token, "pause-before-retirement", pauseRequest(0, true, "maintenance")), 200)
	reads := []string{focus, focus + "/history", pause, pause + "/history"}
	beforeReads := make(map[string]string)
	for _, path := range reads {
		r := a.call("GET", path, token, "", nil)
		progressOK(t, r, 200)
		beforeReads[path] = r.Body.String()
	}
	if _, err := a.store.DB().ExecContext(t.Context(), `INSERT INTO worker_retirements(project_id,worker_id,retired_at,actor_id) VALUES(?,?,'2026-12-05T00:00:00Z','fixture-actor')`, p, w); err != nil {
		t.Fatal(err)
	}
	before := pauseCounts(t, a)
	primaryError(t, a.call("PUT", focus, token, "new-focus-after-retirement", primaryRequest(1, j2)), 409, "worker_retired")
	primaryError(t, a.call("PUT", pause, token, "new-pause-after-retirement", pauseRequest(1, false, "")), 409, "worker_retired")
	for _, path := range reads {
		r := a.call("GET", path, token, "", nil)
		progressOK(t, r, 200)
		if r.Body.String() != beforeReads[path] {
			t.Errorf("%s changed on retirement: %s", path, r.Body.String())
		}
	}
	if after := pauseCounts(t, a); !reflect.DeepEqual(before, after) {
		t.Fatalf("refused writes changed durable counts: before=%v after=%v", before, after)
	}
}

type pauseBodyGate struct {
	body             *bytes.Reader
	started, release chan struct{}
	first            sync.Once
}

func (g *pauseBodyGate) Read(p []byte) (int, error) {
	g.first.Do(func() {
		close(g.started)
		<-g.release
	})
	return g.body.Read(p)
}

func TestWorkerPauseRechecksCredentialAfterBodyAdmission(t *testing.T) {
	for _, mode := range []string{"retired", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			a := setupAPI(t)
			if err := inbox.EnsureSchema(t.Context(), a.store); err != nil {
				t.Fatal(err)
			}
			project := a.createProject("pause-credential", "synthetic/pause-credential")
			actor := a.createWorker(project, "Actor")
			target := a.createWorker(project, "Target")
			token := a.grant(project, "synthetic-pause-writer", "read", "write")
			hash := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
			if _, err := a.store.DB().ExecContext(t.Context(), `INSERT INTO connector_credentials(credential_id,project_id,worker_id)
				SELECT id,?,? FROM credentials WHERE token_sha256=?`, project, actor, hash); err != nil {
				t.Fatal(err)
			}

			const key = "pause-before-credential-change"
			path := pausePath(project, target)
			payload := pauseRequest(0, true, "Synthetic pause")
			first := a.callWorker("PUT", path, token, actor, key, payload)
			progressOK(t, first, 200)
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			gate := &pauseBodyGate{body: bytes.NewReader(body), started: make(chan struct{}), release: make(chan struct{})}
			var release sync.Once
			unblock := func() { release.Do(func() { close(gate.release) }) }
			retryCtx, cancelRetry := context.WithCancel(t.Context())
			retry := httptest.NewRequestWithContext(retryCtx, "PUT", path, gate)
			retry.Header.Set("Authorization", "Bearer "+token)
			retry.Header.Set("X-FC-Worker", actor)
			retry.Header.Set("X-FC-Instance", a.store.InstanceID())
			retry.Header.Set("Idempotency-Key", key)
			retry.Header.Set("Content-Type", "application/json")
			reply := make(chan *httptest.ResponseRecorder, 1)
			done := make(chan struct{})
			defer func() {
				cancelRetry()
				unblock()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("pause retry handler did not exit after cancellation and body release")
				}
			}()
			go func() {
				defer close(done)
				out := httptest.NewRecorder()
				a.mux.ServeHTTP(out, retry)
				reply <- out
			}()
			select {
			case <-gate.started:
			case out := <-reply:
				t.Fatalf("retry returned before body: %d %s", out.Code, out.Body)
			case <-time.After(5 * time.Second):
				t.Fatal("retry never reached body after authorization")
			}

			if mode == "retired" {
				retire := "/api/v1/projects/" + project + "/workers/" + actor + "/retire"
				progressOK(t, a.callWorker("POST", retire, token, actor, "retire-pause-actor", map[string]any{}), 200)
			} else if _, err := a.store.DB().ExecContext(t.Context(), "UPDATE credentials SET revoked=1 WHERE token_sha256=?", hash); err != nil {
				t.Fatal(err)
			}
			before := pauseCounts(t, a)
			unblock()
			select {
			case out := <-reply:
				if mode == "retired" {
					progressOK(t, out, 200)
					if out.Body.String() != first.Body.String() {
						t.Fatal("receipt differs after retirement during request")
					}
				} else {
					primaryError(t, out, 401, "unauthorized")
					primaryError(t, a.callWorker("PUT", path, token, actor, key, payload), 401, "unauthorized")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("pause retry did not finish")
			}
			if got := pauseCounts(t, a); !reflect.DeepEqual(got, before) {
				t.Fatalf("retry changed durable rows: before=%v after=%v", before, got)
			}
		})
	}
}
