package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// sourceAutoMerge copies the provider's auto-merge request for display.
func sourceAutoMerge(p reviewprovider.Pull) *reviews.PullAutoMerge {
	if p.AutoMerge == nil || p.State != "open" || p.Merged {
		return nil
	}
	return &reviews.PullAutoMerge{Method: p.AutoMerge.Method, EnabledBy: p.AutoMerge.EnabledBy, EnabledAt: p.AutoMerge.EnabledAt}
}

func sourceDisplayPull(plan SourcePlan) reviews.PullInput {
	p := plan.Pull
	title := strings.TrimSpace(p.Title)
	if len(title) > 500 {
		end := 500
		for end > 0 && !utf8.RuneStart(title[end]) {
			end--
		}
		title = title[:end]
	}
	state := p.State
	if p.Merged {
		state = "merged"
	}
	pull := reviews.PullInput{Number: p.Number, Title: title, State: state, HeadSHA: p.HeadSHA, BaseRef: p.BaseRef, BaseSHA: p.BaseSHA, IsDraft: p.IsDraft, MergedAt: p.MergedAt, ClosedAt: p.ClosedAt}
	if p.ChangedFiles >= 0 && p.Additions != nil && p.Deletions != nil {
		pull.Diff = &reviews.PullDiff{Files: p.ChangedFiles, Additions: *p.Additions, Deletions: *p.Deletions}
	}
	if p.HeadRef != "" && p.HeadRepositoryID > 0 && plan.Repository.DefaultBranch != "" {
		pull.Branches = &reviews.PullBranches{HeadRepositoryID: p.HeadRepositoryID, HeadRef: p.HeadRef, DeliveryRef: plan.Repository.DefaultBranch}
		if !reviews.ValidSourceDisplayMetadata(pull) {
			pull.Branches = nil
		}
	}
	return pull
}

func publishSourcePlans(ctx context.Context, tx *sql.Tx, scope core.Scope, repo int64, pins map[int64]reviews.SourceMetadataPin, plans []SourcePlan) error {
	if len(plans) == 0 || len(pins) == 0 {
		return nil
	}
	observations := make([]reviews.SourceStatus, 0, len(plans))
	for _, plan := range plans {
		if plan.retainedMerged || plan.schedulingPaused {
			continue
		}
		if plan.Repository.ID != repo || !sameTarget(plan.Pull, repo, plan.Pull.Number) {
			return invalid()
		}
		observations = append(observations, reviews.SourceStatus{Pull: sourceDisplayPull(plan)})
	}
	// Selection obtained these plans through the checked TargetReader path.
	// Publish verified terminal transitions without claiming CI/merge checks.
	_, err := reviews.PublishSourceStatus(ctx, tx, scope, repo, pins, observations)
	return err
}

// Explicit refreshes reuse their independently collected status in the same
// transaction as completion. Selection publishes only its verified PR facts.
func publishSourceRefreshStatus(ctx context.Context, tx *sql.Tx, scope core.Scope, repo int64, pins map[int64]reviews.SourceMetadataPin, plan SourcePlan, ci *reviewprovider.CIObservation, review *reviewprovider.PullReviewObservation) error {
	if plan.Repository.ID != repo || !sameTarget(plan.Pull, repo, plan.Pull.Number) {
		return invalid()
	}
	mergeability := plan.Pull.Mergeability
	if mergeability != "mergeable" && mergeability != "conflicting" {
		mergeability = "unknown"
	}
	if review != nil && review.State == "complete" && validSourceReviewState(*review, sourcePlanObservation(plan)) {
		mergeability = strings.ToLower(review.Mergeable)
	}
	mergeState := plan.Pull.MergeStateStatus
	if review != nil && review.State == "complete" && validSourceReviewState(*review, sourcePlanObservation(plan)) {
		mergeState = review.MergeStateStatus
	}
	if mergeState == "" {
		mergeState = "UNKNOWN"
	}
	status := reviews.SourceStatus{Pull: sourceDisplayPull(plan), Mergeability: mergeability, MergeStateStatus: mergeState, AutoMerge: sourceAutoMerge(plan.Pull), AutoMergeObserved: true}
	if ci != nil {
		status.CIState = sourceCIQueueState(ci.State)
	}
	_, err := reviews.PublishSourceStatus(ctx, tx, scope, repo, pins, []reviews.SourceStatus{status})
	return err
}
