package client

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"

	"github.com/benhook1013/FireController/internal/reviewsize"
)

type ReviewQueueChange struct {
	ExpectedConfigurationRevision int64   `json:"expected_configuration_revision"`
	PullNumber                    int64   `json:"pull_number,omitempty"`
	Before                        *int64  `json:"before,omitempty"`
	After                         *int64  `json:"after,omitempty"`
	Position                      string  `json:"position,omitempty"`
	Reason                        string  `json:"reason,omitempty"`
	Order                         []int64 `json:"order,omitempty"`
	// Add only: optional enrollment settings applied in the same transaction.
	ReviewClosed bool                           `json:"review_closed,omitempty"`
	Rounds       map[string]ReviewQueueAddRound `json:"rounds,omitempty"`
}

// ReviewQueueAddRound selects one channel's initial rounds at enqueue.
// Minimum and maximum count additional rounds (minimum defaults to zero).
type ReviewQueueAddRound struct {
	Minimum *int64 `json:"minimum,omitempty"`
	Maximum *int64 `json:"maximum,omitempty"`
	Taper   *int64 `json:"taper,omitempty"`
	Closed  bool   `json:"closed,omitempty"`
}

func validQueueAddSettings(action string, r ReviewQueueChange) bool {
	if action != "add" {
		return !r.ReviewClosed && r.Rounds == nil
	}
	if r.Rounds == nil {
		return true
	}
	if len(r.Rounds) == 0 {
		return false
	}
	for channel, round := range r.Rounds {
		if !oneReviewOf(channel, "hosted", "cli") || round.Minimum != nil && round.Maximum == nil || round.Maximum == nil && round.Taper == nil && !round.Closed {
			return false
		}
		if round.Maximum != nil {
			minimum := int64(0)
			if round.Minimum != nil {
				minimum = *round.Minimum
			}
			if minimum < 0 || *round.Maximum < 1 || *round.Maximum > 1000 || minimum > *round.Maximum {
				return false
			}
		}
		if round.Taper != nil && (*round.Taper < 1 || *round.Taper > 1000) {
			return false
		}
	}
	return true
}

func ValidateReviewQueueChange(action string, r ReviewQueueChange) error {
	if !oneReviewOf(action, "add", "move", "remove", "restore", "reorder") || r.ExpectedConfigurationRevision < 1 || r.ExpectedConfigurationRevision == math.MaxInt64 || !validQueueAddSettings(action, r) {
		return mutationValidation()
	}
	if action == "reorder" {
		if r.PullNumber != 0 || r.Before != nil || r.After != nil || r.Position != "" || r.Reason != "" || len(r.Order) < 2 || len(r.Order) > 100 {
			return mutationValidation()
		}
		seen := make(map[int64]bool, len(r.Order))
		for _, number := range r.Order {
			if !validPullNumber(number) || seen[number] {
				return mutationValidation()
			}
			seen[number] = true
		}
		return nil
	}
	if !validPullNumber(r.PullNumber) || r.Order != nil {
		return mutationValidation()
	}
	if action == "remove" {
		if !oneReviewOf(r.Reason, "superseded", "defunct") || r.Before != nil || r.After != nil || r.Position != "" {
			return mutationValidation()
		}
		return nil
	}
	if r.Reason != "" {
		return mutationValidation()
	}
	n := 0
	for _, anchor := range []*int64{r.Before, r.After} {
		if anchor != nil {
			n++
			if !validPullNumber(*anchor) || *anchor == r.PullNumber {
				return mutationValidation()
			}
		}
	}
	if r.Position != "" {
		n++
		if !oneReviewOf(r.Position, "first", "last") {
			return mutationValidation()
		}
	}
	if n > 1 || action == "move" && n != 1 {
		return mutationValidation()
	}
	return nil
}
func (c *Client) ChangeReviewQueue(ctx context.Context, action, key string, r ReviewQueueChange) (ReviewRequestReceipt, error) {
	var out ReviewRequestReceipt
	if !validMutationKey(key) {
		return out, mutationValidation()
	}
	if err := ValidateReviewQueueChange(action, r); err != nil {
		return out, err
	}
	body, err := json.Marshal(r)
	if err != nil {
		return out, mutationValidation()
	}
	if err = c.requestBounded(ctx, http.MethodPost, c.projectPath("reviews", "execution", "queue", action), nil, true, key, body, http.StatusCreated, true, &out, 16<<10, decodeReviewResponse); err != nil {
		return ReviewRequestReceipt{}, queueChangeError(err)
	}
	want := r.ExpectedConfigurationRevision + 1
	if out.State == "unchanged" {
		want = r.ExpectedConfigurationRevision
	}
	if out.ReviewSize != nil && !reviewsize.Valid(*out.ReviewSize, r.PullNumber) {
		return ReviewRequestReceipt{}, unknownMutation("invalid_response", "The queue sizing information could not be verified; preserve the original action key.", http.StatusCreated)
	}
	if out.ID != c.identity.ProjectID || out.Revision != want || !oneReviewOf(out.State, "configured", "unchanged") || (action == "add" || action == "restore") && out.State == "unchanged" {
		return ReviewRequestReceipt{}, unknownMutation("invalid_response", "The queue-change receipt was invalid; recover the original action with its same arguments, key and binding.", http.StatusCreated)
	}
	return out, nil
}

