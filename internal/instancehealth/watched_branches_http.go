package instancehealth

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// WatchedBranchesRequest replaces a project's watched branches under an exact
// revision guard (0 for a project never set). An empty list watches nothing.
type WatchedBranchesRequest struct {
	ExpectedRevision int64    `json:"expected_revision"`
	Branches         []string `json:"branches"`
}

func readWatchedBranches(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "read")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		var out core.WatchedBranches
		err = store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			out, err = core.ReadWatchedBranches(ctx, tx, scope.ProjectID)
			return err
		})
		respond(w, out, err)
	}
}

func writeWatchedBranches(store *core.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body WatchedBranchesRequest
		if err := core.ReadJSONLimit(w, r, &body, 8192); err != nil {
			core.WriteError(w, err)
			return
		}
		if body.ExpectedRevision < 0 || !core.ValidWatchedBranches(body.Branches) {
			core.WriteError(w, core.Fail("validation_failed", "Give expected_revision and zero to ten distinct plain branch names, such as main and develop.", 400))
			return
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		raw, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: "project.watched_branches.replace", Target: scope.ProjectID, Key: key, Request: body}, func(ctx context.Context, tx *sql.Tx) (any, error) {
			return core.ReplaceWatchedBranches(ctx, tx, scope.ProjectID, scope.PrincipalID, body.ExpectedRevision, body.Branches, time.Now())
		})
		respond(w, json.RawMessage(raw), err)
	}
}
