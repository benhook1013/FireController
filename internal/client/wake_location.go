package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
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
	HostWake  bool   `json:"host_wake,omitempty"`
}

// WakeLocationClaim names a Codex or Claude Code chat on a machine, or a
// claude.ai routine (kind "routine", target trig_..., no host).
type WakeLocationClaim struct {
	Kind     string `json:"kind"`
	Host     string `json:"host"`
	Target   string `json:"target"`
	HostWake bool   `json:"host_wake,omitempty"`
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
	if c.HostWake && c.Kind != "codex" {
		return mutationValidation()
	}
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
	if value.WorkerID != worker || value.Revision < 0 || value.HostWake && value.Kind == "routine" || value.Revision > 0 && ValidateWakeLocationClaim(WakeLocationClaim{Kind: value.Kind, Host: value.Host, Target: value.Target}) != nil {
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

// HostWakeClaim is a body-free chat target enrolled for one host.
type HostWakeClaim struct {
	WorkerID        string `json:"worker_id"`
	Kind            string `json:"kind"`
	Target          string `json:"target"`
	ClaimGeneration int64  `json:"claim_generation"`
}

// Keep the wire fields explicit: the strict client decoder verifies exact
// declared JSON fields and does not expand anonymous embedded structs.
type HostWakeAttentionItem struct {
	WorkerID        string `json:"worker_id"`
	Kind            string `json:"kind"`
	Target          string `json:"target"`
	ClaimGeneration int64  `json:"claim_generation"`
	Sequence        int64  `json:"sequence"`
	EventType       string `json:"event_type"`
}

type HostWakeAttentionPage struct {
	Items      []HostWakeAttentionItem `json:"items"`
	NextCursor string                  `json:"next_cursor"`
	HasMore    bool                    `json:"has_more"`
}

// HostWakeAttention reads manager-authorized, explicitly enrolled Codex
// attention for one host. The initial call records the head, not a backlog.
func (c *Client) HostWakeAttention(ctx context.Context, host, cursor string, limit int) (HostWakeAttentionPage, error) {
	if !wakeToken(host, 253) || len(cursor) > 4096 || limit < 1 || limit > 100 {
		return HostWakeAttentionPage{}, mutationValidation()
	}
	query := url.Values{"host": {host}, "limit": {strconv.Itoa(limit)}}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	var page HostWakeAttentionPage
	if err := c.requestBounded(ctx, http.MethodGet, c.projectPath("wake", "attention"), query, true, "", nil, http.StatusOK, false, &page, 96<<10, decodeResponse); err != nil {
		return HostWakeAttentionPage{}, err
	}
	if page.Items == nil || page.NextCursor == "" || len(page.NextCursor) > 4096 || len(page.Items) > limit || page.HasMore && len(page.Items) != limit ||
		cursor == "" && (len(page.Items) != 0 || page.HasMore) {
		return HostWakeAttentionPage{}, invalidResponse()
	}
	var last int64
	for _, item := range page.Items {
		if !validHostWakeClaim(HostWakeClaim{WorkerID: item.WorkerID, Kind: item.Kind, Target: item.Target, ClaimGeneration: item.ClaimGeneration}) || item.Sequence <= max(last, item.ClaimGeneration) ||
			item.EventType != "message.sent" && item.EventType != "job.ready" {
			return HostWakeAttentionPage{}, invalidResponse()
		}
		last = item.Sequence
	}
	return page, nil
}

// RevalidateHostWake checks that the exact enrolled claim is still active
// before queuing any local delivery.
func (c *Client) RevalidateHostWake(ctx context.Context, host, worker string, generation int64) (HostWakeClaim, error) {
	if !wakeToken(host, 253) || !validID(worker) || generation < 1 {
		return HostWakeClaim{}, mutationValidation()
	}
	query := url.Values{"host": {host}, "generation": {strconv.FormatInt(generation, 10)}}
	var claim HostWakeClaim
	if err := c.requestBounded(ctx, http.MethodGet, c.projectPath("wake", "claims", worker), query, true, "", nil, http.StatusOK, false, &claim, 8<<10, decodeResponse); err != nil {
		return HostWakeClaim{}, err
	}
	if !validHostWakeClaim(claim) || claim.WorkerID != worker || claim.ClaimGeneration != generation {
		return HostWakeClaim{}, invalidResponse()
	}
	return claim, nil
}

func validHostWakeClaim(claim HostWakeClaim) bool {
	return validID(claim.WorkerID) && (claim.Kind == "codex" || claim.Kind == "claude") && wakeToken(claim.Target, 200) && claim.ClaimGeneration > 0
}
