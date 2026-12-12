package reviewexec

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const reviewFixStatusHeader = "X-FC-Review-Fix-Status"

func roundProgressNumbers(r *http.Request) ([]int64, error) {
	if len(r.URL.RawQuery) > 4096 {
		return nil, invalid()
	}
	query, err := core.QueryKeys(r, "validation_failed", "pull_numbers", "view", "include_activity_evidence", "include_source_retry", "include_source_retry_timing", "include_reply_wait", "include_queued_since", "include_deployment_draining")
	if err != nil {
		return nil, err
	}
	if query.Has("include_activity_evidence") && (query.Get("include_activity_evidence") != "true" || query.Get("view") != "stages") {
		return nil, invalid()
	}
	if query.Has("include_source_retry") && (query.Get("include_source_retry") != "true" || query.Get("view") != "stages") {
		return nil, invalid()
	}
	if query.Has("include_source_retry_timing") && (query.Get("include_source_retry_timing") != "true" || query.Get("include_source_retry") != "true" || query.Get("view") != "stages") {
		return nil, invalid()
	}
	if query.Has("include_reply_wait") && (query.Get("include_reply_wait") != "true" || query.Get("view") != "stages") {
		return nil, invalid()
	}
	if query.Has("include_queued_since") && (query.Get("include_queued_since") != "true" || query.Get("view") != "stages") {
		return nil, invalid()
	}
	if query.Has("include_deployment_draining") && (query.Get("include_deployment_draining") != "true" || query.Get("include_queued_since") != "true") {
		return nil, invalid()
	}
	if query.Has("view") && query.Get("view") != "stages" {
		return nil, invalid()
	}
	raw := query.Get("pull_numbers")
	// One hundred int32 values and their separating commas need at most 1099 bytes.
	if raw == "" || len(raw) > 1099 {
		return nil, invalid()
	}
	values := strings.Split(raw, ",")
	if len(values) > 100 {
		return nil, invalid()
	}
	numbers := make([]int64, 0, len(values))
	for _, value := range values {
		number, err := strconv.ParseInt(value, 10, 32)
		if err != nil || strconv.FormatInt(number, 10) != value {
			return nil, invalid()
		}
		numbers = append(numbers, number)
	}
	if !validRoundProgressNumbers(numbers) {
		return nil, invalid()
	}
	return numbers, nil
}

func (e *Engine) readRoundProgressHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", operationWaitHeader)
	w.Header().Add("Vary", reviewFixStatusHeader)
	w.Header().Add("Vary", reviewQueueDetailsHeader)
	scope, err := e.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	numbers, err := roundProgressNumbers(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	query := r.URL.Query()
	stages := query.Get("view") == "stages"
	queueDetailsVersion := r.Header.Get(reviewQueueDetailsHeader)
	// v3 adds the complete ahead_count to v2's queue details and lane hold.
	queueCount := stages && queueDetailsVersion == "v3"
	hostedLaneHold := stages && (queueDetailsVersion == "v2" || queueCount)
	queueDetails := stages && (queueDetailsVersion == "v1" || hostedLaneHold)
	progress, err := e.readRoundProgress(r.Context(), scope, numbers, roundProgressView{
		stages: stages, queuePriority: !queueDetails && r.Header.Get(operationWaitHeader) == "5", queueDetails: queueDetails, queueCount: queueCount,
		hostedLaneHold: hostedLaneHold,
		activity:       query.Get("include_activity_evidence") == "true", sourceRetry: query.Get("include_source_retry") == "true",
		sourceRetryTiming:  query.Get("include_source_retry_timing") == "true",
		replyWait:          query.Get("include_reply_wait") == "true",
		queuedSince:        stages && query.Get("include_queued_since") == "true",
		deploymentDraining: stages && query.Get("include_deployment_draining") == "true",
		fixes:              stages && (r.Header.Get(reviewFixStatusHeader) == "v1" || r.Header.Get(reviewFixStatusHeader) == "v2"),
		incomingRoutes:     stages && r.Header.Get(reviewFixStatusHeader) == "v2",
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	for i := range progress.Items {
		for j := range progress.Items[i].Channels {
			channel := &progress.Items[i].Channels[j]
			channel.Wait = operationWaitForResponse(channel.Wait, channel.Channel, r.Header.Get(operationWaitHeader))
		}
	}
	core.WriteJSON(w, http.StatusOK, progress)
}
