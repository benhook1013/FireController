package reviewexec

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"net/http"
	"slices"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviews"
	"github.com/benhook1013/FireController/internal/strictjson"
)

// QueueChange edits only an existing project's scheduling list. No provider,
// mode, channel, pause or existing per-PR control is chosen by this request.
type QueueChange struct {
	ExpectedConfigurationRevision int64   `json:"expected_configuration_revision"`
	PullNumber                    int64   `json:"pull_number,omitempty"`
	Before                        *int64  `json:"before,omitempty"`
	After                         *int64  `json:"after,omitempty"`
	Position                      string  `json:"position,omitempty"`
	Reason                        string  `json:"reason,omitempty"`
	Order                         []int64 `json:"order,omitempty"`
	// Optional enrollment settings, add only. Omitted settings keep the
	// ordinary project defaults. They apply in the enqueue transaction, so the
	// scheduler never sees the PR without them.
	ReviewClosed bool                     `json:"review_closed,omitempty"`
	Rounds       map[string]QueueAddRound `json:"rounds,omitempty"`
}

// QueueAddRound selects one channel's initial round settings. Minimum and
// maximum count additional rounds like a grant (minimum defaults to zero);
// closed stops further review of that channel until an explicit grant.
type QueueAddRound struct {
	Minimum *int64 `json:"minimum,omitempty"`
	Maximum *int64 `json:"maximum,omitempty"`
	Taper   *int64 `json:"taper,omitempty"`
	Closed  bool   `json:"closed,omitempty"`
}

func validateQueueAddSettings(action string, r QueueChange) error {
	if action != "add" {
		if r.ReviewClosed || r.Rounds != nil {
			return core.Fail("validation_failed", "review_closed and rounds apply only to queue add.", 400)
		}
		return nil
	}
	if r.Rounds == nil {
		return nil
	}
	if len(r.Rounds) == 0 {
		return core.Fail("validation_failed", "rounds must name hosted and/or cli when supplied.", 400)
	}
	for channel, round := range r.Rounds {
		if channel != "hosted" && channel != "cli" {
			return core.Fail("validation_failed", "rounds accepts only hosted and cli.", 400)
		}
		if round.Minimum != nil && round.Maximum == nil || round.Maximum == nil && round.Taper == nil && !round.Closed {
			return core.Fail("validation_failed", "Each rounds entry needs maximum (with optional minimum), taper or closed.", 400)
		}
		if round.Maximum != nil {
			minimum := int64(0)
			if round.Minimum != nil {
				minimum = *round.Minimum
			}
			if minimum < 0 || *round.Maximum < 1 || *round.Maximum > 1000 || minimum > *round.Maximum {
				return core.Fail("validation_failed", "rounds maximum must be 1-1000 and minimum 0 through maximum.", 400)
			}
		}
		if round.Taper != nil && (*round.Taper < 1 || *round.Taper > 1000) {
			return core.Fail("validation_failed", "rounds taper must be 1-1000.", 400)
		}
	}
	return nil
}

// applyQueueAddSettings runs inside the enqueue transaction after enrollment
// installed any default controls: limits, then taper, then closure.
func (e *Engine) applyQueueAddSettings(ctx context.Context, tx *sql.Tx, scope core.Scope, r QueueChange) ([]string, error) {
	var cancelled []string
	for _, channel := range []string{"hosted", "cli"} {
		round, selected := r.Rounds[channel]
		round.Closed = round.Closed || r.ReviewClosed
		if !selected && !round.Closed {
			continue
		}
		var changes []RoundControlRequest
		if round.Maximum != nil {
			minimum := int64(0)
			if round.Minimum != nil {
				minimum = *round.Minimum
			}
			changes = append(changes, RoundControlRequest{Action: "grant", Minimum: &minimum, Maximum: round.Maximum})
		}
		if round.Taper != nil {
			changes = append(changes, RoundControlRequest{Action: "taper", Taper: round.Taper})
		}
		if round.Closed {
			changes = append(changes, RoundControlRequest{Action: "close"})
		}
		for _, change := range changes {
			current, err := readRoundRecord(ctx, tx, scope.ProjectID, r.PullNumber, channel)
			if err != nil {
				return nil, err
			}
			revision := current.Revision
			change.ExpectedRevision = &revision
			if change, err = normalizeRoundControlRequest(change); err != nil {
				return nil, err
			}
			_, withdrawn, err := e.applyRoundControl(ctx, tx, scope, r.PullNumber, channel, change)
			if err != nil {
				return nil, err
			}
			cancelled = append(cancelled, withdrawn...)
		}
	}
	return cancelled, nil
}

