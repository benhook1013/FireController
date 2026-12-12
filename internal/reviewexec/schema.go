package reviewexec

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/adoptionholds"
	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// executionDomains are the review execution storage domains, in startup order.
var executionDomains = []string{
	"review_policy", "review_execution", "review_source_refusals", "review_execution_indexes",
	"review_evidence", "review_hosted_submission_evidence", "review_adjudication", "review_source_refresh",
	"review_checkpoint_publication", "review_comparison", "review_applicability", "review_route_policy",
	"review_rounds", "review_round_adoption", "review_selection_decision_history", "review_selection",
	"review_fronts", "review_source_retries", "review_hosted_reply_waits", "review_scheduling",
	"review_queue_priority", "review_intent_rebindings", "review_hosted_continuations",
	HostedCaptureReleaseDomain, CLICaptureReleaseDomain, HostedUnreadReleaseDomain, HostedObservationPruneDomain,
}

// EnsureSchema checks the review execution schema during exclusive startup.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	if err := adoptionholds.EnsureSchema(ctx, store); err != nil {
		return err
	}
	for _, domain := range executionDomains {
		if err := store.EnsureSchema(ctx, domain); err != nil {
			return err
		}
	}
	return nil
}
