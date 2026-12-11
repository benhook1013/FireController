package jobs_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/jobs"
)

func TestRetainedJobPreviewValidatesBeforeTruncating(t *testing.T) {
	a, project, token, _, base := progressFixture(t)
	p := "/api/v1/projects/" + project
	paths := []string{p + "/jobs", p + "/delivery?collection=jobs"}
	// A valid Unicode preview shortens the wire response, not the stored field.
	summary := strings.Repeat("雪", 120)
	progressOK(t, a.call("PATCH", base, token, "preview-valid", map[string]any{"expected_revision": 1, "progress": map[string]any{"summary": summary}}), 200)
	for _, path := range paths {
		r := a.call("GET", path, token, "", nil)
		progressOK(t, r, 200)
		if strings.Contains(r.Body.String(), summary) || !strings.Contains(r.Body.String(), strings.Repeat("雪", 75)) {
			t.Fatalf("unexpected bounded preview in %s: %s", path, r.Body.String())
		}
	}
	if _, err := a.store.DB().Exec(`UPDATE job_progress SET summary=?`, strings.Repeat("a", 300)+"\x00"); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		progressOK(t, a.call("GET", path, token, "", nil), 500)
	}
	if _, err := a.store.DB().Exec(`UPDATE job_progress SET summary='',next=?`, strings.Repeat("a", 300)+"\x01"); err != nil {
		t.Fatal(err)
	}
	progressOK(t, a.call("GET", paths[1], token, "", nil), 500)
}

func TestRetainedJobDeliveryEmptyCursorMatchesOmission(t *testing.T) {
	a, project, token, _, _ := progressFixture(t)
	base := "/api/v1/projects/" + project + "/delivery?collection="
	for _, tc := range []struct{ collection, selected, other string }{
		{"jobs", "job", "worker"},
		{"workers", "worker", "job"},
	} {
		path := base + tc.collection
		selected, other := tc.selected+"_cursor", tc.other+"_cursor"
		omitted := a.call("GET", path, token, "", nil)
		progressOK(t, omitted, 200)
		for _, extra := range []string{selected + "=", other + "=", selected + "=&" + other + "="} {
			empty := a.call("GET", path+"&"+extra, token, "", nil)
			progressOK(t, empty, 200)
			if omitted.Body.String() != empty.Body.String() {
				t.Fatalf("%s: %s changed selected page", tc.collection, extra)
			}
		}
		for _, extra := range []string{other + "=not-empty", tc.other + "_limit=1", selected + "=&" + other + "=not-empty"} {
			progressOK(t, a.call("GET", path+"&"+extra, token, "", nil), 400)
		}
	}
}

func TestRetainedJobProgressHistoryValidatesOnlyReturnedRows(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	for i, s := range []string{"First", "Newest"} {
		progressOK(t, a.call("PATCH", base, token, "history-"+s, map[string]any{"expected_revision": i + 1, "progress": map[string]any{"summary": s}}), 200)
	}
	if _, err := a.store.DB().Exec(`UPDATE job_progress_history SET evidence_json='null' WHERE summary='First'`); err != nil {
		t.Fatal(err)
	}
	path := base + "/progress/history?limit=1"
	r := a.call("GET", path, token, "", nil)
	progressOK(t, r, 200)
	var page struct {
		Items []struct {
			Progress workingProgress `json:"progress"`
		} `json:"items"`
		HasMore bool   `json:"has_more"`
		Cursor  string `json:"cursor"`
	}
	decodeResponse(t, r, &page)
	if !page.HasMore || page.Cursor == "" || len(page.Items) != 1 || page.Items[0].Progress.Summary != "Newest" {
		t.Fatalf("newest valid row or continuation missing: %s", r.Body.String())
	}
	progressOK(t, a.call("GET", path+"&cursor="+url.QueryEscape(page.Cursor), token, "", nil), 500)
}

