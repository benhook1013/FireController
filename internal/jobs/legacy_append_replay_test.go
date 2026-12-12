package jobs_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestLegacyJobAppendCompatibilityReplaysOnlyRetainedReceipts(t *testing.T) {
	a, project, token, worker, base := progressFixture(t)
	jobID := base[strings.LastIndexByte(base, '/')+1:]
	scopeRequest := httptest.NewRequest(http.MethodPost, base, nil)
	scopeRequest.SetPathValue("project_id", project)
	scopeRequest.Header.Set("Authorization", "Bearer "+token)
	scopeRequest.Header.Set("X-FC-Instance", a.store.InstanceID())
	scopeRequest.Header.Set("X-FC-Worker", worker)
	scope, err := a.store.Scope(scopeRequest, "write")
	if err != nil {
		t.Fatal(err)
	}

	// Seed immutable receipts through the original operation names and exact
	// wire fingerprints, not by asking the replay-only endpoint to append.
	// The old checkpoint fingerprint explicitly carried the empty blocker.
	cases := []struct {
		path, operation, key string
		original, request    json.RawMessage
		different            json.RawMessage
	}{
		{"/checkpoints", "jobs.checkpoint", "retained-checkpoint",
			json.RawMessage(`{"expected_job_revision":1,"done":"Prior milestone","next":"Next","blocker":"","evidence":[]}`),
			json.RawMessage(`{"expected_job_revision":1,"done":"Prior milestone","next":"Next","blocker":null}`),
			json.RawMessage(`{"expected_job_revision":1,"done":"Changed milestone","next":"Next","blocker":null}`)},
		{"/updates", "jobs.update", "retained-update",
			json.RawMessage(`{"expected_job_revision":1,"body":"Prior narrative","evidence":[]}`),
			json.RawMessage(`{"expected_job_revision":1,"body":"Prior narrative"}`),
			json.RawMessage(`{"expected_job_revision":1,"body":"Changed narrative"}`)},
	}
	var receipts []string
	for i, c := range cases {
		id := []string{"old-checkpoint", "old-update"}[i]
		body := json.RawMessage(`{"id":"` + id + `","sequence":3,"job_revision":1,"outcome":"created"}`)
		got, err := a.store.Mutate(t.Context(), scope, core.Mutation{
			Operation: c.operation, Target: jobID, Key: c.key, Request: c.original,
		}, func(context.Context, *sql.Tx) (any, error) { return body, nil })
		if err != nil || !reflect.DeepEqual(got, body) {
			t.Fatalf("seed original %s receipt: got %s, err %v", c.path, got, err)
		}
		receipts = append(receipts, string(got))
	}
	progressOK(t, a.call("PATCH", base, token, "work-after-append", map[string]any{
		"expected_revision": 1, "progress": map[string]string{"summary": "Current progress"},
	}), http.StatusOK)
	readOnly := a.grant(project, "legacy-job-replay-read-only", "read")
	before := contextState(t, a)
	for i, c := range cases {
		path := base + c.path
		replay := a.callWorker(http.MethodPost, path, token, worker, c.key, c.request)
		progressOK(t, replay, http.StatusCreated)
		if strings.TrimSpace(replay.Body.String()) != receipts[i] {
			t.Fatalf("%s changed the original replay response: %s", c.path, replay.Body.String())
		}
		conflict := a.callWorker(http.MethodPost, path, token, worker, c.key, c.different)
		progressOK(t, conflict, http.StatusConflict)
		refused := a.callWorker(http.MethodPost, path, token, worker, "new-"+c.key, c.request)
		progressOK(t, refused, http.StatusGone)
		if !strings.Contains(refused.Body.String(), "job_append_retired") {
			t.Fatalf("missing receipt response did not explain retirement: %s", refused.Body.String())
		}
		denied := a.callWorker(http.MethodPost, path, readOnly, worker, c.key, c.request)
		progressOK(t, denied, http.StatusForbidden)
	}
	if !reflect.DeepEqual(before, contextState(t, a)) {
		t.Fatal("legacy replay or refusal changed durable coordination state")
	}
	if _, err := a.store.DB().Exec("UPDATE credentials SET revoked=1 WHERE id IN (SELECT credential_id FROM grants WHERE project_id=?)", project); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		revoked := a.callWorker(http.MethodPost, base+c.path, token, worker, c.key, c.request)
		if revoked.Code != http.StatusUnauthorized && revoked.Code != http.StatusForbidden {
			t.Fatalf("revoked worker could replay %s: %d", c.path, revoked.Code)
		}
	}
	if !reflect.DeepEqual(before, contextState(t, a)) {
		t.Fatal("revoked replay changed durable coordination state")
	}
}
