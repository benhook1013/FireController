package mcpadapter

import (
	"bytes"
	"encoding/json"
	"math"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

func reviewSchedulingWrite(name string) bool {
	return name == "review_scheduling_configure" || name == "review_pull_scheduling_update"
}

func reviewSchedulingTool(name string) bool {
	return name == "review_selection_decision_history" || name == "review_lane_diagnostic" || reviewSchedulingWrite(name) || name == "review_scheduling_read" || name == "review_pull_scheduling_read"
}

func reviewSchedulingArguments(name string, raw json.RawMessage) (arguments, error) {
	var args arguments
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(raw) > 4096 || len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return args, invalidArguments()
	}
	if name == "review_selection_decision_history" {
		var wire struct {
			Channel string `json:"channel"`
			Before  *int64 `json:"before,omitempty"`
			Limit   *int   `json:"limit,omitempty"`
		}
		if strictjson.Decode(raw, &wire) != nil || (wire.Channel != "cli" && wire.Channel != "hosted") {
			return args, invalidArguments()
		}
		args.roundChannel = wire.Channel
		args.limit = 50
		if wire.Before != nil {
			if *wire.Before < 1 {
				return args, invalidArguments()
			}
			args.decisionBefore = *wire.Before
		}
		if wire.Limit != nil {
			if *wire.Limit < 1 || *wire.Limit > 100 {
				return args, invalidArguments()
			}
			args.limit = *wire.Limit
		}
		return args, nil
	}
	if name == "review_lane_diagnostic" {
		var wire struct {
			Channel string `json:"channel"`
		}
		if strictjson.Decode(raw, &wire) != nil || (wire.Channel != "cli" && wire.Channel != "hosted") {
			return args, invalidArguments()
		}
		args.roundChannel = wire.Channel
		return args, nil
	}
	if name == "review_scheduling_read" {
		var empty struct{}
		if strictjson.Decode(raw, &empty) != nil {
			return args, invalidArguments()
		}
		return args, nil
	}
	if name == "review_pull_scheduling_read" {
		var wire struct {
			PullNumber int64 `json:"pull_number"`
		}
		if strictjson.Decode(raw, &wire) != nil || wire.PullNumber < 1 || wire.PullNumber > 2147483647 {
			return args, invalidArguments()
		}
		args.pullNumber = wire.PullNumber
		return args, nil
	}
	if name == "review_scheduling_configure" {
		var wire struct {
			Revision *int64 `json:"expected_revision"`
			Enabled  *bool  `json:"automatic_hosted"`
			CLI      *bool  `json:"automatic_cli,omitempty"`
			Key      string `json:"idempotency_key"`
		}
		if strictjson.Decode(raw, &wire) != nil || wire.Revision == nil || wire.Enabled == nil || !client.ValidMutationKey(wire.Key) {
			return args, invalidArguments()
		}
		var present map[string]json.RawMessage
		if json.Unmarshal(raw, &present) != nil || present["automatic_cli"] != nil && wire.CLI == nil {
			return args, invalidArguments()
		}
		args.key = wire.Key
		args.reviewScheduling = client.ConfigureReviewSchedulingRequest{ExpectedRevision: *wire.Revision, AutomaticHosted: *wire.Enabled, AutomaticCLI: wire.CLI}
		if client.ValidateConfigureReviewScheduling(args.reviewScheduling) != nil {
			return arguments{}, invalidArguments()
		}
		return args, nil
	}
	var wire struct {
		PullNumber int64   `json:"pull_number"`
		Revision   *int64  `json:"expected_revision"`
		Paused     *bool   `json:"paused"`
		Reason     *string `json:"reason,omitempty"`
		Key        string  `json:"idempotency_key"`
	}
	if name != "review_pull_scheduling_update" || strictjson.Decode(raw, &wire) != nil || wire.Revision == nil || wire.Paused == nil || !client.ValidMutationKey(wire.Key) {
		return args, invalidArguments()
	}
	var present map[string]json.RawMessage
	if json.Unmarshal(raw, &present) != nil || present["reason"] != nil && (wire.Reason == nil || !*wire.Paused) {
		return args, invalidArguments()
	}
	args.key, args.pullNumber = wire.Key, wire.PullNumber
	args.reviewPullScheduling = client.ConfigureReviewPullSchedulingRequest{ExpectedRevision: *wire.Revision, Paused: *wire.Paused}
	if wire.Reason != nil {
		args.reviewPullScheduling.Reason = *wire.Reason
	}
	if client.ValidateConfigureReviewPullScheduling(args.pullNumber, args.reviewPullScheduling) != nil {
		return arguments{}, invalidArguments()
	}
	return args, nil
}

