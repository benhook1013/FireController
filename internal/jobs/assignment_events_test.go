package jobs_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func assignmentEvents(t *testing.T, a *testAPI) []core.Event {
	t.Helper()
	rows, err := a.store.DB().Query(`SELECT event_type,resource_id,revision,payload_json FROM events WHERE event_type IN ('job.assigned','job.unassigned') ORDER BY sequence`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var events []core.Event
	for rows.Next() {
		var e core.Event
		var payload string
		if err := rows.Scan(&e.Type, &e.ResourceID, &e.Revision, &payload); err != nil {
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
	edit(first, "handoff", 2, map[string]any{"worker_id": second}) // exact replay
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
	noteOK(t, a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", token, first, "create-assigned", create), 201)
	noteOK(t, a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", token, first, "create-assigned", create), 201)
	create["worker_id"] = first
	noteOK(t, a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", token, first, "create-self", create), 201)
	events = assignmentEvents(t, a)
	if len(events) != 5 || events[4].Type != "job.assigned" || events[4].Revision != 1 || strings.Contains(string(events[4].Payload), "PRIVATE") {
		t.Fatal("job creation attention was missing, duplicated or leaked text", events)
	}
}

func TestAssignmentEventFailureRollsBackJobHistoryAndReceipt(t *testing.T) {
	a, project, token, worker, path := progressFixture(t)
	other := a.createWorker(project, "dispatcher")
	if _, err := a.store.DB().Exec(`CREATE TRIGGER fail_assignment BEFORE INSERT ON events WHEN NEW.event_type='job.assigned' BEGIN SELECT RAISE(ABORT,'synthetic assignment failure'); END`); err != nil {
		t.Fatal(err)
	}
	before := contextState(t, a)
	assign := map[string]any{"expected_revision": 1, "worker_id": worker}
	create := map[string]any{"title": "Atomic", "worker_id": worker}
	failed := a.callWorker("PATCH", path, token, other, "atomic-assign", assign)
	if failed.Code != 500 || readWorking(t, a, path, token).WorkerID != "" {
		t.Fatal("assignment failure committed ownership", failed.Code)
	}
	for table, count := range before {
		if contextState(t, a)[table] != count {
			t.Fatal("assignment failure committed partial state", table)
		}
	}
	failed = a.callWorker("POST", "/api/v1/projects/"+project+"/jobs", token, other, "atomic-create", create)
	if failed.Code != 500 || len(assignmentEvents(t, a)) != 0 {
		t.Fatal("failed job create committed attention", failed.Code)
	}
	for table, count := range before {
		if contextState(t, a)[table] != count {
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

func readyEvents(t *testing.T, a *testAPI) []string {
	t.Helper()
	rows, err := a.store.DB().Query(`SELECT resource_id,revision,json_extract(payload_json,'$.recipient_worker_id') FROM events WHERE event_type='job.ready' ORDER BY sequence`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, recipient string
		var revision int
		if err := rows.Scan(&id, &revision, &recipient); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s@%d->%s", id, revision, recipient))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Only a job that is ready to start (active) tells its worker; assigning
// parked or blocked work does not, so wake helpers never start unplanned work.
func TestReadyEventsOnlyForActiveAssignedJobs(t *testing.T) {
	a, project, token, first, _ := progressFixture(t)
	second, third := a.createWorker(project, "second"), a.createWorker(project, "third")
	jobsPath := "/api/v1/projects/" + project + "/jobs"
	create := func(key string, fields map[string]any) string {
		t.Helper()
		r := a.callWorker("POST", jobsPath, token, first, key, fields)
		noteOK(t, r, 201)
		var created struct{ ID string }
		if err := json.Unmarshal(r.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	edit := func(actor, key, id string, revision int, fields map[string]any) {
		t.Helper()
		fields["expected_revision"] = revision
		noteOK(t, a.callWorker("PATCH", jobsPath+"/"+id, token, actor, key, fields), 200)
	}
	want := func(step string, expected ...string) {
		t.Helper()
		if got := readyEvents(t, a); !slices.Equal(got, expected) {
			t.Fatalf("%s: ready events %v, want %v", step, got, expected)
		}
	}

	parked := create("create-parked", map[string]any{"title": "Planned", "worker_id": second, "status": "parked"})
	want("parked assignment")
	edit(first, "progress", parked, 1, map[string]any{"progress": map[string]any{"summary": "still planning"}})
	want("progress edit")
	edit(first, "go", parked, 2, map[string]any{"status": "active"})
	go1 := parked + "@3->" + second
	want("parked to active", go1)
	edit(first, "again", parked, 3, map[string]any{"progress": map[string]any{"summary": "started"}})
	want("edit while active", go1)
	edit(second, "pause", parked, 4, map[string]any{"status": "parked"})
	edit(second, "resume", parked, 5, map[string]any{"status": "active"})
	want("worker resumes its own job", go1)
	edit(first, "handoff", parked, 6, map[string]any{"worker_id": third})
	go2 := parked + "@7->" + third
	want("handoff while active", go1, go2)

	active := create("create-active", map[string]any{"title": "Now", "worker_id": second})
	go3 := active + "@1->" + second
	want("created active", go1, go2, go3)
	create("create-self", map[string]any{"title": "Mine", "worker_id": first})
	want("created for the acting worker", go1, go2, go3)

	blocker := create("create-blocker", map[string]any{"title": "First"})
	dependent := create("create-dependent", map[string]any{"title": "Then", "status": "parked"})
	edit(first, "block", dependent, 1, map[string]any{"blocked_by": []string{blocker}, "worker_id": second, "status": "active"})
	want("assigned while blocked", go1, go2, go3)
	edit(first, "finish", blocker, 1, map[string]any{"status": "completed"})
	want("released by its last blocker", go1, go2, go3, dependent+"@3->"+second)
}