func validateQueueChange(action string, r QueueChange) error {
	if action != "add" && action != "move" && action != "remove" && action != "restore" && action != "reorder" {
		return invalid()
	}
	if r.ExpectedConfigurationRevision < 1 || r.ExpectedConfigurationRevision == math.MaxInt64 {
		return invalid()
	}
	if action == "reorder" {
		if r.PullNumber != 0 || r.Before != nil || r.After != nil || r.Position != "" || r.Reason != "" || len(r.Order) < 2 || len(r.Order) > 100 {
			return invalid()
		}
		seen := make(map[int64]bool, len(r.Order))
		for _, number := range r.Order {
			if number < 1 || number > 2147483647 || seen[number] {
				return invalid()
			}
			seen[number] = true
		}
		return nil
	}
	if r.Order != nil || r.PullNumber < 1 || r.PullNumber > 2147483647 {
		return core.Fail("validation_failed", "Provide a positive expected_configuration_revision and a positive 32-bit pull_number.", 400)
	}
	if action == "remove" {
		if r.Before != nil || r.After != nil || r.Position != "" || r.Reason != "superseded" && r.Reason != "defunct" {
			return core.Fail("validation_failed", "Removal requires reason superseded or defunct and accepts no ordering destination.", 400)
		}
		return nil
	}
	if r.Reason != "" {
		return invalid()
	}
	positions := 0
	for _, anchor := range []*int64{r.Before, r.After} {
		if anchor != nil {
			positions++
			if *anchor < 1 || *anchor > 2147483647 || *anchor == r.PullNumber {
				return core.Fail("validation_failed", "before/after must name another positive 32-bit PR number.", 400)
			}
		}
	}
	if r.Position != "" {
		positions++
		if r.Position != "first" && r.Position != "last" {
			return core.Fail("validation_failed", "position must be first or last.", 400)
		}
	}
	if positions > 1 || action == "move" && positions != 1 {
		return core.Fail("validation_failed", "Choose one of before, after or position; move requires a destination. Add without a destination appends.", 400)
	}
	return nil
}
func changedQueue(queue []int64, action string, r QueueChange) ([]int64, error) {
	if action == "reorder" {
		selected := make(map[int64]bool, len(r.Order))
		for _, number := range r.Order {
			if !slices.Contains(queue, number) {
				return nil, core.Fail("review_not_configured", "Every reordered PR must be enrolled in the configured queue.", 409)
			}
			selected[number] = true
		}
		out := slices.Clone(queue)
		next := 0
		for i, number := range queue {
			if selected[number] {
				out[i] = r.Order[next]
				next++
			}
		}
		return out, nil
	}
	index := slices.Index(queue, r.PullNumber)
	if action == "restore" && index >= 0 && r.Before == nil && r.After == nil && r.Position == "" {
		return slices.Clone(queue), nil
	}
	if action == "add" && index >= 0 {
		return nil, core.Fail("review_queue_duplicate", "This PR is already enrolled; use queue move to change its position.", 409)
	}
	if (action == "move" || action == "remove") && index < 0 {
		return nil, core.Fail("review_not_configured", "This PR is not enrolled; use queue add first.", 409)
	}
	if (action == "add" || action == "restore" && index < 0) && len(queue) >= 100 {
		return nil, core.Fail("review_queue_full", "The configured queue already contains 100 PRs; retain completed history and deliberately update scheduling before adding another.", 409)
	}
	out := slices.Clone(queue)
	if index >= 0 {
		out = slices.Delete(out, index, index+1)
	}
	if action == "remove" {
		return out, nil
	}
	destination := len(out)
	if r.Position == "first" {
		destination = 0
	}
	for _, a := range []struct {
		n     *int64
		after bool
	}{{r.Before, false}, {r.After, true}} {
		if a.n != nil {
			destination = slices.Index(out, *a.n)
			if destination < 0 {
				return nil, core.Fail("review_queue_anchor_missing", "The destination PR is not in the configured queue; read its current order.", 409)
			}
			if a.after {
				destination++
			}
		}
	}
	return slices.Insert(out, destination, r.PullNumber), nil
}
func (e *Engine) ChangeQueue(ctx context.Context, scope core.Scope, key, action string, r QueueChange) (json.RawMessage, error) {
	if err := validateQueueChange(action, r); err != nil {
		return nil, err
	}
	if err := validateQueueAddSettings(action, r); err != nil {
		return nil, err
	}
	var cancelled []string
	result, err := e.store.Mutate(ctx, scope, core.Mutation{Operation: "reviews.queue." + action, Target: "configuration", Key: key, Request: r}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		allowed, err := actorAllowed(ctx, tx, scope.ProjectID, scope.PrincipalID, scope.WorkerID)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, core.Fail("forbidden", "Project write access is required to change its queue.", 403)
		}
		previous, revision, err := readConfiguration(ctx, tx, scope.ProjectID)
		if err != nil {
			return nil, err
		}
		if revision != r.ExpectedConfigurationRevision {
			return nil, configurationRevisionConflict(revision)
		}
		if action == "remove" {
			var operation string
			err := tx.QueryRowContext(ctx, `SELECT id FROM review_operations WHERE project_id=? AND pull_number=? AND state NOT IN ('completed','held','failed','cancelled','rate_limited') ORDER BY created_at,id LIMIT 1`, scope.ProjectID, r.PullNumber).Scan(&operation)
			if err == nil {
				return nil, &core.Error{Code: "review_queue_operation_pending", Message: "This PR has a pending review operation; removal does not cancel it.", Status: 409, Details: map[string]string{"operation_id": operation}}
			}
			if err != sql.ErrNoRows {
				return nil, err
			}
		}
		baseQueue := previous.Queue
		if (action == "add" || action == "restore") && len(baseQueue) >= 100 && !slices.Contains(baseQueue, r.PullNumber) {
			baseQueue, err = compactMergedQueue(ctx, tx, scope.ProjectID, previous, r.Before, r.After)
			if err != nil {
				return nil, err
			}
		}
		queue, err := changedQueue(baseQueue, action, r)
		if err != nil {
			return nil, err
		}
		if action != "restore" && action != "reorder" && slices.Equal(queue, previous.Queue) {
			return Receipt{ID: scope.ProjectID, State: "unchanged", Revision: revision}, nil
		}
		next := previous
		next.Queue = queue
		next.ExpectedRevision = &revision
		// Planning preserves a configured capability even when temporarily unavailable.
		if err := validateConfigurationShape(next); err != nil {
			return nil, err
		}
		var restore int64
		var order []int64
		if action == "restore" {
			restore = r.PullNumber
		}
		if action == "reorder" {
			order = r.Order
		}
		receipt, err := e.persistConfiguration(ctx, tx, scope, previous, next, revision, restore, order)
		if err == nil && action == "remove" {
			err = reviews.RetireExecutionPull(ctx, tx, scope, r.PullNumber, r.Reason)
		}
		if err == nil && action == "add" {
			cancelled, err = e.applyQueueAddSettings(ctx, tx, scope, r)
		}
		if err == nil && action == "add" {
			receipt.ReviewSize = reviews.ReceiptReviewSize(ctx, tx, scope.ProjectID, r.PullNumber, "")
		}
		return receipt, err
	})
	if err == nil {
		e.notifyClosedRoundQueue(cancelled)
	}
	return result, err
}
func (e *Engine) changeQueueHTTP(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := e.store.Scope(r, "write")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		if _, err = core.QueryKeys(r, "validation_failed"); err != nil {
			core.WriteError(w, err)
			return
		}
		var raw json.RawMessage
		if err = core.ReadJSON(w, r, &raw); err != nil {
			core.WriteError(w, err)
			return
		}
		var request QueueChange
		var fields map[string]json.RawMessage
		if strictjson.Decode(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil || fields == nil {
			core.WriteError(w, invalid())
			return
		}
		if action == "restore" || action == "reorder" {
			for field := range fields {
				allowed := field == "expected_configuration_revision"
				if action == "restore" {
					allowed = allowed || field == "pull_number" || field == "before" || field == "after" || field == "position"
				} else {
					allowed = allowed || field == "order"
				}
				if !allowed {
					core.WriteError(w, invalid())
					return
				}
			}
		}
		for _, value := range fields {
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				core.WriteError(w, invalid())
				return
			}
		}
		key, err := core.IdempotencyKey(r, "idempotency_key_required")
		if err != nil {
			core.WriteError(w, err)
			return
		}
		receipt, err := e.ChangeQueue(r.Context(), scope, key, action, request)
		if err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusCreated, receipt)
	}
}
