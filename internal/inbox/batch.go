package inbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// MaxBatchReceipts bounds one batch receipt change.
const MaxBatchReceipts = 500

type batchReceipt struct {
	Changed   int      `json:"changed"`
	Unchanged int      `json:"unchanged"`
	IDs       []string `json:"ids"`
	// More is true when "through" matched more pending messages than one call
	// changes; repeat the same call with a new key to continue.
	More    bool   `json:"more"`
	Outcome string `json:"outcome"`
}

func (h *handler) seenBatch(w http.ResponseWriter, r *http.Request) { h.transitionBatch(w, r, false) }
func (h *handler) ackBatch(w http.ResponseWriter, r *http.Request)  { h.transitionBatch(w, r, true) }

// transitionBatch marks many of the bound worker's own messages seen or
// acknowledged in one transaction: an explicit list of message IDs, or every
// pending message up to and including through_message_id in delivery order.
func (h *handler) transitionBatch(w http.ResponseWriter, r *http.Request, ack bool) {
	scope, err := h.store.Scope(r, "write")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request struct {
		MessageIDs       []string `json:"message_ids,omitempty"`
		ThroughMessageID string   `json:"through_message_id,omitempty"`
	}
	if err := core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	if !cleanID(scope.WorkerID) {
		core.WriteError(w, core.Fail("validation_failed", "Select the recipient worker with X-FC-Worker.", http.StatusBadRequest))
		return
	}
	byList := len(request.MessageIDs) > 0
	if byList == (request.ThroughMessageID != "") || len(request.MessageIDs) > MaxBatchReceipts {
		core.WriteError(w, core.Fail("validation_failed", "Give either message_ids (1 to 500) or through_message_id.", http.StatusBadRequest))
		return
	}
	seenIDs := map[string]bool{}
	for _, id := range request.MessageIDs {
		if !cleanID(id) || seenIDs[id] {
			core.WriteError(w, core.Fail("validation_failed", "List distinct message IDs.", http.StatusBadRequest))
			return
		}
		seenIDs[id] = true
	}
	if !byList && !cleanID(request.ThroughMessageID) {
		core.WriteError(w, core.Fail("validation_failed", "through_message_id must be a message ID.", http.StatusBadRequest))
		return
	}
	operation, outcome := "messages.seen_batch", "seen"
	if ack {
		operation, outcome = "messages.ack_batch", "acknowledged"
	}
	key, err := mutationKey(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	result, err := h.store.Mutate(r.Context(), scope, core.Mutation{Operation: operation, Target: scope.WorkerID, Key: key, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		value := batchReceipt{IDs: []string{}, Outcome: outcome}
		ids := request.MessageIDs
		if !byList {
			var through int64
			var recipient string
			if err := tx.QueryRowContext(ctx, `SELECT sequence,recipient_worker_id FROM inbox_messages WHERE project_id=? AND id=?`, scope.ProjectID, request.ThroughMessageID).Scan(&through, &recipient); err != nil {
				return nil, missing(err)
			}
			if recipient != scope.WorkerID {
				return nil, core.Fail("forbidden", "Only the message recipient can change receipt state.", http.StatusForbidden)
			}
			column := "seen"
			if ack {
				column = "acknowledged"
			}
			rows, err := tx.QueryContext(ctx, `SELECT m.id FROM inbox_messages m JOIN inbox_recipient_state s ON s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=?
				WHERE m.project_id=? AND m.recipient_worker_id=? AND m.sequence<=? AND s.`+column+`=0 ORDER BY m.sequence LIMIT ?`, scope.WorkerID, scope.ProjectID, scope.WorkerID, through, MaxBatchReceipts+1)
			if err != nil {
				return nil, err
			}
			ids = nil
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return nil, err
				}
				ids = append(ids, id)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
			if len(ids) > MaxBatchReceipts {
				ids, value.More = ids[:MaxBatchReceipts], true
			}
		}
		for _, id := range ids {
			changed, err := applyReceipt(ctx, tx, scope, id, ack)
			if err != nil {
				return nil, err
			}
			if changed {
				value.Changed++
				value.IDs = append(value.IDs, id)
			} else {
				value.Unchanged++
			}
		}
		return value, nil
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, json.RawMessage(result))
}

// applyReceipt marks one of the bound worker's messages seen or acknowledged,
// with the same rules and event as the single-message call.
func applyReceipt(ctx context.Context, tx *sql.Tx, scope core.Scope, id string, ack bool) (bool, error) {
	var conversationID, recipient, origin string
	if err := tx.QueryRowContext(ctx, "SELECT conversation_id,recipient_worker_id,origin_kind FROM inbox_messages WHERE project_id=? AND id=?", scope.ProjectID, id).Scan(&conversationID, &recipient, &origin); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, core.Fail("not_found", "A listed message is unavailable: "+id, http.StatusNotFound)
		}
		return false, err
	}
	if recipient != scope.WorkerID {
		return false, core.Fail("forbidden", "Only the message recipient can change receipt state: "+id, http.StatusForbidden)
	}
	var seen, acknowledged bool
	var revision int64
	if err := tx.QueryRowContext(ctx, "SELECT seen,acknowledged,revision FROM inbox_recipient_state WHERE project_id=? AND message_id=? AND worker_id=?", scope.ProjectID, id, scope.WorkerID).Scan(&seen, &acknowledged, &revision); err != nil {
		return false, err
	}
	if (ack && acknowledged) || (!ack && seen) {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE inbox_recipient_state SET seen=1,acknowledged=?,revision=revision+1 WHERE project_id=? AND message_id=? AND worker_id=?", acknowledged || ack, scope.ProjectID, id, scope.WorkerID); err != nil {
		return false, err
	}
	payload := map[string]string{"conversation_id": conversationID, "recipient_worker_id": scope.WorkerID}
	if origin == "controller" {
		payload["origin_kind"] = "controller"
	}
	outcome := "seen"
	if ack {
		outcome = "acknowledged"
	}
	return true, core.AppendEvent(ctx, tx, scope, "message."+outcome, id, revision+1, payload)
}
