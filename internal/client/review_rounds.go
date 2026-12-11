package client

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ReviewRoundControl is the scoped retained allowance and progress for one channel.
type ReviewRoundControl struct {
	// State is the one lane verdict agents should read instead of combining
	// closed, tapered and the counters; StateDetail says it in the web UI's
	// words. Derived by the client from the fields below, never sent.
	State            string `json:"state,omitempty"`
	StateDetail      string `json:"state_detail,omitempty"`
	ProjectID        string `json:"project_id"`
	PullNumber       int64  `json:"pull_number"`
	Channel          string `json:"channel"`
	Configured       bool   `json:"configured"`
	Revision         int64  `json:"revision"`
	Epoch            int64  `json:"epoch"`
	Closed           bool   `json:"closed"`
	Minimum          int64  `json:"minimum"`
	Maximum          int64  `json:"maximum"`
	MaximumUnbounded bool   `json:"maximum_unbounded,omitempty"`
	Taper            int64  `json:"taper"`
	Used             int64  `json:"used"`
	Dry              int64  `json:"dry"`
	Tapered          bool   `json:"tapered"`
	ActorID          string `json:"actor_id"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	InitialDry       int64  `json:"initial_dry,omitempty"`
	InitiallyTapered bool   `json:"initially_tapered,omitempty"`
	OriginSource     string `json:"origin_source,omitempty"`
	OriginKey        string `json:"origin_key,omitempty"`
	OriginSHA256     string `json:"origin_sha256,omitempty"`
	// Pending counts rounds queued, running or awaiting adjudication. They
	// already hold a round, so "more allowed" counts beyond them.
	Pending int64 `json:"pending,omitempty"`
}

// Lane states, in the web UI's precedence (webapp/src/review-progress.ts
// roundProgressStop): a met clean streak or used-up rounds is reported even
// when a manual close is also recorded.
const (
	RoundStateNotConfigured  = "not_configured"
	RoundStateOpen           = "open"
	RoundStateCleanStreakMet = "clean_streak_met"
	RoundStateRoundsUsedUp   = "rounds_used_up"
	RoundStateClosed         = "closed"
)

func (r *ReviewRoundControl) derive() {
	switch {
	case !r.Configured:
		r.State, r.StateDetail = RoundStateNotConfigured, "No round limit set for this lane."
	case r.Tapered:
		r.State, r.StateDetail = RoundStateCleanStreakMet, fmt.Sprintf("Clean streak met (target %d reviews in a row with no accepted findings). No more reviews; set more rounds or raise the target to continue.", r.Taper)
	case !r.MaximumUnbounded && r.Used >= r.Maximum:
		r.State, r.StateDetail = RoundStateRoundsUsedUp, fmt.Sprintf("Rounds used up (your limit): %d of %d used. No more reviews; set more rounds to continue.", r.Used, r.Maximum)
	case r.Closed:
		r.State, r.StateDetail = RoundStateClosed, "Closed manually. No more reviews; set rounds to reopen this lane."
	case r.MaximumUnbounded:
		r.State, r.StateDetail = RoundStateOpen, fmt.Sprintf("Open: %d used%s, no maximum.", r.Used, r.heldText())
	default:
		r.State, r.StateDetail = RoundStateOpen, fmt.Sprintf("Open: %d of %d used%s, %d more allowed.", r.Used, r.Maximum, r.heldText(), max(r.Maximum-r.Used-r.Pending, 0))
	}
}

func (r *ReviewRoundControl) heldText() string {
	if r.Pending == 0 {
		return ""
	}
	return fmt.Sprintf(" and %d pending", r.Pending)
}

type ConfigureReviewRoundControlRequest struct {
	ExpectedRevision *int64 `json:"expected_revision"`
	Action           string `json:"action"`
	Minimum          *int64 `json:"minimum,omitempty"`
	Maximum          *int64 `json:"maximum,omitempty"`
	Taper            *int64 `json:"taper,omitempty"`
}

type ReviewRoundControlReceipt struct {
	PullNumber int64  `json:"pull_number"`
	Channel    string `json:"channel"`
	Revision   int64  `json:"revision"`
	Epoch      int64  `json:"epoch"`
	Outcome    string `json:"outcome"`
	// Grants echo the lifetime limits: completed plus pending plus the
	// requested bounds (a zero minimum requires nothing beyond completed).
	Completed    int64  `json:"completed,omitempty"`
	Pending      int64  `json:"pending,omitempty"`
	MinimumTotal int64  `json:"minimum_total,omitempty"`
	MaximumTotal int64  `json:"maximum_total,omitempty"`
	Summary      string `json:"summary,omitempty"`
}

func ValidateReviewRoundControlRequest(r ConfigureReviewRoundControlRequest) error {
	if r.ExpectedRevision == nil || *r.ExpectedRevision < 0 || *r.ExpectedRevision == math.MaxInt64 {
		return mutationValidation()
	}
	switch r.Action {
	case "grant":
		if r.Taper != nil || r.Minimum == nil || r.Maximum == nil || *r.Maximum < 1 || *r.Maximum > 1000 || *r.Minimum < 0 || *r.Minimum > *r.Maximum {
			return mutationValidation()
		}
	case "close":
		if r.Minimum != nil || r.Maximum != nil || r.Taper != nil {
			return mutationValidation()
		}
	case "taper":
		if r.Minimum != nil || r.Maximum != nil || r.Taper == nil || *r.Taper < 1 || *r.Taper > 1000 {
			return mutationValidation()
		}
	default:
		return mutationValidation()
	}
	return nil
}

func (c *Client) ReviewRoundControl(ctx context.Context, pull int64, channel string) (ReviewRoundControl, error) {
	var result ReviewRoundControl
	if !validPullNumber(pull) || !oneReviewOf(channel, "cli", "hosted") {
		return result, validation()
	}
	if err := c.requestBounded(ctx, http.MethodGet, c.projectPath("reviews", "rounds", strconv.FormatInt(pull, 10), channel), nil, true, "", nil, http.StatusOK, false, &result, 64<<10, decodeReviewResponse); err != nil {
		return ReviewRoundControl{}, err
	}
	result.State, result.StateDetail = "", ""
	if !c.validRoundControl(result, pull, channel) {
		return ReviewRoundControl{}, invalidResponse()
	}
	result.derive()
	return result, nil
}

func (c *Client) validRoundControl(r ReviewRoundControl, pull int64, channel string) bool {
	if r.ProjectID != c.identity.ProjectID || r.PullNumber != pull || r.Channel != channel {
		return false
	}
	if !r.Configured {
		return r == (ReviewRoundControl{ProjectID: r.ProjectID, PullNumber: pull, Channel: channel})
	}
	if r.Taper < 1 || r.Taper > 1000 {
		return false
	}
	origin := r.OriginSource != "" || r.OriginKey != "" || r.OriginSHA256 != ""
	maximumMinimum := int64(1)
	if origin {
		text := func(s string) bool {
			return s != "" && s == strings.TrimSpace(s) && len(s) <= 200 && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
		}
		if !text(r.OriginSource) || !text(r.OriginKey) || !controlHex(r.OriginSHA256, 64) || r.InitialDry < 0 || r.InitialDry > 1000 {
			return false
		}
		maximumMinimum = 0
	} else if r.MaximumUnbounded || r.InitialDry != 0 || r.InitiallyTapered {
		return false
	}
	return r.Revision >= 1 && r.Epoch >= 1 && r.Epoch <= r.Revision && r.Minimum >= 0 && r.Used >= 0 && r.Used <= 9007199254740991 && r.Dry >= 0 && r.Dry <= 9007199254740991 && r.Pending >= 0 && r.Dry <= r.Used+r.InitialDry && (r.MaximumUnbounded && r.Maximum == 0 && r.Minimum <= 9007199254740991 || !r.MaximumUnbounded && r.Maximum >= maximumMinimum && r.Maximum <= 9007199254740991 && r.Minimum <= r.Maximum && r.Used <= r.Maximum) && (!r.Tapered || r.Used >= r.Minimum && (r.InitiallyTapered || r.Dry >= r.Taper)) && validID(r.ActorID) && controlTime(r.CreatedAt) && controlTime(r.UpdatedAt)
}

func (c *Client) ConfigureReviewRoundControl(ctx context.Context, pull int64, channel, key string, input ConfigureReviewRoundControlRequest) (ReviewRoundControlReceipt, error) {
	var result ReviewRoundControlReceipt
	if !validPullNumber(pull) || !oneReviewOf(channel, "cli", "hosted") || !validMutationKey(key) {
		return result, mutationValidation()
	}
	if err := ValidateReviewRoundControlRequest(input); err != nil {
		return result, err
	}
	body, err := json.Marshal(input)
	if err != nil {
		return result, mutationValidation()
	}
	if err = c.requestBounded(ctx, http.MethodPost, c.projectPath("reviews", "rounds", strconv.FormatInt(pull, 10), channel), nil, true, key, body, http.StatusOK, true, &result, 64<<10, decodeReviewResponse); err != nil {
		return ReviewRoundControlReceipt{}, err
	}
	outcome := "granted"
	if input.Action == "close" {
		outcome = "closed"
	} else if input.Action == "taper" {
		outcome = "taper_updated"
	}
	validRevision := result.Revision == *input.ExpectedRevision+1 || input.Action == "taper" && result.Revision == *input.ExpectedRevision
	if result.PullNumber != pull || result.Channel != channel || !validRevision || result.Epoch < 1 || result.Epoch > result.Revision || result.Outcome != outcome || !validGrantTotals(result, input) {
		return ReviewRoundControlReceipt{}, unknownMutation("invalid_response", "The round-control receipt was invalid; its outcome is unknown.", http.StatusOK)
	}
	return result, nil
}

// validGrantTotals accepts receipts without totals (older servers and
// retained replays) but rejects totals that do not add up.
func validGrantTotals(r ReviewRoundControlReceipt, input ConfigureReviewRoundControlRequest) bool {
	// A grant's maximum is at least one, so a zero total means none was sent.
	if r.MaximumTotal == 0 {
		return r.Completed == 0 && r.MinimumTotal == 0 && r.Summary == ""
	}
	low := r.Completed
	if *input.Minimum > 0 {
		low = r.Completed + r.Pending + *input.Minimum
	}
	return input.Action == "grant" && r.Completed >= 0 && r.Pending >= 0 && r.MinimumTotal == low && r.MaximumTotal == r.Completed+r.Pending+*input.Maximum && len(r.Summary) <= 512
}
