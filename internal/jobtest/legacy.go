// Package jobtest seeds synthetic retained fixtures for transport tests.
package jobtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

type LegacyArchive struct {
	Key, Body, Done, Next string
	Evidence              []string
	Revision              int64
}

// SeedArchive seeds an archive and its original receipt directly in a
// private fixture before testing the real replay-only endpoint.
func SeedArchive(t *testing.T, store *core.Store, token, project, worker, job string, entry LegacyArchive) {
	t.Helper()
	if entry.Evidence == nil {
		entry.Evidence = []string{}
	}
	if entry.Revision < 1 {
		t.Fatal("legacy fixture needs a job revision")
	}
	evidence, err := json.Marshal(entry.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project+"/jobs/"+job, nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-FC-Instance", store.InstanceID())
	r.Header.Set("X-FC-Worker", worker)
	scope, err := store.Scope(r, "write")
	if err != nil {
		t.Fatal(err)
	}
	var payload any
	operation := "jobs.update"
	if entry.Done == "" {
		payload = struct {
			Revision int64    `json:"expected_job_revision"`
			Body     string   `json:"body"`
			Evidence []string `json:"evidence"`
		}{entry.Revision, entry.Body, entry.Evidence}
	} else {
		operation = "jobs.checkpoint"
		payload = struct {
			Revision int64    `json:"expected_job_revision"`
			Done     string   `json:"done"`
			Next     string   `json:"next"`
			Blocker  string   `json:"blocker"`
			Evidence []string `json:"evidence"`
		}{entry.Revision, entry.Done, entry.Next, "", entry.Evidence}
	}
	id := core.NewID("archive")
	_, err = store.Mutate(t.Context(), scope, core.Mutation{Operation: operation, Target: job, Key: entry.Key, Request: payload}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		const created = "2026-10-15T00:00:00Z"
		var result sql.Result
		var err error
		if entry.Done == "" {
			result, err = tx.ExecContext(ctx, `INSERT INTO job_updates (id,project_id,job_id,job_revision,actor_id,worker_id,body,evidence_json,created_at) VALUES(?,?,?,?,?,?,?,?,?)`, id, project, job, entry.Revision, scope.PrincipalID, worker, entry.Body, string(evidence), created)
		} else {
			result, err = tx.ExecContext(ctx, `INSERT INTO job_checkpoints (id,project_id,job_id,job_revision,actor_id,worker_id,done,next,blocker,evidence_json,created_at) VALUES(?,?,?,?,?,?,?,?,'',?,?)`, id, project, job, entry.Revision, scope.PrincipalID, worker, entry.Done, entry.Next, string(evidence), created)
		}
		if err != nil {
			return nil, err
		}
		seq, err := result.LastInsertId()
		if err != nil {
			return nil, err
		}
		return struct {
			ID          string `json:"id"`
			Sequence    int64  `json:"sequence"`
			JobRevision int64  `json:"job_revision"`
			Outcome     string `json:"outcome"`
		}{id, seq, entry.Revision, "created"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
