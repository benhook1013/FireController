package jobs

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

// replayLegacyAppend is an HTTP compatibility path for a lost response to an
// already committed archive append. It never admits a new append or receipt.
func replayLegacyAppend(store *core.Store, checkpoint bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		m := core.Mutation{Target: r.PathValue("job_id")}
		if checkpoint {
			if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
				core.WriteError(w, err)
				return
			}
			var request checkpointRequest
			if err = core.ReadJSON(w, r, &request); err != nil {
				core.WriteError(w, err)
				return
			}
			if request.Blocker != nil && *request.Blocker == "" {
				request.Blocker = nil
			}
			if request.Evidence == nil {
				request.Evidence = []string{}
			}
			if err = validateCheckpoint(request); err != nil {
				core.WriteError(w, err)
				return
			}
			m.Operation = "jobs.checkpoint"
			m.Request = request
			if request.Blocker == nil {
				// Earlier versions fingerprinted an explicit empty blocker.
				legacy, empty := request, ""
				legacy.Blocker = &empty
				m.LegacyReplayRequest = legacy
			}
		} else {
			if _, err = core.QueryKeys(r, "invalid_query"); err != nil {
				core.WriteError(w, err)
				return
			}
			var request updateRequest
			if err = core.ReadJSON(w, r, &request); err != nil {
				core.WriteError(w, err)
				return
			}
			if request.Evidence == nil {
				request.Evidence = []string{}
			}
			if err = validateUpdate(request); err != nil {
				core.WriteError(w, err)
				return
			}
			m.Operation = "jobs.update"
			m.Request = request
		}
		m.Key, err = core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		// Bound the receipt-only read independently of the HTTP write timeout.
		// Keep the original request as parent so cancellations still propagate.
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		receipt, found, err := store.Replay(ctx, scope, m)
		cancel()
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if !found {
			core.WriteError(w, core.Fail("job_append_retired", "No retained receipt matches this append key. For new progress, send the progress field in PATCH /api/v1/projects/{project_id}/jobs/{job_id}.", http.StatusGone))
			return
		}
		core.WriteJSON(w, http.StatusCreated, json.RawMessage(receipt))
	}
}
