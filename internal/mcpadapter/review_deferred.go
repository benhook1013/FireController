package mcpadapter

import (
	"encoding/json"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

func reviewDeferredArguments(raw json.RawMessage) (arguments, error) {
	var args arguments
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if len(raw) > 8192 || strictjson.Decode(raw, &args.reviewDeferred) != nil || client.ValidateReviewDeferredOptions(args.reviewDeferred) != nil {
		return args, invalidArguments()
	}
	return args, nil
}

func reviewDeferredDefinition() definition {
	return definition{"review_deferred_list", "List this project's current deferred findings, newest decision first: valid findings decided as not worth fixing now, across native, Hosted, Subagent and routed decisions. Optional pull_number selects one PR (source or routed receiver). Provider-free read. To collect one, re-decide it as accepted (review_finding_decide / review_route_decide) and record its fix; it then leaves the list.", map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"pull_number": map[string]any{"type": "integer", "minimum": 1, "maximum": 2147483647},
		"limit":       map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 50},
		"cursor":      map[string]any{"type": "string", "minLength": 1, "maxLength": 4096},
	}}}
}