// Known queue refusals describe the smallest useful local action; they are not
// evidence that a verified profile or credential is wrong.
func queueChangeError(err error) error {
	var e *Error
	if !errors.As(err, &e) || e.OutcomeUnknown {
		return err
	}
	switch e.Code {
	case "review_queue_duplicate":
		e.Message = "This PR is already in the configured queue."
		e.Action = "Use reviews queue-move (MCP review_queue_move) with the current configuration revision if its position should change. No queue change was made."
	case "review_queue_anchor_missing":
		e.Message = "The selected destination PR is not in the configured queue."
		e.Action = "Read reviews execution (MCP review_execution_read), then select an existing before/after anchor or first/last with its current revision. No queue change was made."
	case "review_queue_full":
		e.Message = "The configured scheduling queue already contains 100 PRs."
		e.Action = "Deliberately remove a defunct or superseded PR with reviews queue-remove (MCP review_queue_remove) before adding another; retain completed review history. No queue change was made."
	case "review_queue_operation_pending":
		e.Message = "This PR has a pending review operation; queue removal does not cancel it."
		e.Action = "Read the retained operation identified by operation_id and let it finish or use its supported deliberate recovery. Then retry removal with the current configuration revision and a new key. No queue change was made."
	case "review_queue_merged":
		e.Message = "Ordinary merged PRs stay in completed queue history."
		e.Action = "Only for an actually absorbed or superseded merged carrier, use reason=superseded with the current configuration revision and an explicit key. This retires its queue entry and preserves all history. Otherwise retain the merged PR. No queue change was made."
	case "review_queue_target_missing":
		e.Message = "The selected PR has no visible queue entry to retire."
		e.Action = "Read the current configured queue and retained history before selecting a removal target. No queue change was made."
	case "review_target_retired":
		e.Message = "This PR was explicitly retired."
		e.Action = "Use reviews queue-restore (MCP review_queue_restore) for deliberate reactivation with the current configuration revision and an explicit key. Retained review history is preserved; no queue change was made."
	case "review_target_not_retired":
		e.Message = "This PR is not explicitly retired."
		e.Action = "Read reviews execution (MCP review_execution_read). Use ordinary reviews queue-add (MCP review_queue_add) if it is missing, or reviews queue-move (MCP review_queue_move) to change an enrolled PR's position, with the current configuration revision and an explicit key. No queue change was made."
	case "review_not_configured":
		e.Message = "The selected PR is not enrolled in the configured queue."
		e.Action = "Read reviews execution (MCP review_execution_read). Use reviews queue-add (MCP review_queue_add) for the intended missing PR with that current revision and an explicit key. No queue change was made."
	case "reviews_unconfigured":
		e.Message = "This project has no execution configuration yet."
		e.Action = "Complete initial project execution setup with the operator, then use the ordinary queue tools. No queue change was made; switching worker identity is unnecessary."
	}
	return e
}
