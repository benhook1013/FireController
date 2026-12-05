package client

import (
	"context"
	"net/http"
	"strings"
)

// WakeLocation is where a worker's agent last said it lives, read by a local
// wake helper. Revision 0 means no claim yet.
type WakeLocation struct {
	WorkerID  string `json:"worker_id"`
	Revision  int64  `json:"revision"`
	Kind      string `json:"kind,omitempty"`
	Host      string `json:"host,omitempty"`
	Target    string `json:"target,omitempty"`
	ClaimedAt string `json:"claimed_at,omitempty"`
}

// WakeLocationClaim names a Codex or Claude Code chat on a machine, or a
// claude.ai routine (kind "routine", target trig_..., no host).
type WakeLocationClaim struct {
	Kind   string `json:"kind"`
	Host   string `json:"host"`
	Target string `json:"target"`
}

func wakeToken(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-:", r)) {
			return false
		}
	}
	return true
}

// ValidateWakeLocationClaim is local only and mirrors the service rule.
func ValidateWakeLocationClaim(c WakeLocationClaim) error {
	switch c.Kind {
	case "codex", "claude":
		if wakeToken(c.Host, 253) && wakeToken(c.Target, 200) {
			return nil
		}
	case "routine":
		if c.Host == "" && strings.HasPrefix(c.Target, "trig_") && wakeToken(c.Target, 200) {
			return nil
		}
	}
	return mutationValidation()
}

func (c *Client) wakeLocationPath(worker string) []string {
	return c.projectPath("workers", worker, "wake-location")
}

func (c *Client) WakeLocation(ctx context.Context, selectedWorker ...string) (WakeLocation, error) {
	worker, err := c.selectedWorker(selectedWorker)
	if err != nil {
		return WakeLocation{}, err
	}
	var value WakeLocation
	if err := c.requestBounded(ctx, http.MethodGet, c.wakeLocationPath(worker), nil, true, "", nil, http.StatusOK, false, &value, 4<<10, decodeResponse); err != nil {
		return WakeLocation{}, err
	}
	if value.WorkerID != worker || value.Revision < 0 || value.Revision > 0 && ValidateWakeLocationClaim(WakeLocationClaim{value.Kind, value.Host, value.Target}) != nil {
		return WakeLocation{}, invalidResponse()
	}
	return value, nil
}

// ClaimWakeLocation records where the worker's agent lives now. The newest
// claim wins; repeating the current claim is "unchanged".
func (c *Client) ClaimWakeLocation(ctx context.Context, key string, claim WakeLocationClaim, selectedWorker ...string) (WorkerPauseReceipt, error) {
	worker, err := c.selectedWorker(selectedWorker)
	if err != nil {
		return WorkerPauseReceipt{}, err
	}
	if !validMutationKey(key) {
		return WorkerPauseReceipt{}, mutationValidation()
	}
	if err := ValidateWakeLocationClaim(claim); err != nil {
		return WorkerPauseReceipt{}, err
	}
	var value WorkerPauseReceipt
	if err := c.mutate(ctx, http.MethodPut, c.wakeLocationPath(worker), key, claim, http.StatusOK, &value); err != nil {
		return WorkerPauseReceipt{}, err
	}
	if value.ID != worker || value.Revision < 1 || value.Outcome != "updated" && value.Outcome != "unchanged" {
		return WorkerPauseReceipt{}, unknownMutation("invalid_response", "The service returned an invalid wake-location receipt; its outcome is unknown.", http.StatusOK)
	}
	return value, nil
}
