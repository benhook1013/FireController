package jobs_test

import (
	"fmt"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/jobs"
)

func TestJobBlockersBlockAndReleaseOnCompletion(t *testing.T) {
	a := setupAPI(t)
	project := a.createProject("deps", "example/deps")
	base := "/api/v1/projects/" + project + "/jobs"
	create := func(title string) string {
		r := a.call(http.MethodPost, base, a.admin, "create-"+title, map[string]any{"title": title})
		if r.Code != http.StatusOK && r.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", title, r.Code, r.Body.String())
		}
		var out receipt
		decodeResponse(t, r, &out)
		return out.ID
	}
	read := func(id string) (jobValue, []string) {
		r := a.call(http.MethodGet, base+"/"+id, a.admin, "", nil)
		if r.Code != http.StatusOK {
			t.Fatalf("read %s: %d %s", id, r.Code, r.Body.String())
		}
		var out struct {
			jobValue
			BlockedBy []string `json:"blocked_by"`
		}
		decodeResponse(t, r, &out)
		return out.jobValue, out.BlockedBy
	}
	edit := func(key, id string, body map[string]any) *testResponse {
		current, _ := read(id)
		body["expected_revision"] = current.Revision
		r := a.call(http.MethodPatch, base+"/"+id, a.admin, key, body)
		return &testResponse{r.Code, r.Body.String()}
	}
	blocker, other, dependent := create("blocker"), create("other"), create("dependent")

	if r := edit("block", dependent, map[string]any{"blocked_by": []string{blocker, other}}); r.code != http.StatusOK {
		t.Fatalf("set blockers: %d %s", r.code, r.body)
	}
	if got, ids := read(dependent); got.Status != "blocked" || len(ids) != 2 || !slices.Contains(ids, blocker) || !slices.Contains(ids, other) {
		t.Fatalf("dependent not blocked: %+v %v", got, ids)
	}
	for _, c := range []struct {
		key string
		id  string
		ids []string
	}{{"self", dependent, []string{dependent}}, {"cycle", blocker, []string{dependent}}, {"missing", dependent, []string{"job_missing"}}, {"dup", dependent, []string{other, other}}} {
		if r := edit(c.key, c.id, map[string]any{"blocked_by": c.ids}); r.code != http.StatusBadRequest {
			t.Fatalf("%s accepted: %d %s", c.key, r.code, r.body)
		}
	}
	// Completing one blocker leaves the job blocked; completing the last releases it.
	if r := edit("done-1", blocker, map[string]any{"status": "completed"}); r.code != http.StatusOK {
		t.Fatalf("complete blocker: %d %s", r.code, r.body)
	}
	if got, _ := read(dependent); got.Status != "blocked" {
		t.Fatalf("released with an open blocker: %+v", got)
	}
	if r := edit("done-2", other, map[string]any{"status": "completed"}); r.code != http.StatusOK {
		t.Fatalf("complete other: %d %s", r.code, r.body)
	}
	released, edges := read(dependent)
	if released.Status != "active" {
		t.Fatalf("not released after all blockers completed: %+v", released)
	}
	done, _ := read(blocker)
	reopen := map[string]any{"status": "active", "expected_revision": done.Revision}
	progressOK(t, a.call(http.MethodPatch, base+"/"+blocker, a.admin, "reopen", reopen), http.StatusOK)
	if got, ids := read(dependent); got.Status != "blocked" || got.Revision != released.Revision+1 || !slices.Equal(edges, ids) {
		t.Fatalf("reopened prerequisite did not reblock dependent: %+v %v", got, ids)
	}
	// The dependent detail view refreshes from this event, not the prerequisite's event.
	var reblockEvents int
	if err := a.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM events
		WHERE project_id=? AND event_type='job.updated' AND resource_id=? AND revision=?`,
		project, dependent, released.Revision+1).Scan(&reblockEvents); err != nil || reblockEvents != 1 {
		t.Fatalf("reblock events = %d, want 1: %v", reblockEvents, err)
	}
	beforeReplay := contextState(t, a, "job_blockers")
	progressOK(t, a.call(http.MethodPatch, base+"/"+blocker, a.admin, "reopen", reopen), http.StatusOK)
	if !reflect.DeepEqual(beforeReplay, contextState(t, a, "job_blockers")) {
		t.Fatal("replay rewrote job state")
	}
	if r := edit("finish-again", blocker, map[string]any{"status": "completed"}); r.code != http.StatusOK {
		t.Fatalf("recomplete: %d %s", r.code, r.body)
	}
	if got, _ := read(dependent); got.Status != "active" || got.Revision != released.Revision+2 {
		t.Fatalf("recompleting prerequisite did not release dependent: %+v", got)
	}
	// Clearing the list is an ordinary edit.
	if r := edit("clear", dependent, map[string]any{"blocked_by": []string{}}); r.code != http.StatusOK {
		t.Fatalf("clear: %d %s", r.code, r.body)
	}
	if _, ids := read(dependent); len(ids) != 0 {
		t.Fatalf("blockers not cleared: %v", ids)
	}
}

func TestJobBlockerCompletionReleasesOnlyReadyDependentsInOrder(t *testing.T) {
	a := setupAPI(t)
	project := a.createProject("fanout", "example/fanout")
	base := "/api/v1/projects/" + project + "/jobs"
	create := func(title string, owner ...string) string {
		body := map[string]any{"title": title}
		if len(owner) != 0 {
			body["worker_id"] = owner[0]
		}
		r := a.call(http.MethodPost, base, a.admin, "create-"+title, body)
		progressOK(t, r, http.StatusCreated)
		var out receipt
		decodeResponse(t, r, &out)
		return out.ID
	}
	edit := func(key, id string, body map[string]any) {
		body["expected_revision"] = 1
		progressOK(t, a.call(http.MethodPatch, base+"/"+id, a.admin, key, body), http.StatusOK)
	}
	// The active event can fit this retained owner, but the implicit change to
	// "blocked" cannot. Automatic release also needs room for the blocker ID.
	retainedWorker := strings.Repeat("w", 4062)
	if _, err := a.store.DB().ExecContext(t.Context(), `INSERT INTO workers(project_id,id,name) VALUES(?,?,?)`, project, retainedWorker, "Retained worker"); err != nil {
		t.Fatal(err)
	}
	shared, other := create("shared"), create("other")
	first, second, waiting := create("first", retainedWorker), create("second"), create("waiting")
	edit("wait-first", first, map[string]any{"blocked_by": []string{shared}})
	edit("wait-second", second, map[string]any{"blocked_by": []string{shared}})
	ready := []string{first, second}
	for i := range 31 {
		label := fmt.Sprintf("ready-%d", i)
		id := create(label)
		edit("wait-"+label, id, map[string]any{"blocked_by": []string{shared}})
		ready = append(ready, id)
	}
	edit("wait-both", waiting, map[string]any{"blocked_by": []string{shared, other}})
	edit("complete-shared", shared, map[string]any{"status": "completed"})

	for _, id := range append(slices.Clone(ready), waiting) {
		r := a.call(http.MethodGet, base+"/"+id, a.admin, "", nil)
		progressOK(t, r, http.StatusOK)
		var got jobValue
		decodeResponse(t, r, &got)
		wantStatus, wantRevision := "active", int64(3)
		if id == waiting {
			wantStatus, wantRevision = "blocked", 2
		}
		if got.Status != wantStatus || got.Revision != wantRevision {
			t.Fatalf("job %s = %s/%d, want %s/%d", id, got.Status, got.Revision, wantStatus, wantRevision)
		}
		if id == first && got.WorkerID != retainedWorker {
			t.Fatal("automatic release did not preserve the retained worker")
		}
	}

	rows, err := a.store.DB().Query(`SELECT resource_id FROM events
		WHERE project_id=? AND event_type='job.updated' AND json_extract(payload_json,'$.unblocked_by')=?
		ORDER BY sequence`, project, shared)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		got = append(got, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := ready
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("release order = %v, want %v", got, want)
	}
}

type testResponse struct {
	code int
	body string
}

func TestJobBlockerCompletionAtDependentRevisionLimit(t *testing.T) {
	a := setupAPI(t)
	project := a.createProject("revision-limit", "example/revision-limit")
	base := "/api/v1/projects/" + project + "/jobs"
	create := func(title string) string {
		t.Helper()
		r := a.call(http.MethodPost, base, a.admin, "create-"+title, map[string]any{"title": title})
		progressOK(t, r, http.StatusCreated)
		var out receipt
		decodeResponse(t, r, &out)
		return out.ID
	}
	blocker := create("blocker")
	dependents := []string{create("dependent-a"), create("dependent-b")}
	slices.Sort(dependents)
	for _, id := range dependents {
		progressOK(t, a.call(http.MethodPatch, base+"/"+id, a.admin, "block-"+id, map[string]any{
			"expected_revision": 1, "blocked_by": []string{blocker},
		}), http.StatusOK)
	}
	seedRevision := func(id string, revision int64) {
		t.Helper()
		if _, err := a.store.DB().Exec(`UPDATE jobs SET revision=? WHERE project_id=? AND id=?`, revision, project, id); err != nil {
			t.Fatal(err)
		}
	}
	seedRevision(dependents[1], math.MaxInt64)
	before := contextState(t, a, "job_blockers")
	finish := map[string]any{"expected_revision": 1, "status": "completed"}
	r := a.call(http.MethodPatch, base+"/"+blocker, a.admin, "finish", finish)
	primaryError(t, r, http.StatusConflict, "revision_conflict")
	if !reflect.DeepEqual(before, contextState(t, a, "job_blockers")) {
		t.Fatal("exhausted dependent did not roll back the completion and earlier sibling release")
	}

	seedRevision(dependents[1], math.MaxInt64-1)
	progressOK(t, a.call(http.MethodPatch, base+"/"+blocker, a.admin, "finish", finish), http.StatusOK)
	assertActive := func(id string, revision int64) {
		t.Helper()
		r := a.call(http.MethodGet, base+"/"+id, a.admin, "", nil)
		progressOK(t, r, http.StatusOK)
		var got jobValue
		decodeResponse(t, r, &got)
		if got.Revision != revision || got.Status != "active" {
			t.Fatalf("dependent %s: got %+v; want active revision %d", id, got, revision)
		}
	}
	assertActive(dependents[0], 3)
	assertActive(dependents[1], math.MaxInt64)
	beforeReopen := contextState(t, a, "job_blockers")
	r = a.call(http.MethodPatch, base+"/"+blocker, a.admin, "reopen", map[string]any{
		"expected_revision": 2, "status": "active",
	})
	primaryError(t, r, http.StatusConflict, "revision_conflict")
	if !reflect.DeepEqual(beforeReopen, contextState(t, a, "job_blockers")) {
		t.Fatal("exhausted dependent did not roll back the reopen and earlier sibling reblock")
	}
	assertActive(dependents[0], 3)
	assertActive(dependents[1], math.MaxInt64)
}

func TestJobBlockerSetNoopIsIndependentOfDatabaseEncoding(t *testing.T) {
	for _, encoding := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			a := setupAPIWithEncoding(t, encoding)
			project := a.createProject("blocker-encoding", "synthetic/blocker-encoding")
			base := "/api/v1/projects/" + project + "/jobs"
			ctx := t.Context()
			tx, err := a.store.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			item := preparedJobSnapshot()
			item.Checkpoints = nil
			ids := []string{"job-z", "job-Ā"}
			for _, id := range ids {
				if err := jobs.InsertPreparedJob(ctx, tx, project, id, item, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			created := a.call(http.MethodPost, base, a.admin, "create", map[string]any{"title": "Dependent"})
			progressOK(t, created, http.StatusCreated)
			var target receipt
			decodeResponse(t, created, &target)
			path := base + "/" + target.ID
			edit := func(key string, revision int64, values []string) receipt {
				t.Helper()
				r := a.call(http.MethodPatch, path, a.admin, key, map[string]any{"expected_revision": revision, "blocked_by": values})
				progressOK(t, r, http.StatusOK)
				var result receipt
				decodeResponse(t, r, &result)
				return result
			}
			if updated := edit("set", 1, ids); updated.Outcome != "updated" || updated.Revision != 2 {
				t.Fatal("did not set the blockers", updated)
			}
			before := contextState(t, a, "job_blockers")
			beforeEvents, beforeHistory := before["events"], before["job_history"]
			if same := edit("same-set", 2, []string{ids[1], ids[0]}); same.Outcome != "unchanged" || same.Revision != 2 {
				t.Fatal("same blocker set changed revision", same)
			}
			after := contextState(t, a, "job_blockers")
			if after["events"] != beforeEvents || after["job_history"] != beforeHistory || after["job_blockers"] != before["job_blockers"] {
				t.Fatal("same blocker set changed history, events, or edges")
			}
			if changed := edit("remove", 2, ids[:1]); changed.Outcome != "updated" || changed.Revision != 3 {
				t.Fatal("removing a blocker did not advance the revision", changed)
			}
		})
	}
}
