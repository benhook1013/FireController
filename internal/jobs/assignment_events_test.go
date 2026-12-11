package jobs_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
)

func assignmentEvents(t *testing.T, a *testAPI) []core.Event {
	t.Helper()
	rows, err := a.store.DB().Query(`SELECT sequence,event_type,resource_id,revision,payload_json FROM events WHERE event_type IN ('job.assigned','job.unassigned') ORDER BY sequence`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var events []core.Event
	for rows.Next() {
		var e core.Event
		var payload string
		if err := rows.Scan(&e.Sequence, &e.Type, &e.ResourceID, &e.Revision, &payload); err != nil {
			t.Fatal(err)
		}
		e.Payload = json.RawMessage(payload)
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}

func TestAssignmentEventsOnlyNotifyOtherAffectedWorkers(t *testing.T) {
	a, project, token, first, path := progressFixture(t)
	second, acting := a.createWorker(project, "second"), a.createWorker(project, "dispatcher")
	edit := func(actor, key string, revision int, fields map[string]any) {
		t.Helper()
		fields["expected_revision"] = revision
		noteOK(t, a.callWorker("PATCH", path, token, actor, key, fields), 200)
	}
	edit(first, "self-assign", 1, map[string]any{"worker_id": first})
	if len(assignmentEvents(t, a)) != 0 {
		t.Fatal("self assignment notified the acting worker")
	}
	edit(first, "handoff", 2, map[string]any{"worker_id": second})
	current := a.callWorker("GET", path, token, second, "", nil)
	noteOK(t, current, 200)
	beforeReplay := assignmentEvents(t, a)
	edit(first, "handoff", 2, map[string]any{"worker_id": second}) // exact replay
	after := a.callWorker("GET", path, token, second, "", nil)
	noteOK(t, after, 200)
	afterReplay := assignmentEvents(t, a)
	if current.Body.String() != after.Body.String() || len(beforeReplay) != 1 ||
		len(afterReplay) != 1 || beforeReplay[0].Sequence != afterReplay[0].Sequence {
		t.Fatal("exact handoff replay changed current state or assignment event")
	}
	edit(second, "routine", 3, map[string]any{"status": "blocked", "progress": map[string]any{"summary": "PRIVATE_PROGRESS"}})
	events := assignmentEvents(t, a)
	if len(events) != 1 || events[0].Type != "job.assigned" || events[0].Revision != 3 {
		t.Fatal("handoff, replay or routine edits produced wrong attention events", events)
	}
	edit(acting, "transfer-both", 4, map[string]any{"worker_id": first})
	// An administrator without a bound acting worker has no sender metadata.
	noteOK(t, a.call("PATCH", path, a.admin, "admin-unassign", map[string]any{"expected_revision": 5, "worker_id": ""}), 200)
	events = assignmentEvents(t, a)
	wantKinds := []string{"job.assigned", "job.unassigned", "job.assigned", "job.unassigned"}
	wantRecipients := []string{second, second, first, first}
	wantSenders := []string{first, acting, acting, ""}
	if len(events) != len(wantKinds) {
		t.Fatal("ownership changes lost affected workers", events)
	}
	for i, event := range events {
		var payload map[string]string
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		wantKeys := 2
		if wantSenders[i] == "" {
			wantKeys = 1
		}
		if event.Type != wantKinds[i] || event.ResourceID != strings.TrimPrefix(path, "/api/v1/projects/"+project+"/jobs/") || payload["recipient_worker_id"] != wantRecipients[i] || payload["sender_worker_id"] != wantSenders[i] || len(payload) != wantKeys {
			t.Fatal("assignment payload has wrong ownership or private fields", event, payload)
		}
	}
	create := map[string]any{"title": "PRIVATE_TITLE", "brief": "PRIVATE_BRIEF", "worker_id": second}
	creatorToken := a.grant(project, core.NewID("fixture"), "read", "write")
	created := a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", creatorToken, first, "create-assigned", create)
	noteOK(t, created, 201)
	var createdJob receipt
	decodeResponse(t, created, &createdJob)
	noteOK(t, a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", creatorToken, first, "create-assigned", create), 201)
	create["worker_id"] = first
	noteOK(t, a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", token, first, "create-self", create), 201)
	events = assignmentEvents(t, a)
	if len(events) != 5 || events[4].Type != "job.assigned" || events[4].Revision != 1 || strings.Contains(string(events[4].Payload), "PRIVATE") {
		t.Fatal("job creation attention was missing, duplicated or leaked text", events)
	}

	var createdPayload map[string]string
	if err := json.Unmarshal(events[4].Payload, &createdPayload); err != nil {
		t.Fatal(err)
	}
	if createdJob.ID == "" || events[4].ResourceID != createdJob.ID ||
		len(createdPayload) != 2 || createdPayload["recipient_worker_id"] != second || createdPayload["sender_worker_id"] != first {
		t.Fatal("created assignment event targeted the wrong job or worker", createdJob, events[4], createdPayload)
	}

	// Keep one job's creation and handoff attributable to two separately
	// granted principals, independent of their selected worker identities.
	creatorPrincipal := assignmentActorScope(t, a, project, creatorToken, first).PrincipalID
	workerPrincipal := assignmentActorScope(t, a, project, token, acting).PrincipalID
	if creatorPrincipal == "" || workerPrincipal == "" || creatorPrincipal == workerPrincipal {
		t.Fatal("creation and handoff did not use distinct authenticated principals")
	}
	createdPath := "/api/v1/projects/" + project + "/jobs/" + createdJob.ID
	handoff := map[string]any{"expected_revision": createdJob.Revision, "worker_id": first}
	noteOK(t, a.callWorker("PATCH", createdPath, token, acting, "handoff-created-job", handoff), 200)
	noteOK(t, a.callWorker("PATCH", createdPath, token, acting, "handoff-created-job", handoff), 200)
	var createActor, handoffActor string
	if err := a.store.DB().QueryRow(`SELECT c.actor_id,h.actor_id FROM job_history c JOIN job_history h USING(project_id,job_id)
 WHERE c.project_id=? AND c.job_id=? AND c.revision=1 AND h.revision=2`, project, createdJob.ID).
		Scan(&createActor, &handoffActor); err != nil || createActor != creatorPrincipal || handoffActor != workerPrincipal {
		t.Fatalf("job history did not retain distinct creation and handoff principals: %v", err)
	}

	rows, err := a.store.DB().Query(`SELECT job_id,revision,actor_principal_id,actor_worker_id,previous_worker_id,next_worker_id
 FROM job_assignment_provenance WHERE project_id=? ORDER BY rowid`, project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	nullText := func(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
	administrator := assignmentActorScope(t, a, project, a.admin, "").PrincipalID
	for _, want := range []struct {
		job                        string
		revision                   int64
		principal, actor, from, to string
	}{
		{events[0].ResourceID, 3, workerPrincipal, first, first, second},
		{events[1].ResourceID, 5, workerPrincipal, acting, second, first},
		{events[3].ResourceID, 6, administrator, "", first, ""},
		{events[4].ResourceID, 1, creatorPrincipal, first, "", second},
		{createdJob.ID, 2, workerPrincipal, acting, second, first},
	} {
		var jobID, principal string
		var revision int64
		var actor, from, to sql.NullString
		if !rows.Next() {
			t.Fatal("missing assignment provenance", want.revision)
		}
		if err := rows.Scan(&jobID, &revision, &principal, &actor, &from, &to); err != nil {
			t.Fatal(err)
		}
		if jobID != want.job || revision != want.revision || principal != want.principal ||
			actor != nullText(want.actor) || from != nullText(want.from) || to != nullText(want.to) {
			t.Fatalf("ownership witness did not retain the exact admitted transition at %d", want.revision)
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("unchanged ownership, retries or self-only notices created surplus proof: %v", rows.Err())
	}

	edit(second, "claim-open-job", 6, map[string]any{"worker_id": second})
	beforeTakeover := len(assignmentEvents(t, a))
	edit(first, "take-over", 7, map[string]any{"worker_id": first})
	takeover := assignmentEvents(t, a)[beforeTakeover:]
	if len(takeover) != 1 || takeover[0].Type != "job.unassigned" || takeover[0].Revision != 8 ||
		takeover[0].ResourceID != strings.TrimPrefix(path, "/api/v1/projects/"+project+"/jobs/") {
		t.Fatalf("takeover must notify only the former owner: %+v", takeover)
	}
	var takeoverPayload map[string]string
	if err := json.Unmarshal(takeover[0].Payload, &takeoverPayload); err != nil ||
		len(takeoverPayload) != 2 || takeoverPayload["recipient_worker_id"] != second || takeoverPayload["sender_worker_id"] != first {
		t.Fatalf("takeover event has incorrect ownership: %+v %v", takeover[0], err)
	}

	// The backup validator must accept ordinary two-notice transfers,
	// one-notice self-handoffs, and transitions with no external recipients.
	scope := assignmentActorScope(t, a, project, token, acting)
	if err := a.store.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		boundary, err := core.ReadAssignmentEventBoundary(ctx, tx)
		if err != nil {
			return err
		}
		if !boundary.Installed {
			t.Fatal("native assignment witness not installed")
		}
		return boundary.ValidatePostCutoverAssignmentEvents(ctx, tx)
	}); err != nil {
		t.Fatal("valid assignment history failed backup validation:", err)
	}
}

func TestAssignmentProofPreservesOpaqueRetainedOwnersAndActors(t *testing.T) {
	a, project, token, _, path := progressFixture(t)
	ctx := t.Context()
	const owner = "previous "
	const actor = "worker\tlegacy"
	for id, name := range map[string]string{owner: "Retained owner", actor: "Retained dispatcher"} {
		if _, err := a.store.DB().ExecContext(ctx, "INSERT INTO workers(project_id,id,name) VALUES(?,?,?)", project, id, name); err != nil {
			t.Fatal(err)
		}
	}
	// Seed a trusted predecessor job under its retained owner, then hand it off
	// through the ordinary authenticated route.
	id := path[strings.LastIndex(path, "/")+1:]
	if _, err := a.store.DB().ExecContext(ctx, `UPDATE jobs SET worker_id=? WHERE project_id=? AND id=?;
	 UPDATE job_history SET state_json=json_set(state_json,'$.worker_id',?) WHERE project_id=? AND job_id=? AND revision=1`,
		owner, project, id, owner, project, id); err != nil {
		t.Fatal(err)
	}
	recipient := a.createWorker(project, "Successor")
	noteOK(t, a.callWorker("PATCH", path, token, actor, "opaque-transfer", map[string]any{"expected_revision": 1, "worker_id": recipient}), 200)
	boundary, err := core.ReadAssignmentEventBoundary(ctx, a.store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := boundary.ValidatePostCutoverAssignmentEvents(ctx, a.store.DB()); err != nil {
		t.Fatal("snapshot proof refused an ordinary retained transfer:", err)
	}
	events := assignmentEvents(t, a)
	if len(events) != 2 || !strings.Contains(string(events[0].Payload), "previous ") ||
		!strings.Contains(string(events[1].Payload), `worker\tlegacy`) {
		t.Fatal("durable transfer lost exact old-owner or actor identity", events)
	}
}

func TestAssignmentTransferKeepsWitnessWhenOptionalSenderWouldNotFit(t *testing.T) {
	a, project, token, actor, path := progressFixture(t)
	ctx := t.Context()
	owner := strings.Repeat("w", 4062)
	if _, err := a.store.DB().ExecContext(ctx, "INSERT INTO workers(project_id,id,name) VALUES(?,?,?)", project, owner, "Retained owner"); err != nil {
		t.Fatal(err)
	}
	id := path[strings.LastIndex(path, "/")+1:]
	if _, err := a.store.DB().ExecContext(ctx, `UPDATE jobs SET worker_id=? WHERE project_id=? AND id=?;
	 UPDATE job_history SET state_json=json_set(state_json,'$.worker_id',?) WHERE project_id=? AND job_id=? AND revision=1`,
		owner, project, id, owner, project, id); err != nil {
		t.Fatal(err)
	}
	next := a.createWorker(project, "Successor")
	eventsPath := "/api/v1/projects/" + project + "/message-events"
	r := httptest.NewRequest(http.MethodGet, eventsPath, nil).WithContext(ctx)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-FC-Worker", next)
	scope, err := a.store.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	var cursor string
	if err := a.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		cursor, err = a.store.MessageEventCursor(ctx, tx, scope)
		return err
	}); err != nil || cursor == "" {
		t.Fatal("could not read successor cursor:", err)
	}
	noteOK(t, a.callWorker("PATCH", path, token, actor, "wide-owner-transfer", map[string]any{"expected_revision": 1, "worker_id": next}), 200)
	var witnessed string
	var omitted bool
	if err := a.store.DB().QueryRowContext(ctx, `SELECT actor_worker_id,sender_omitted FROM job_assignment_provenance
	 WHERE project_id=? AND job_id=? AND revision=2`, project, id).Scan(&witnessed, &omitted); err != nil || witnessed != actor || !omitted {
		t.Fatal("bounded transfer lost its exact durable actor", err)
	}
	events := assignmentEvents(t, a)
	if len(events) != 2 {
		t.Fatal("transfer did not notify both affected workers", len(events))
	}
	for i, recipient := range []string{owner, next} {
		var payload map[string]string
		if err := json.Unmarshal(events[i].Payload, &payload); err != nil ||
			len(events[i].Payload) > core.MaxEventPayloadBytes || len(payload) != 1 || payload["recipient_worker_id"] != recipient {
			t.Fatal("expected recipient-only bounded notices", i, err)
		}
	}
	boundary, err := core.ReadAssignmentEventBoundary(ctx, a.store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := boundary.ValidatePostCutoverAssignmentEvents(ctx, a.store.DB()); err != nil {
		t.Fatal("snapshot proof did not recognize canonical joint omission:", err)
	}
	response := a.callWorker(http.MethodGet, eventsPath+"?include_assignments=true&cursor="+url.QueryEscape(cursor), token, next, "", nil)
	noteOK(t, response, http.StatusOK)
	var page core.EventPage
	decodeResponse(t, response, &page)
	if len(page.Items) != 1 || page.Items[0].Type != "job.assigned" || strings.Contains(string(page.Items[0].Payload), "sender_worker_id") {
		t.Fatal("successor replay changed the bounded omission", page)
	}
}

func TestAssignmentEventFailureRollsBackJobHistoryAndReceipt(t *testing.T) {
	a, project, token, worker, path := progressFixture(t)
	other := a.createWorker(project, "dispatcher")
	if _, err := a.store.DB().Exec(`CREATE TRIGGER fail_assignment BEFORE INSERT ON events WHEN NEW.event_type='job.assigned' BEGIN SELECT RAISE(ABORT,'synthetic assignment failure'); END`); err != nil {
		t.Fatal(err)
	}
	before := contextState(t, a, "job_assignment_provenance")
	assign := map[string]any{"expected_revision": 1, "worker_id": worker}
	create := map[string]any{"title": "Atomic", "worker_id": worker}
	failed := a.callWorker("PATCH", path, token, other, "atomic-assign", assign)
	if failed.Code != 500 || readWorking(t, a, path, token).WorkerID != "" {
		t.Fatal("assignment failure committed ownership", failed.Code)
	}
	for table, count := range before {
		if contextState(t, a, "job_assignment_provenance")[table] != count {
			t.Fatal("assignment failure committed partial state", table)
		}
	}
	failed = a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", token, other, "atomic-create", create)
	if failed.Code != 500 || len(assignmentEvents(t, a)) != 0 {
		t.Fatal("failed job create committed attention", failed.Code)
	}
	for table, count := range before {
		if contextState(t, a, "job_assignment_provenance")[table] != count {
			t.Fatal("job-create attention failure committed partial state", table)
		}
	}
	if _, err := a.store.DB().Exec(`DROP TRIGGER fail_assignment`); err != nil {
		t.Fatal(err)
	}
	noteOK(t, a.callWorker("PATCH", path, token, other, "atomic-assign", assign), 200)
	noteOK(t, a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", token, other, "atomic-create", create), 201)
	events := assignmentEvents(t, a)
	if len(events) != 2 || events[0].Revision != 2 || events[1].Revision != 1 || events[0].ResourceID == events[1].ResourceID {
		t.Fatal("same-key retries did not reach both assignment event inserts", events)
	}
}

func assignmentActorScope(t *testing.T, a *testAPI, project, token, worker string) core.Scope {
	t.Helper()
	r := httptest.NewRequest("PATCH", "/api/v1/projects/"+project+"/jobs/example", nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-FC-Instance", a.store.InstanceID())
	if worker != "" {
		r.Header.Set("X-FC-Worker", worker)
	}
	scope, err := a.store.Scope(r, "write")
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

// Use the predecessor's same Store.Mutate and AppendEvent interface, with its
// guarded ownership/history write and its assignment payload. There is no
// witness step because the predecessor binary never had one.
func predecessorAssignment(t *testing.T, a *testAPI, scope core.Scope, jobID, previous, next, key string, revision int64) error {
	t.Helper()
	_, err := a.store.Mutate(t.Context(), scope, core.Mutation{Operation: "jobs.edit", Target: jobID, Key: key, Request: next},
		func(ctx context.Context, tx *sql.Tx) (any, error) {
			result, err := tx.ExecContext(ctx, `UPDATE jobs SET worker_id=NULLIF(?,''),revision=revision+1
 WHERE project_id=? AND id=? AND revision=? AND COALESCE(worker_id,'')=?`, next, scope.ProjectID, jobID, revision, previous)
			if err != nil {
				return nil, err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("legacy ownership fixture failed CAS: rows=%d err=%v", n, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO job_history(project_id,job_id,revision,actor_id,state_json,created_at)
 SELECT project_id,job_id,revision+1,?,json_set(state_json,'$.worker_id',?,'$.revision',revision+1),created_at
 FROM job_history WHERE project_id=? AND job_id=? AND revision=?`, scope.PrincipalID, next, scope.ProjectID, jobID, revision); err != nil {
				return nil, err
			}
			if err := core.AppendEvent(ctx, tx, scope, "job.updated", jobID, revision+1, map[string]string{"worker_id": next}); err != nil {
				return nil, err
			}
			for _, change := range []struct{ kind, worker string }{{"job.unassigned", previous}, {"job.assigned", next}} {
				if change.worker == "" || change.worker == scope.WorkerID {
					continue
				}
				payload := struct {
					RecipientWorkerID string `json:"recipient_worker_id"`
					SenderWorkerID    string `json:"sender_worker_id,omitempty"`
				}{change.worker, scope.WorkerID}
				if err := core.AppendEvent(ctx, tx, scope, change.kind, jobID, revision+1, payload); err != nil {
					return nil, err
				}
			}
			return struct{}{}, nil
		})
	return err
}

func TestAssignmentEventCutoverFencesPredecessorWithoutRewritingHistory(t *testing.T) {
	a, project, token, owner, path := progressFixture(t)
	jobID := strings.TrimPrefix(path, "/api/v1/projects/"+project+"/jobs/")
	dispatcher := a.createWorker(project, "dispatcher")
	next := a.createWorker(project, "successor")
	actor := assignmentActorScope(t, a, project, token, dispatcher)
	recipient := assignmentActorScope(t, a, project, token, owner)
	var cursor string
	if err := a.store.Read(t.Context(), recipient, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		cursor, err = a.store.MessageEventCursor(ctx, tx, recipient)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Remove just the independently installed objects from this disposable
	// fixture. The canonical jobs v10 and core events layouts are unchanged.
	if _, err := a.store.DB().Exec(`DROP TRIGGER job_assignment_provenance_event;
 DROP TABLE job_assignment_provenance; DROP TABLE job_assignment_cutover;
 DELETE FROM metadata WHERE key='schema:job_assignment_provenance'`); err != nil {
		t.Fatal(err)
	}
	if err := predecessorAssignment(t, a, actor, jobID, "", owner, "predecessor-assign", 1); err != nil {
		t.Fatal(err)
	}
	noteOK(t, a.callWorker("PATCH", path, token, dispatcher, "pre-cutover-nonownership", map[string]any{
		"expected_revision": 2, "title": "Legacy title",
	}), 200)
	var allocated int64
	if err := a.store.DB().QueryRow(`SELECT seq FROM sqlite_sequence WHERE name='events'`).Scan(&allocated); err != nil {
		t.Fatal(err)
	}
	// Make MAX(retained) smaller than the allocator without changing the
	// earlier assignment event the reader retains.
	if _, err := a.store.DB().Exec(`DELETE FROM events WHERE sequence=? AND event_type='job.updated'`, allocated); err != nil {
		t.Fatal(err)
	}
	var retainedMax int64
	if err := a.store.DB().QueryRow(`SELECT MAX(sequence) FROM events`).Scan(&retainedMax); err != nil || retainedMax >= allocated {
		t.Fatalf("test did not separate retained and allocated sequences: %d >= %d, %v", retainedMax, allocated, err)
	}
	beforeUpgrade := contextState(t, a)
	if err := jobs.EnsureSchema(t.Context(), a.store); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeUpgrade, contextState(t, a)) {
		t.Fatal("cutover changed retained job history, events or receipts")
	}
	before := contextState(t, a, "job_assignment_provenance", "job_assignment_cutover", "sqlite_sequence")
	for _, statement := range []string{
		`UPDATE job_assignment_cutover SET legacy_through_sequence=0 WHERE singleton=1`,
		`DELETE FROM job_assignment_cutover WHERE singleton=1`,
		`INSERT OR REPLACE INTO job_assignment_cutover VALUES(1,0)`,
	} {
		if _, err := a.store.DB().Exec(statement); err == nil {
			t.Fatal("existing cutover did not reject a rewrite")
		}
	}
	if err := predecessorAssignment(t, a, actor, jobID, owner, next, "predecessor-after-cutover", 3); err == nil {
		t.Fatal("old ownership writer crossed the cutover without proof")
	}
	if !reflect.DeepEqual(before, contextState(t, a, "job_assignment_provenance", "job_assignment_cutover", "sqlite_sequence")) {
		t.Fatal("old writer's failed event left durable ownership, history, event, receipt or witness")
	}
	var cutoff, witnesses int64
	if err := a.store.DB().QueryRow(`SELECT legacy_through_sequence,(SELECT count(*) FROM job_assignment_provenance)
 FROM job_assignment_cutover WHERE singleton=1`).Scan(&cutoff, &witnesses); err != nil || cutoff != allocated || witnesses != 0 {
		t.Fatalf("incorrect cutover or fabricated legacy proof: cutoff=%d allocated=%d witnesses=%d err=%v", cutoff, allocated, witnesses, err)
	}
	page, err := a.store.MessageEvents(t.Context(), recipient, cursor, 10, 0, true)
	if err != nil || len(page.Items) != 1 || page.Items[0].Type != "job.assigned" || page.Items[0].Sequence > cutoff {
		t.Fatalf("earlier legacy assignment did not remain readable: %+v, %v", page, err)
	}
	noteOK(t, a.callWorker("PATCH", path, token, dispatcher, "post-cutover-nonownership", map[string]any{
		"expected_revision": 3, "title": "Still writable",
	}), 200)
	noteOK(t, a.callWorker("PATCH", path, token, dispatcher, "post-cutover-new-assignment", map[string]any{
		"expected_revision": 4, "worker_id": next,
	}), 200)
	if err := jobs.EnsureSchema(t.Context(), a.store); err != nil {
		t.Fatal(err)
	}
	if err := a.store.DB().QueryRow(`SELECT legacy_through_sequence,(SELECT count(*) FROM job_assignment_provenance)
 FROM job_assignment_cutover WHERE singleton=1`).Scan(&cutoff, &witnesses); err != nil || cutoff != allocated || witnesses != 1 {
		t.Fatalf("restart shifted the cutover or lost one dual-event witness: cutoff=%d allocated=%d witnesses=%d err=%v", cutoff, allocated, witnesses, err)
	}
}

func TestNativeJobAssignmentReplayReachesBothRecipients(t *testing.T) {
	a, project, token, first, jobPath := progressFixture(t)
	second := a.createWorker(project, "second recipient")
	eventsPath := "/api/v1/projects/" + project + "/message-events"
	cursor := func(worker string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, eventsPath, nil).WithContext(t.Context())
		r.SetPathValue("project_id", project)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-FC-Worker", worker)
		scope, err := a.store.Scope(r, "read")
		if err != nil {
			t.Fatal(err)
		}
		var value string
		if err := a.store.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			value, err = a.store.MessageEventCursor(ctx, tx, scope)
			return err
		}); err != nil || value == "" {
			t.Fatalf("could not read recipient event cursor: %v", err)
		}
		return value
	}
	wantEvent := func(worker, before, kind string, revision int64) {
		t.Helper()
		w := a.callWorker(http.MethodGet, eventsPath+"?include_assignments=true&cursor="+url.QueryEscape(before), token, worker, "", nil)
		noteOK(t, w, http.StatusOK)
		var page core.EventPage
		decodeResponse(t, w, &page)
		jobID := strings.TrimPrefix(jobPath, "/api/v1/projects/"+project+"/jobs/")
		if len(page.Items) != 1 || page.Items[0].Type != kind || page.Items[0].ResourceID != jobID || page.Items[0].Revision != revision {
			t.Fatalf("expected one %s at revision %d for recipient: %+v", kind, revision, page)
		}
		var payload map[string]string
		if err := json.Unmarshal(page.Items[0].Payload, &payload); err != nil || payload["recipient_worker_id"] != worker || len(payload) != 1 {
			t.Fatalf("unbound admin assignment introduced wrong recipient or sender: %v, %v", payload, err)
		}
	}
	before := cursor(first)
	noteOK(t, a.call(http.MethodPatch, jobPath, a.admin, "initial-admin-assignment", map[string]any{"expected_revision": 1, "worker_id": first}), http.StatusOK)
	wantEvent(first, before, "job.assigned", 2)
	prior, next := cursor(first), cursor(second)
	noteOK(t, a.call(http.MethodPatch, jobPath, a.admin, "admin-transfer", map[string]any{"expected_revision": 2, "worker_id": second}), http.StatusOK)
	wantEvent(first, prior, "job.unassigned", 3)
	wantEvent(second, next, "job.assigned", 3)
	before = cursor(second)
	third := a.createWorker(project, "third recipient")
	thirdBefore := cursor(third)
	noteOK(t, a.call(http.MethodPatch, jobPath, a.admin, "admin-third-assignment", map[string]any{"expected_revision": 3, "worker_id": third}), http.StatusOK)
	wantEvent(second, before, "job.unassigned", 4)
	wantEvent(third, thirdBefore, "job.assigned", 4)

	var late core.EventPage
	w := a.callWorker(http.MethodGet, eventsPath+"?include_assignments=true&cursor="+url.QueryEscape(next), token, second, "", nil)
	noteOK(t, w, http.StatusOK)
	decodeResponse(t, w, &late)
	if len(late.Items) != 2 || late.Items[0].Type != "job.assigned" || late.Items[0].Revision != 3 ||
		late.Items[1].Type != "job.unassigned" || late.Items[1].Revision != 4 ||
		late.Items[0].ResourceID != late.Items[1].ResourceID {
		t.Fatalf("late replay did not retain both transitions in order: %+v", late.Items)
	}

	// Simulate incomplete retained state only in this disposable fixture.
	// A good prefix must not skip or be hidden by a later incomplete record.
	if _, err := a.store.DB().ExecContext(t.Context(), `DELETE FROM job_assignment_provenance
		WHERE project_id=? AND job_id=? AND revision=4`, project, late.Items[1].ResourceID); err != nil {
		t.Fatal(err)
	}
	one := eventsPath + "?include_assignments=true&limit=1&cursor="
	w = a.callWorker(http.MethodGet, one+url.QueryEscape(next), token, second, "", nil)
	noteOK(t, w, http.StatusOK)
	var firstPage core.EventPage
	decodeResponse(t, w, &firstPage)
	if len(firstPage.Items) != 1 || firstPage.Items[0].Sequence != late.Items[0].Sequence || !firstPage.HasMore || firstPage.Cursor == "" {
		t.Fatalf("valid assignment prefix lost its continuation: %+v", firstPage)
	}
	w = a.callWorker(http.MethodGet, one+url.QueryEscape(firstPage.Cursor), token, second, "", nil)
	noteError(t, w, http.StatusInternalServerError, "storage_unavailable")
}

func TestNativeJobAssignmentRecoveryPreservesWitnessedTransfers(t *testing.T) {
	a, project, token, recipient, jobPath := progressFixture(t)
	other := a.createWorker(project, "other owner")
	dispatcher := a.createWorker(project, "dispatcher")
	actorScope := assignmentActorScope(t, a, project, token, dispatcher)
	if err := a.store.Read(t.Context(), actorScope, func(ctx context.Context, tx *sql.Tx) error {
		boundary, err := core.ReadAssignmentEventBoundary(ctx, tx)
		if err == nil && !boundary.Installed {
			t.Fatal("expected the native assignment witness boundary")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(t.Context(), a.store); err != nil {
		t.Fatal(err)
	}
	inbox.Register(a.mux, a.store)
	projectPath := "/api/v1/projects/" + project
	jobID := strings.TrimPrefix(jobPath, projectPath+"/jobs/")
	snapshot := func(prior string) string {
		t.Helper()
		path := projectPath + "/inbox/" + recipient + "/snapshot"
		if prior != "" {
			path += "?assignment_after=" + url.QueryEscape(prior)
		}
		w := a.callWorker(http.MethodGet, path, token, recipient, "", nil)
		noteOK(t, w, http.StatusOK)
		var body struct {
			EventCursor string `json:"event_cursor"`
		}
		decodeResponse(t, w, &body)
		if body.EventCursor == "" {
			t.Fatal("snapshot omitted cursor")
		}
		return body.EventCursor
	}
	replay := func(cursor string, status int) core.EventPage {
		t.Helper()
		path := projectPath + "/message-events?include_assignments=true&limit=1&cursor=" + url.QueryEscape(cursor)
		w := a.callWorker(http.MethodGet, path, token, recipient, "", nil)
		noteOK(t, w, status)
		var page core.EventPage
		if status == http.StatusOK {
			decodeResponse(t, w, &page)
		}
		return page
	}
	transfer := func(key string, revision int, next string) {
		t.Helper()
		w := a.callWorker(http.MethodPatch, jobPath, token, dispatcher, key, map[string]any{
			"expected_revision": revision, "worker_id": next,
		})
		noteOK(t, w, http.StatusOK)
	}
	check := func(page core.EventPage, kind string, revision int64, more bool) {
		t.Helper()
		if len(page.Items) != 1 || page.HasMore != more || page.Cursor == "" {
			t.Fatalf("unexpected native replay page: %+v", page)
		}
		item := page.Items[0]
		if item.Type != kind || item.ResourceID != jobID || item.Revision != revision ||
			item.ActorID != actorScope.PrincipalID {
			t.Fatalf("wrong witnessed transfer: %+v", item)
		}
		var payload map[string]string
		if err := json.Unmarshal(item.Payload, &payload); err != nil || len(payload) != 2 ||
			payload["recipient_worker_id"] != recipient || payload["sender_worker_id"] != dispatcher {
			t.Fatalf("wrong native sender/recipient projection: %v (%v)", payload, err)
		}
	}

	start := snapshot("")
	transfer("recovery-initial-owner", 1, recipient)
	if err := a.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return core.AppendInboxResync(ctx, tx, actorScope, recipient, 1)
	}); err != nil {
		t.Fatal(err)
	}
	transfer("recovery-transfer-away", 2, other)
	prefix := replay(start, http.StatusOK)
	check(prefix, "job.assigned", 2, true)
	replay(prefix.Cursor, http.StatusConflict)
	resumed := snapshot(prefix.Cursor)
	transfer("recovery-transfer-back", 3, recipient)
	first := replay(resumed, http.StatusOK)
	check(first, "job.unassigned", 3, true)
	second := replay(first.Cursor, http.StatusOK)
	check(second, "job.assigned", 4, false)
	if page := replay(second.Cursor, http.StatusOK); len(page.Items) != 0 {
		t.Fatalf("completed native recovery repeated a transition: %+v", page)
	}
}

func TestSecondAssignmentEventFailureRollsBackTransfer(t *testing.T) {
	a, project, token, first, path := progressFixture(t)
	second := a.createWorker(project, "second recipient")
	initial := map[string]any{"expected_revision": 1, "worker_id": first}
	noteOK(t, a.call(http.MethodPatch, path, a.admin, "seed-assignment-for-transfer", initial), http.StatusOK)
	id := strings.TrimPrefix(path, "/api/v1/projects/"+project+"/jobs/")
	focusPath := primaryPath(project, first)
	noteOK(t, a.callWorker(http.MethodPut, focusPath, token, first, "focus-before-transfer", primaryRequest(0, id)), http.StatusOK)
	wantFocus := primaryValue{WorkerID: first, Revision: 1, JobID: id}
	if got := primaryRead(t, a, focusPath, token); got != wantFocus {
		t.Fatalf("transfer did not start with the job selected as primary: %+v", got)
	}
	if _, err := a.store.DB().Exec(`CREATE TRIGGER fail_transfer_assignment BEFORE INSERT ON events WHEN NEW.event_type='job.assigned' BEGIN SELECT RAISE(ABORT,'synthetic second-event failure'); END`); err != nil {
		t.Fatal(err)
	}
	before := primaryCounts(t, a)
	witnessBefore := contextState(t, a, "job_assignment_provenance")["job_assignment_provenance"]
	transfer := map[string]any{"expected_revision": 2, "worker_id": second}
	failure := a.call(http.MethodPatch, path, a.admin, "transfer-after-failure", transfer)
	if failure.Code != http.StatusInternalServerError {
		t.Fatalf("second event failure did not fail transfer: %d", failure.Code)
	}
	var owner string
	var revision int
	if err := a.store.DB().QueryRow(`SELECT worker_id,revision FROM jobs WHERE project_id=? AND id=?`, project, id).Scan(&owner, &revision); err != nil || owner != first || revision != 2 {
		t.Fatalf("failed transfer changed job: %q at %d: %v", owner, revision, err)
	}
	if got := primaryRead(t, a, focusPath, token); got != wantFocus {
		t.Fatalf("failed transfer changed primary job or revision: %+v", got)
	}
	after := primaryCounts(t, a)
	if got := contextState(t, a, "job_assignment_provenance")["job_assignment_provenance"]; got != witnessBefore {
		t.Fatal("failed second insert committed a witness")
	}
	for table, count := range before {
		if after[table] != count {
			t.Fatalf("failed transfer left partial writes in %s", table)
		}
	}
	if _, err := a.store.DB().Exec(`DROP TRIGGER fail_transfer_assignment`); err != nil {
		t.Fatal(err)
	}
	noteOK(t, a.call(http.MethodPatch, path, a.admin, "transfer-after-failure", transfer), http.StatusOK)
	if got := primaryRead(t, a, focusPath, token); got != (primaryValue{WorkerID: first, Revision: 2}) {
		t.Fatalf("same-key transfer retry did not clear and advance the primary job exactly once: %+v", got)
	}
	events := assignmentEvents(t, a)
	if len(events) != 3 || events[1].Revision != 3 || events[1].Type != "job.unassigned" || events[2].Revision != 3 || events[2].Type != "job.assigned" {
		t.Fatalf("same-key transfer retry did not publish exactly one event pair: %+v", events)
	}
}