func reviewSchedulingDefinitions() []definition {
	object := func(properties map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "additionalProperties": false, "properties": properties, "required": required}
	}
	revision := map[string]any{"type": "integer", "minimum": 0, "maximum": int64(math.MaxInt64 - 1)}
	pull := map[string]any{"type": "integer", "minimum": 1, "maximum": 2147483647}
	key := map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[!-~]([ -~]{0,126}[!-~])?$", "description": "One to 128 printable ASCII bytes with no leading or trailing space. Retain the original key with the exact request after an unknown outcome."}
	pullUpdate := object(map[string]any{"pull_number": pull, "expected_revision": revision, "paused": map[string]any{"type": "boolean"}, "reason": map[string]any{"type": "string", "maxLength": 256, "description": "Optional non-control text limited to 256 UTF-8 bytes; omit on resume."}, "idempotency_key": key}, "pull_number", "expected_revision", "paused", "idempotency_key")
	pullUpdate["if"] = map[string]any{"properties": map[string]any{"paused": map[string]any{"const": false}}}
	pullUpdate["then"] = map[string]any{"not": map[string]any{"required": []string{"reason"}}}
	return []definition{
		{"review_selection_decision_history", "Read bounded actual scheduler decisions for this project/channel, including candidate heads/outcomes/reasons and selected PR, with condensed repeat counts. Last50 retained entries;7days/256 per lane. Missing history is not proof no decisions occurred. Provider-free read; does not affect live diagnostics or admission.", object(map[string]any{"channel": map[string]any{"type": "string", "enum": []string{"cli", "hosted"}}, "before": map[string]any{"type": "integer", "minimum": 1}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}}, "channel")},
		{"review_lane_diagnostic", "Read every configured PR in one channel against retained source facts and current local evidence/dependency policy. Includes source time/completeness and exact blocking parent. Provider-free and read-only; locally_ready is NOT fresh admission or a promise of dispatch; a locally_ready row's selection is automatic (automatic scheduling will pick it), retained (an earlier automatic selection already used this PR state) or manual (automatic reviews are off for the lane). No new selection, retry, provider call, cap or control change.", object(map[string]any{"channel": map[string]any{"type": "string", "enum": []string{"cli", "hosted"}}}, "channel")},
		{"review_scheduling_read", "Read this project's automatic Hosted and CLI settings and current queued PR pauses in one provider-free call. No settings, review or allowance changes. See docs/review-scheduling.md.", object(map[string]any{})},
		{"review_scheduling_configure", "Configure future automatic Hosted or CLI review requests. Requires project write access and retains source, obligation, round and provider guards. Both default off. Optional automatic_cli preserves the current CLI setting when omitted. Existing grants and taper apply; no automatic adjudication or grant increase. Enabling retains this connection's current credential and active bound worker; withdrawn authority stops new automatic actions. This setting can authorize asynchronous provider work. Current revision and explicit key required; no automatic mutation retry. See docs/review-scheduling.md.", object(map[string]any{"expected_revision": revision, "automatic_hosted": map[string]any{"type": "boolean"}, "automatic_cli": map[string]any{"type": "boolean", "description": "Optional CLI opt-in; omission preserves the current setting."}, "idempotency_key": key}, "expected_revision", "automatic_hosted", "idempotency_key")},
		{"review_pull_scheduling_read", "Read one PR's temporary scheduling pause before or after an intent exists. Does not change Draft, grant, taper, closure or active provider work.", object(map[string]any{"pull_number": pull}, "pull_number")},
		{"review_pull_scheduling_update", "Pause or resume new and undispatched reviews for one PR, including automatic Hosted and CLI selection. Requires project write access. Does not cancel already-issued reviews or stop collecting results, change round credit or clear a separate operation pause. Retain current revision/key; reason is optional plain text only while paused and must be omitted on resume. See docs/review-scheduling.md.", pullUpdate},
	}
}
