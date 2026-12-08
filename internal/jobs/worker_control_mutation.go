package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/benhook1013/FireController/internal/core"
)

type workerControlReplacement interface {
	expectedWorkerRevision() int64
}

// replaceWorkerControl preserves the same receipt-only policy for worker
// controls whose connector binding may retire before or during a write.
func replaceWorkerControl[T workerControlReplacement](store *core.Store, operation string,
	replay func(*http.Request, string, any, *int64) (json.RawMessage, error),
	parse func(http.ResponseWriter, *http.Request) (string, T, error),
	apply func(context.Context, *sql.Tx, core.Scope, string, T) (any, error),
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, scopeErr := store.ScopeForWorkerControl(r)

		policyError := func(denial, recovery error) error {
			var failure *core.Error
			if errors.As(recovery, &failure) && failure.Code == "unauthorized" {
				return denial
			}
			return recovery
		}

		var key string
		if scopeErr != nil {
			if !core.IsRetiredConnectorBindingRefusal(scopeErr) {
				core.WriteError(w, scopeErr)
				return
			}
			var err error
			key, err = core.IdempotencyKey(r, "idempotency_key_required")
			if err != nil {
				core.WriteError(w, scopeErr)
				return
			}
			// Check receipt existence before reading an untrusted body, then
			// require the complete typed request to match it before replay.
			if _, err := replay(r, key, nil, nil); err != nil {
				core.WriteError(w, policyError(scopeErr, err))
				return
			}
		}
		worker, req, err := parse(w, r)
		if err != nil {
			if scopeErr != nil {
				err = scopeErr
			}
			core.WriteError(w, err)
			return
		}
		if key == "" {
			key, err = core.IdempotencyKey(r, "idempotency_key_required")
			if err != nil {
				core.WriteError(w, err)
				return
			}
		}
		recoverReceipt := func(denial error) {
			expectedRevision := req.expectedWorkerRevision()
			result, err := replay(r, key, req, &expectedRevision)
			if err != nil {
				core.WriteError(w, policyError(denial, err))
				return
			}
			core.WriteJSON(w, 200, result)
		}
		if scopeErr != nil {
			recoverReceipt(scopeErr)
			return
		}
		result, err := store.Mutate(r.Context(), scope, core.Mutation{Operation: operation, Target: worker, Key: key, Request: req},
			func(ctx context.Context, tx *sql.Tx) (any, error) {
				return apply(ctx, tx, scope, worker, req)
			})
		if core.IsRetiredConnectorBindingRefusal(err) {
			recoverReceipt(err)
			return
		}
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, 200, json.RawMessage(result))
	}
}
