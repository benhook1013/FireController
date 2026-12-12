package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// MaxRoleBriefBytes bounds a worker's role brief.
const MaxRoleBriefBytes = 8 << 10

// roleBrief is a worker's standing description of who it is and how it works,
// one free-text field kept tidy by the worker itself. See docs/worker-role.md.
type roleBrief struct {
	WorkerID  string `json:"worker_id"`
	Revision  int64  `json:"revision"`
	Body      string `json:"body"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

const roleBriefSchemaSQL = `CREATE TABLE worker_role_briefs (
 project_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 body TEXT NOT NULL,
 actor_id TEXT NOT NULL,
 actor_worker_id TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY (project_id,worker_id),
 FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
);`

func validRoleBrief(body string) bool {
	return len(body) <= MaxRoleBriefBytes && utf8.ValidString(body) && strings.IndexFunc(body, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) < 0
}

func readRoleBrief(ctx context.Context, tx *sql.Tx, project, worker string) (roleBrief, error) {
	result := roleBrief{WorkerID: worker}
	err := tx.QueryRowContext(ctx, `SELECT revision,body,updated_at FROM worker_role_briefs WHERE project_id=? AND worker_id=?`, project, worker).Scan(&result.Revision, &result.Body, &result.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return roleBrief{WorkerID: worker}, nil
	}
	if err != nil {
		return roleBrief{}, err
	}
	if result.Revision < 1 || !validRoleBrief(result.Body) {
		return roleBrief{}, core.Fail("storage_unavailable", "Stored role brief is unavailable.", http.StatusInternalServerError)
	}
	return result, nil
}

func getRoleBrief(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		worker, ok := wakeLocationWorker(w, r)
		if !ok {
			return
		}
		var result roleBrief
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			if err := primaryWorker(ctx, tx, scope.ProjectID, worker); err != nil {
				return err
			}
			result, err = readRoleBrief(ctx, tx, scope.ProjectID, worker)
			return err
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, result)
	}
}

func replaceRoleBrief(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		worker, ok := wakeLocationWorker(w, r)
		if !ok {
			return
		}
		var raw struct {
			ExpectedRevision *int64  `json:"expected_revision"`
			Body             *string `json:"body"`
		}
		if err = core.ReadJSON(w, r, &raw); err != nil {
			core.WriteError(w, err)
			return
		}
		if raw.ExpectedRevision == nil || *raw.ExpectedRevision < 0 || *raw.ExpectedRevision == math.MaxInt64 {
			core.WriteError(w, core.Fail("invalid_revision", "expected_revision is required and must allow a next revision.", 400))
			return
		}
		if raw.Body == nil || !validRoleBrief(*raw.Body) {
			core.WriteError(w, core.Fail("validation_failed", "Supply the whole role brief as UTF-8 text of at most 8 KiB; only TAB and newline controls are allowed.", 400))
			return
		}
		req := struct {
			ExpectedRevision int64  `json:"expected_revision"`
			Body             string `json:"body"`
		}{*raw.ExpectedRevision, *raw.Body}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "workers.role_brief", Target: worker, Key: key, Request: req}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			if err := activePrimaryWorker(ctx, tx, scope.ProjectID, worker); err != nil {
				return nil, err
			}
			current, err := readRoleBrief(ctx, tx, scope.ProjectID, worker)
			if err != nil {
				return nil, err
			}
			if current.Revision != req.ExpectedRevision {
				return nil, &core.Error{Code: "role_brief_revision_conflict", Message: "Reload the role brief before replacing it.", Status: 409, Details: map[string]int64{"current_revision": current.Revision}}
			}
			value := receipt{ID: worker, Revision: current.Revision, Outcome: "unchanged"}
			if current.Body == req.Body {
				return value, nil
			}
			value.Revision = current.Revision + 1
			value.Outcome = "updated"
			err = storeRoleBrief(ctx, tx, scope, worker, value.Revision, req.Body)
			return value, err
		})
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, json.RawMessage(result))
	}
}

func storeRoleBrief(ctx context.Context, tx *sql.Tx, scope core.Scope, worker string, revision int64, body string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO worker_role_briefs(project_id,worker_id,revision,body,actor_id,actor_worker_id,updated_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(project_id,worker_id) DO UPDATE SET revision=excluded.revision,body=excluded.body,actor_id=excluded.actor_id,actor_worker_id=excluded.actor_worker_id,updated_at=excluded.updated_at`, scope.ProjectID, worker, revision, body, scope.PrincipalID, scope.WorkerID, timestamp())
	return err
}
