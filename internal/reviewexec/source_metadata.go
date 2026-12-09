package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviews"
)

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
	pull := reviews.PullInput{Number: p.Number, Title: title, State: state, HeadSHA: p.HeadSHA, BaseRef: p.BaseRef, BaseSHA: p.BaseSHA, IsDraft: p.IsDraft, MergedAt: p.MergedAt}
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

func publishSourcePlans(ctx context.Context, tx *sql.Tx, scope core.Scope, repo int64, pins map[int64]reviews.SourceMetadataPin, plans []SourcePlan, terminalTimes map[int64]string) error {
	if len(plans) == 0 || len(pins) == 0 {
		return nil
	}
	observations := make([]reviews.SourceStatus, 0, len(plans))
	for _, plan := range plans {
		if plan.Repository.ID != repo || !sameTarget(plan.Pull, repo, plan.Pull.Number) {
			return invalid()
		}
		observations = append(observations, reviews.SourceStatus{Pull: sourceDisplayPull(plan), VerifiedRepository: plan.Repository})
	}
	// Only same-read provider timestamps can notify. Other plans update display
	// only and remain eligible for later verified lifecycle delivery.
	_, err := reviews.PublishVerifiedSourceStatuses(ctx, tx, scope, repo, pins, observations, terminalTimes)
	return err
}
