package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/workerspawn"
)

func (c *Client) SpawnWorker(ctx context.Context, key string, request workerspawn.Request) (workerspawn.Receipt, error) {
	var result workerspawn.Receipt
	if !validMutationKey(key) || !request.Valid() {
		return result, mutationValidation()
	}
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("workers", "spawn"), key, request, http.StatusOK, &result); err != nil {
		var refusal *Error
		if errors.As(err, &refusal) && refusal.Code == "job_not_active" {
			refusal.Message = "The selected job is not active."
			refusal.Action = "Choose an active job and use its current revision."
		}
		return result, err
	}
	if !validWorkerSpawnReceipt(request, result) {
		return workerspawn.Receipt{}, unknownMutation("invalid_response", "The launch receipt was invalid; retain the original request and key.", http.StatusOK)
	}
	return result, nil
}

func validWorkerSpawnReceipt(request workerspawn.Request, result workerspawn.Receipt) bool {
	if !validID(result.LaunchID) || !validID(result.WorkerID) || !validID(result.JobID) ||
		request.JobID != "" && result.JobID != request.JobID ||
		result.Host != strings.ToLower(request.Host) || result.Kind != request.Kind ||
		result.ChatID != "" && !workerspawn.Token(result.ChatID, 128) {
		return false
	}
	switch result.State {
	case "pending", "claimed":
		return result.Reason == "" && result.ChatID == ""
	case "started":
		return result.Reason == "" && result.ChatID != ""
	case "failed":
		switch result.Reason {
		case "directory_unavailable", "worker_or_job_unavailable", "instance_changed", "host_unavailable":
			return result.ChatID == ""
		}
	case "unknown":
		return result.Reason == "launch_unconfirmed" || result.Reason == "result_unreported" && result.ChatID == ""
	}
	return false
}

// NextWorkerLaunch waits only for a pending ID for the named host.
func (c *Client) NextWorkerLaunch(ctx context.Context, host string) (string, error) {
	var result struct {
		LaunchID string `json:"launch_id"`
	}
	if !workerspawn.Token(host, 253) {
		return "", validation()
	}
	err := c.requestBoundedOptions(ctx, http.MethodGet, c.projectPath("wake", "launches", "next"),
		url.Values{"host": {host}}, true, "", nil, 200, false, &result, 4096, decodeResponse, &sourceWaitOptions{seconds: workerspawn.HostWaitSeconds, workerLaunch: true})
	if err != nil {
		return "", err
	}
	if result.LaunchID != "" && !workerspawn.Token(result.LaunchID, 128) {
		return "", invalidResponse()
	}
	return result.LaunchID, nil
}

// workerLaunchRouterRefusal identifies the two native router fallbacks after
// the response envelope and not_found code have already been validated.
func workerLaunchRouterRefusal(data []byte) bool {
	var response serviceFailure
	if json.Unmarshal(data, &response) != nil {
		return false
	}
	switch response.Error.Message {
	case "This browser resource is unavailable.", "This API capability is unavailable.":
		return true
	}
	return false
}

func workerLaunchRouteUnavailable() error {
	return fail("unsupported_operation", "The service does not expose the worker launch queue.", "Upgrade the FireController server to a release with worker spawning.", http.StatusNotFound)
}

func (c *Client) ClaimWorkerLaunch(ctx context.Context, id, host, key string) (workerspawn.Claim, error) {
	var result workerspawn.Claim
	if !workerspawn.Token(id, 128) || !workerspawn.Token(host, 253) || !workerspawn.Token(key, 128) {
		return result, mutationValidation()
	}
	request := struct {
		Host string `json:"host"`
	}{host}
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("wake", "launches", id, "claim"), key, request, http.StatusOK, &result); err != nil {
		return result, err
	}
	if result.Launch != nil && (!result.Launch.Valid() || result.Launch.Host != strings.ToLower(host)) {
		return workerspawn.Claim{}, unknownMutation("invalid_response", "The launch claim receipt was invalid; retain the original request and key.", http.StatusOK)
	}
	return result, nil
}

func (c *Client) FinishWorkerLaunch(ctx context.Context, id, key string, result workerspawn.Finish) error {
	if !workerspawn.Token(id, 128) || !workerspawn.Token(key, 128) || !result.Valid() {
		return mutationValidation()
	}
	return c.mutate(ctx, http.MethodPost, c.projectPath("wake", "launches", id, "finish"), key, result, http.StatusOK, &struct{}{})
}
