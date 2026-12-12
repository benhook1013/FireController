package reviewexec

import (
	"errors"

	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

// This shape exists only to validate immutable pre-removal policy history and
// upgrade its current revision. It is never accepted by the policy API.
type legacyPolicy struct {
	RequiredChannels []string `json:"required_channels"`
	PausedChannels   []string `json:"paused_channels"`
	MaxReviewFiles   int64    `json:"max_review_files"`
}

func decodeRetainedPolicy(body string) (Policy, []string, error) {
	if len(body) > 1024 {
		return Policy{}, nil, errors.New("invalid retained policy")
	}
	var current Policy
	if strictjson.Decode([]byte(body), &current) == nil && validPolicy(current) {
		return current, nil, nil
	}
	var old legacyPolicy
	if strictjson.Decode([]byte(body), &old) != nil || old.PausedChannels == nil || len(old.PausedChannels) > 2 {
		return Policy{}, nil, errors.New("invalid retained policy")
	}
	current = Policy{RequiredChannels: old.RequiredChannels, MaxReviewFiles: old.MaxReviewFiles}
	if !validPolicy(current) {
		return Policy{}, nil, errors.New("invalid retained policy")
	}
	seen := map[string]bool{}
	for _, channel := range old.PausedChannels {
		if !validChannel(channel) || seen[channel] {
			return Policy{}, nil, errors.New("invalid retained policy")
		}
		seen[channel] = true
	}
	return current, old.PausedChannels, nil
}