func TestRetainedJobHistoryNativeStorageAndCurrentRevisionAgreement(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	check := func() error {
		tx, err := a.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return jobs.ValidateHistorySnapshot(t.Context(), tx)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := a.store.DB().Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	progressOK(t, a.call("PATCH", base, token, "title-change", map[string]any{"expected_revision": 1, "title": "Fresh title"}), 200)
	if err := check(); err != nil {
		t.Fatalf("metadata-only revision must accept inherited current progress: %v", err)
	}
	exec(`UPDATE job_history SET state_json=json_set(state_json,'$.progress.summary','Stale summary') WHERE revision=2`)
	if err := check(); err == nil {
		t.Fatal("validly shaped but stale current-revision progress accepted")
	}
	exec(`UPDATE job_history SET state_json=json_remove(state_json,'$.progress')`)
	if err := check(); err != nil {
		t.Fatalf("valid pre-progress history disagrees: %v", err)
	}
	exec(`UPDATE job_history SET state_json=json_set(state_json,'$.title','Old title') WHERE revision=2`)
	if err := check(); err == nil {
		t.Fatal("validly shaped but stale current-revision title accepted")
	}
	exec(`UPDATE job_history SET state_json=CAST(json_set(state_json,'$.title','Fresh title') AS BLOB) WHERE revision=2`)
	for _, path := range []string{base + "/history", base + "/history/2"} {
		progressOK(t, a.call("GET", path, token, "", nil), 500)
	}
	exec(`UPDATE job_history SET state_json=CAST(state_json AS TEXT) WHERE revision=2`)
	for _, path := range []string{base + "/history", base + "/history/2"} {
		progressOK(t, a.call("GET", path, token, "", nil), 200)
	}
}

func TestRetainedPreparedJobHistoryRequiresOriginalNativeShape(t *testing.T) {
	a := setupAPI(t)
	project := a.createProject("prepared-shape", "example/prepared-shape")
	item := preparedJobSnapshot()
	item.WorkerID = ""
	item.Checkpoints = nil
	const id = "prepared-shape-job"
	tx, err := a.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := jobs.InsertPreparedJob(t.Context(), tx, project, id, item, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	validate := func(ctx context.Context) error {
		return jobs.ValidatePreparedSnapshot(ctx, a.store.DB(), project, id, item, nil)
	}
	var native string
	if err := a.store.DB().QueryRow(`SELECT state_json FROM job_history WHERE job_id=?`, id).Scan(&native); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(native), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "progress")
	for _, style := range []string{"legacy", "missing", "null"} {
		switch style {
		case "missing":
			delete(fields, "worker_id")
		case "null":
			fields["worker_id"] = json.RawMessage(`null`)
		}
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.store.DB().Exec(`UPDATE job_history SET state_json=? WHERE job_id=?`, string(body), id); err != nil {
			t.Fatal(err)
		}
		if err := validate(t.Context()); (err == nil) != (style == "legacy") {
			t.Fatalf("%s: original validation=%v", style, err)
		}
	}
}

func retainedEditJobRow(t *testing.T, a *testAPI, project, path string) string {
	t.Helper()
	id := path[strings.LastIndexByte(path, '/')+1:]
	var row string
	if err := a.store.DB().QueryRow(`SELECT json_array(title,brief,worker_id,status,revision,created_at,updated_at)
		FROM jobs WHERE project_id=? AND id=?`, project, id).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

func TestMissingRetainedJobProgressRefusesEditWithoutNewHistory(t *testing.T) {
	a, project, token, _, base := progressFixture(t)
	if _, err := a.store.DB().Exec(`DELETE FROM job_progress`); err != nil {
		t.Fatal(err)
	}
	before := contextState(t, a)
	jobBefore := retainedEditJobRow(t, a, project, base)
	progressOK(t, a.call("PATCH", base, token, "without-progress", map[string]any{"expected_revision": 1, "title": "Not committed", "progress": map[string]any{"summary": "not committed"}}), 500)
	if jobAfter := retainedEditJobRow(t, a, project, base); jobAfter != jobBefore {
		t.Fatal("refused progress edit changed the job row")
	}
	after := contextState(t, a)
	for field, count := range before {
		if after[field] != count {
			t.Fatalf("%s changed after refused job edit: %d to %d", field, count, after[field])
		}
	}
}

func TestRetainedBlockerValidationSeparatesMissingJobFromStorageFailure(t *testing.T) {
	a, project, token, _, base := progressFixture(t)
	create := a.call("POST", "/api/v1/projects/"+project+"/jobs", a.admin, "create-blocker", map[string]any{"title": "Blocking work"})
	progressOK(t, create, 201)
	var blocker receipt
	decodeResponse(t, create, &blocker)
	attempt := func(key, id string) *testResponse {
		r := a.call("PATCH", base, token, key, map[string]any{"expected_revision": 1, "title": "Not committed", "blocked_by": []string{id}})
		return &testResponse{r.Code, r.Body.String()}
	}
	if missing := attempt("blocked-by-missing", "missing-job"); missing.code != 400 || !strings.Contains(missing.body, "invalid_blocked_by") {
		t.Fatalf("missing blocker did not return a useful invalid-blocker error: %+v", missing)
	}
	// The synthetic retained SQLite row exists, but cannot be decoded by
	// the same repository lookup. Do not report a valid identifier as absent.
	if _, err := a.store.DB().Exec(`UPDATE jobs SET revision='damaged' WHERE project_id=? AND id=?`, project, blocker.ID); err != nil {
		t.Fatal(err)
	}
	before := contextState(t, a)
	jobBefore := retainedEditJobRow(t, a, project, base)
	if invalid := attempt("blocked-by-damaged", blocker.ID); invalid.code != 500 || strings.Contains(invalid.body, "invalid_blocked_by") {
		t.Fatalf("damaged blocker row did not report storage failure: %+v", invalid)
	}
	if jobAfter := retainedEditJobRow(t, a, project, base); jobAfter != jobBefore {
		t.Fatal("refused blocker edit changed the job row")
	}
	after := contextState(t, a)
	for field, count := range before {
		if after[field] != count {
			t.Fatalf("%s changed after refused blocker edit: %d to %d", field, count, after[field])
		}
	}
}
