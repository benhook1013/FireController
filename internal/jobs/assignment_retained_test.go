package jobs_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
)

func TestJobAssignmentRetainsExactOpaquePredecessorRecipients(t *testing.T) {
	a, project, token, _, _ := progressFixture(t)
	ctx := t.Context()
	worker128, worker129, worker300 := strings.Repeat("a", 128), strings.Repeat("b", 129), strings.Repeat("c", 300)
	for _, worker := range []string{worker128, worker129, worker300} {
		if _, err := a.store.DB().ExecContext(ctx, `INSERT INTO workers(project_id,id,name) VALUES(?,?,?)`, project, worker, "Retained "+worker[:1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := inbox.EnsureSchema(ctx, a.store); err != nil {
		t.Fatal(err)
	}
	inbox.Register(a.mux, a.store)
	root := "/api/v1/projects/" + project
	var snapshot struct {
		EventCursor string `json:"event_cursor"`
	}
	snapshotResponse := a.callWorker(http.MethodGet, root+"/inbox/"+worker128+"/snapshot", token, worker128, "", nil)
	noteOK(t, snapshotResponse, http.StatusOK)
	decodeResponse(t, snapshotResponse, &snapshot)
	refused := a.call(http.MethodPost, root+"/jobs", a.admin, "reject-new-opaque-owner", map[string]any{
		"title": "Refused selection", "worker_id": worker129,
	})
	noteOK(t, refused, http.StatusBadRequest)
	if !strings.Contains(refused.Body.String(), "Reassign or rename the owner first.") {
		t.Fatal(refused.Body.String())
	}
	var created receipt
	createResponse := a.call(http.MethodPost, root+"/jobs", a.admin, "create-opaque-recipient", map[string]any{
		"title": "Retained owner",
	})
	noteOK(t, createResponse, http.StatusCreated)
	decodeResponse(t, createResponse, &created)
	// Seed a predecessor assignment in the retained job and its revision
	// history; it was not selected through the post-cutover writer.
	for _, statement := range []string{
		`UPDATE jobs SET worker_id=? WHERE project_id=? AND id=?`,
		`UPDATE job_history SET state_json=json_set(state_json,'$.worker_id',?) WHERE project_id=? AND job_id=? AND revision=1`,
	} {
		if _, err := a.store.DB().ExecContext(ctx, statement, worker300, project, created.ID); err != nil {
			t.Fatal(err)
		}
	}

	type notice struct {
		kind, worker string
		revision     int64
	}
	want := []notice{}
	check := func(owner string, revision int64) {
		t.Helper()
		var storedOwner string
		var storedRevision int64
		if err := a.store.DB().QueryRowContext(ctx, `SELECT worker_id,revision FROM jobs WHERE project_id=? AND id=?`, project, created.ID).Scan(&storedOwner, &storedRevision); err != nil || storedOwner != owner || storedRevision != revision {
			t.Fatalf("ownership was not retained: %q revision %d, %v", storedOwner, storedRevision, err)
		}
		var historyOwner string
		if err := a.store.DB().QueryRowContext(ctx, `SELECT json_extract(state_json,'$.worker_id') FROM job_history WHERE project_id=? AND job_id=? AND revision=?`, project, created.ID, revision).Scan(&historyOwner); err != nil || historyOwner != owner {
			t.Fatalf("history did not preserve the exact owner: %q, %v", historyOwner, err)
		}
		var current struct {
			WorkerID string `json:"worker_id"`
		}
		jobPath := root + "/jobs/" + created.ID
		read := a.call(http.MethodGet, jobPath, a.admin, "", nil)
		noteOK(t, read, http.StatusOK)
		decodeResponse(t, read, &current)
		if current.WorkerID != owner {
			t.Fatalf("current read returned a different owner: %q", current.WorkerID)
		}
		events := assignmentEvents(t, a)
		got := make([]notice, 0, len(events))
		for _, event := range events {
			var payload struct {
				Recipient string `json:"recipient_worker_id"`
			}
			if err := json.Unmarshal(event.Payload, &payload); err != nil || event.ResourceID != created.ID {
				t.Fatalf("invalid notice: %+v, %v", event, err)
			}
			got = append(got, notice{event.Type, payload.Recipient, event.Revision})
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("assignment notices differ: got %+v, want %+v", got, want)
		}
		if err := inbox.ValidateSnapshot(ctx, a.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
			t.Fatal("backup inbox validation rejected retained assignment history:", err)
		}
	}
	check(worker300, 1)

	refused = a.call(http.MethodPatch, root+"/jobs/"+created.ID, a.admin, "reject-transfer-to-opaque-owner", map[string]any{
		"expected_revision": 1, "worker_id": worker129,
	})
	noteOK(t, refused, http.StatusBadRequest)
	if !strings.Contains(refused.Body.String(), "Reassign or rename the owner first.") {
		t.Fatal(refused.Body.String())
	}
	check(worker300, 1)

	noteOK(t, a.call(http.MethodPatch, root+"/jobs/"+created.ID, a.admin, "edit-retained-owner-metadata", map[string]any{
		"expected_revision": 1, "worker_id": worker300, "title": "Retained owner, updated title",
	}), http.StatusOK)
	check(worker300, 2)

	want = append(want, notice{"job.unassigned", worker300, 3}, notice{"job.assigned", worker128, 3})
	noteOK(t, a.call(http.MethodPatch, root+"/jobs/"+created.ID, a.admin, "transfer-to-selectable-owner", map[string]any{
		"expected_revision": 2, "worker_id": worker128,
	}), http.StatusOK)
	check(worker128, 3)

	type historicalOwner struct {
		Revision int64 `json:"revision"`
		State    struct {
			WorkerID string `json:"worker_id"`
		} `json:"state"`
	}
	jobPath := root + "/jobs/" + created.ID
	var history struct {
		Items []historicalOwner `json:"items"`
	}
	historyResponse := a.call(http.MethodGet, jobPath+"/history", a.admin, "", nil)
	noteOK(t, historyResponse, http.StatusOK)
	decodeResponse(t, historyResponse, &history)
	// The retained fixture sets the original and the metadata-only revision to the same owner.
	owners := []string{worker300, worker300, worker128}
	if len(history.Items) != len(owners) {
		t.Fatalf("history returned %d items; want %d", len(history.Items), len(owners))
	}
	for i, owner := range owners {
		h := history.Items[i]
		if h.Revision != int64(i+1) || h.State.WorkerID != owner {
			t.Fatalf("history owner at revision %d: got %q, want %q", h.Revision, h.State.WorkerID, owner)
		}
		var exact historicalOwner
		exactResponse := a.call(http.MethodGet, jobPath+"/history/"+strconv.FormatInt(h.Revision, 10), a.admin, "", nil)
		noteOK(t, exactResponse, http.StatusOK)
		decodeResponse(t, exactResponse, &exact)
		if exact != h {
			t.Fatal("exact revision did not match paged history")
		}
	}
	if err := jobs.ValidateHistorySnapshot(ctx, a.store.DB()); err != nil {
		t.Fatal("backup job validation rejected retained owners:", err)
	}

	var page core.EventPage
	replayResponse := a.callWorker(http.MethodGet, root+"/message-events?include_assignments=true&cursor="+url.QueryEscape(snapshot.EventCursor), token, worker128, "", nil)
	noteOK(t, replayResponse, http.StatusOK)
	decodeResponse(t, replayResponse, &page)
	if len(page.Items) != 1 || page.Items[0].Type != "job.assigned" || page.Items[0].ResourceID != created.ID {
		t.Fatalf("selectable owner failed to replay its own notice: %+v", page.Items)
	}
	var assignment struct {
		Recipient string `json:"recipient_worker_id"`
	}
	if err := json.Unmarshal(page.Items[0].Payload, &assignment); err != nil {
		t.Fatal(err)
	}
	if page.Items[0].Revision != 3 || assignment.Recipient != worker128 {
		t.Fatal("assignment replay returned a different revision or recipient")
	}
}

func TestCompletedJobTransferRetainsRetiredPredecessorNotice(t *testing.T) {
	a, project, _, former, jobPath := progressFixture(t)
	next := a.createWorker(project, "Active successor")
	if err := inbox.EnsureSchema(t.Context(), a.store); err != nil {
		t.Fatal(err)
	}
	noteOK(t, a.call(http.MethodPatch, jobPath, a.admin, "complete-before-retirement", map[string]any{
		"expected_revision": 1, "worker_id": former, "status": "completed",
	}), http.StatusOK)
	retire := "/api/v1/projects/" + project + "/workers/" + former + "/retire"
	noteOK(t, a.call(http.MethodPost, retire, a.admin, "retire-completed-owner", map[string]any{}), http.StatusOK)
	noteOK(t, a.call(http.MethodPatch, jobPath, a.admin, "transfer-completed-job", map[string]any{
		"expected_revision": 2, "worker_id": next,
	}), http.StatusOK)
	events := assignmentEvents(t, a)
	jobID := strings.TrimPrefix(jobPath, "/api/v1/projects/"+project+"/jobs/")
	if len(events) != 3 || events[1].Type != "job.unassigned" || events[1].Revision != 3 || events[1].ResourceID != jobID ||
		events[2].Type != "job.assigned" || events[2].Revision != 3 || events[2].ResourceID != jobID {
		t.Fatalf("transfer did not retain both notices: %+v", events)
	}
	for i, want := range []string{former, next} {
		var payload map[string]string
		if err := json.Unmarshal(events[i+1].Payload, &payload); err != nil || payload["recipient_worker_id"] != want {
			t.Fatalf("wrong retained recipient: %+v (%v)", payload, err)
		}
	}
	if err := inbox.ValidateSnapshot(t.Context(), a.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatalf("actual retired-owner transfer invalidated the Inbox snapshot: %v", err)
	}
}
