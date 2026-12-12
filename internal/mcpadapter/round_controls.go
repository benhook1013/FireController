package mcpadapter

import (
	"encoding/json"
	"math"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

func roundControlArguments(name string, data json.RawMessage) (arguments, error) {
	var args arguments
	var in struct {
		PullNumber       *int64 `json:"pull_number"`
		Channel          string `json:"channel"`
		Key              string `json:"idempotency_key,omitempty"`
		ExpectedRevision *int64 `json:"expected_revision,omitempty"`
		Action           string `json:"action,omitempty"`
		Minimum          *int64 `json:"minimum,omitempty"`
		Maximum          *int64 `json:"maximum,omitempty"`
		Taper            *int64 `json:"taper,omitempty"`
	}
	if strictjson.Decode(data, &in) != nil || in.PullNumber == nil || *in.PullNumber < 1 || *in.PullNumber > 2147483647 || (in.Channel != "hosted" && in.Channel != "cli") {
		return args, invalidArguments()
	}
	args.pullNumber, args.roundChannel = *in.PullNumber, in.Channel
	if name == "review_rounds_read" {
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) != nil || len(fields) != 2 {
			return arguments{}, invalidArguments()
		}
		return args, nil
	}
	args.key = in.Key
	args.roundControl = client.ConfigureReviewRoundControlRequest{ExpectedRevision: in.ExpectedRevision, Action: in.Action, Minimum: in.Minimum, Maximum: in.Maximum, Taper: in.Taper}
	if !validKey(in.Key) || client.ValidateReviewRoundControlRequest(args.roundControl) != nil {
		return arguments{}, invalidArguments()
	}
	return args, nil
}

func roundControlDefinitions() []definition {
	pull := map[string]any{"type": "integer", "minimum": 1, "maximum": 2147483647}
	channel := map[string]any{"type": "string", "enum": []string{"hosted", "cli"}}
	schema := func(properties map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	return []definition{
		{"review_rounds_read", "Read one PR/channel's round allowance. Read state first, never closed or the counters alone: open (more reviews allowed), rounds_used_up, clean_streak_met or closed (no more reviews until rounds are set), not_configured (no limit set); state_detail says it in the web UI's words. No provider work or merge-readiness verdict.", schema(map[string]any{"pull_number": pull, "channel": channel}, "pull_number", "channel")},
		{"review_rounds_configure", "Set a PR channel's remaining rounds, close it or change its taper threshold. Grant minimum and maximum are more rounds beyond the rounds already completed or pending (queued, running or awaiting adjudication; read used and pending with review_rounds_read), never lifetime totals: with 19 completed and 1 pending, maximum 13 makes the lifetime cap 33. A grant replaces the previous limits, so it can raise or lower them, never below work pending. The receipt echoes completed, pending, minimum_total and maximum_total. Requires project write permission, the current revision and an explicit retained idempotency key. Every grant reopens discovery, preserving the earned streak and requested bounds; the next eligible completion evaluates taper again. Grant requires minimum and maximum; close omits both. Taper requires taper (1-1000) and omits bounds, preserving grants, streak, epoch and explicit closure. No provider dispatch or automatic retry.", schema(map[string]any{"pull_number": pull, "channel": channel, "expected_revision": map[string]any{"type": "integer", "minimum": 0, "maximum": int64(math.MaxInt64 - 1)}, "idempotency_key": map[string]any{"type": "string", "minLength": 1, "maxLength": 128}, "action": map[string]any{"type": "string", "enum": []string{"grant", "close", "taper"}}, "minimum": map[string]any{"type": "integer", "minimum": 0, "maximum": 1000, "description": "Grant only: more rounds required beyond those completed or pending; not a lifetime total. 0 requires nothing more and keeps the lifetime minimum at the completed count."}, "maximum": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000, "description": "Grant only: more rounds allowed beyond those completed or pending; not a lifetime total. Lifetime cap = completed + pending + maximum."}, "taper": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000}}, "pull_number", "channel", "expected_revision", "idempotency_key", "action")},
	}
}
