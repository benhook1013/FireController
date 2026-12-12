package reviews

import (
	"context"
	"errors"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// ObserverHealth describes the running service, independently of immutable
// snapshot timestamps. It establishes neither coverage nor merge readiness.
type ObserverHealth struct {
	State     string `json:"state"`
	StartedAt string `json:"started_at,omitempty"`
}
type PullObservationHealth struct {
	State         string `json:"state"`
	CheckedAt     string `json:"checked_at,omitempty"`
	LastSuccessAt string `json:"last_success_at,omitempty"`
	NextCheckAt   string `json:"next_check_at,omitempty"`
	Error         string `json:"error,omitempty"`
	CICheckedAt   string `json:"ci_checked_at,omitempty"`
	CIGateState   string `json:"ci_gate_state,omitempty"`
	CIGateRef     string `json:"ci_gate_ref,omitempty"`
	CIError       string `json:"ci_error,omitempty"`
	// Required-check counts from the same CI read as CIGateState. Strict
	// older clients reject unknown fields, so only include_ci_counts=true adds them.
	CIRequiredChecks int64  `json:"ci_required_checks,omitempty"`
	CIFailedChecks   int64  `json:"ci_failed_checks,omitempty"`
	HostedCheckedAt  string `json:"hosted_checked_at,omitempty"`
	HostedError      string `json:"hosted_error,omitempty"`
}
type ObservationHealthReader func(context.Context, string, []PullSummary) (ObserverHealth, map[int64]PullObservationHealth, error)

func attachObservationHealth(ctx context.Context, project string, response *QueueResponse, readers []ObservationHealthReader) error {
	if len(readers) == 0 || readers[0] == nil {
		return nil
	}
	observer, pulls, err := readers[0](ctx, project, response.Items)
	if err != nil {
		// Health is supplementary to the authorized snapshot. Only known local
		// availability failures may degrade; never hide cancellation or refusals.
		var failure *core.Error
		if ctx.Err() != nil || !errors.As(err, &failure) ||
			!((failure.Code == "overloaded" && failure.Status == 503) ||
				(failure.Code == "storage_unavailable" && failure.Status == 500)) {
			return err
		}
		response.Observer = &ObserverHealth{State: "unavailable"}
		return nil
	}
	response.Observer = &observer
	for i := range response.Items {
		if health, ok := pulls[response.Items[i].Number]; ok {
			response.Items[i].Observation = &health
		}
	}
	return nil
}

// omitCICounts keeps the queue shape older strict clients accept.
func omitCICounts(items []PullSummary) {
	for i := range items {
		if items[i].Observation != nil {
			items[i].Observation.CIRequiredChecks, items[i].Observation.CIFailedChecks = 0, 0
		}
	}
}
