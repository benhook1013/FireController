package reviewexec

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// TargetReader is the read-only provider boundary required to select an exact
// source comparison. It cannot post a command or spend a review.
type TargetReader interface {
	Repository(context.Context, int64) (reviewprovider.Repository, error)
	Pull(context.Context, string, int64) (reviewprovider.Pull, error)
}

// ParentReader resolves a published base branch to its unique open PR in the
// same repository. Queue position never supplies repository dependency identity.
type ParentReader interface {
	ParentPull(context.Context, string, string) (reviewprovider.Pull, error)
}

// PullBaseResyncer repairs GitHub's stale PR base commit. It is used only when
// the child already contains its parent's current head, so reapplying the
// same base branch changes PR metadata, never commits or the review target.
type PullBaseResyncer interface {
	ContainsCommit(ctx context.Context, repository, ancestor, head string) (bool, error)
	ResyncPullBase(ctx context.Context, repository string, number int64, baseRef, head, parentHead string) (reviewprovider.Pull, bool, error)
}

// ParentMismatchRefresher opts an observational phase into one bounded refresh.
// Final action rechecks must use a reader without this opt-in.
type ParentMismatchRefresher interface {
	RefreshParentMismatch(context.Context, SourcePlan) (SourcePlan, bool, error)
}

// ReadParentMismatchRefresh reobserves only the child and its named parent.
// A new parent binding belongs to a new phase, not previously read stack plans.
func ReadParentMismatchRefresh(ctx context.Context, reader TargetReader, old SourcePlan) (SourcePlan, bool, error) {
	parents, ok := reader.(ParentReader)
	if !ok {
		return old, false, nil
	}
	observed := stamp()
	child, err := reader.Pull(ctx, old.Repository.FullName, old.Pull.Number)
	if err != nil {
		return old, false, err
	}
	if !sameTarget(child, old.Repository.ID, old.Pull.Number) || child.State != "open" ||
		child.Merged || child.ChangedFiles < 1 || child.HeadSHA != old.Pull.HeadSHA ||
		child.BaseRef != old.Pull.BaseRef || child.IsDraft != nil && *child.IsDraft {
		return old, false, sourceHold("source_changed")
	}
	parent, err := parents.ParentPull(ctx, old.Repository.FullName, child.BaseRef)
	if err != nil {
		return old, false, err
	}
	if !sameTarget(parent, old.Repository.ID, old.ParentPullNumber) || parent.State != "open" ||
		parent.Merged || parent.HeadRef != child.BaseRef || parent.HeadSHA != old.ParentSHA {
		return old, false, sourceHold("source_changed")
	}
	if ctx.Err() != nil {
		return old, false, sourceHold("observation_incomplete")
	}
	if child.BaseSHA != parent.HeadSHA {
		if child.BaseSHA != old.Pull.BaseSHA {
			return old, false, sourceHold("source_changed")
		}
		repaired, ok, err := resyncStalePullBase(ctx, reader, old.Repository.FullName, child, parent)
		if err != nil || !ok {
			return old, false, err
		}
		child, observed = repaired, stamp()
	}
	old.Pull, old.ObservedAt = child, observed
	return old, true, nil
}

// resyncStalePullBase reapplies the child's own base branch when its head
// already contains the parent's head, so only GitHub's recorded base commit
// is stale. A failed or unproven repair leaves the original hold in place.
func resyncStalePullBase(ctx context.Context, reader TargetReader, repository string, child, parent reviewprovider.Pull) (reviewprovider.Pull, bool, error) {
	resyncer, ok := reader.(PullBaseResyncer)
	if !ok {
		return child, false, nil
	}
	contains, err := resyncer.ContainsCommit(ctx, repository, parent.HeadSHA, child.HeadSHA)
	if err != nil || !contains {
		// Real misalignment needs the owner's restack; a failed read is
		// treated the same and the hold stands.
		return child, false, nil
	}
	fresh, written, err := resyncer.ResyncPullBase(ctx, repository, child.Number, child.BaseRef, child.HeadSHA, parent.HeadSHA)
	if err != nil {
		slog.WarnContext(ctx, "stale PR base not resynced", "repository", repository, "pull_number", child.Number, "reason", lifecycleErrorCode(err))
		return child, false, nil
	}
	if !written {
		return child, false, nil
	}
	slog.InfoContext(ctx, "stale PR base resynced", "repository", repository, "pull_number", child.Number, "base_ref", child.BaseRef, "base_sha", fresh.BaseSHA, "parent_sha", parent.HeadSHA)
	if !sameTarget(fresh, child.RepositoryID, child.Number) || fresh.State != "open" || fresh.Merged || fresh.HeadSHA != child.HeadSHA ||
		fresh.BaseRef != child.BaseRef || fresh.BaseSHA != parent.HeadSHA || fresh.ChangedFiles < 1 || fresh.IsDraft != nil && *fresh.IsDraft {
		return child, false, nil
	}
	if ctx.Err() != nil {
		return child, false, sourceHold("observation_incomplete")
	}
	return fresh, true, nil
}

type SourcePlan struct {
	Repository       reviewprovider.Repository
	Pull             reviewprovider.Pull
	ParentPullNumber int64
	ParentSHA        string
	ObservedAt       string
	SourceReason     string
	retainedMerged   bool
	schedulingPaused bool
}

// ResolveSource refreshes only the asserted target and its actual base-branch
// parent when present. This supplies source facts, not review
// policy, activity, allowance or permission to dispatch an external action.
func ResolveSource(ctx context.Context, reader TargetReader, repositoryID int64, c Configuration, request Request) (SourcePlan, error) {
	return resolveSource(ctx, reader, repositoryID, c, request, true)
}

// ResolveSourceObservation selects the same exact comparison without requiring
// execution to be enabled. Observing source spends no review and cannot confer
// permission to dispatch one; channel pauses do not prevent explicit reads.
func ResolveSourceObservation(ctx context.Context, reader TargetReader, repositoryID int64, c Configuration, number int64, head string) (SourcePlan, error) {
	return resolveSource(ctx, reader, repositoryID, c, Request{PullNumber: number, HeadSHA: head}, false)
}

func resolveSource(ctx context.Context, reader TargetReader, repositoryID int64, c Configuration, request Request, execution bool) (SourcePlan, error) {
	if ctx == nil || reader == nil || repositoryID <= 0 || !sha.MatchString(request.HeadSHA) || execution && (!validChannel(request.Channel) || !slices.Contains(c.Channels, request.Channel) || c.Paused) || c.Mode != "independent" && c.Mode != "stacked" || len(c.Queue) == 0 || len(c.Channels) == 0 || len(c.Channels) > 2 {
		return SourcePlan{}, invalid()
	}
	seen := map[int64]bool{}
	for _, number := range c.Queue {
		if number < 1 || number > 2147483647 || seen[number] {
			return SourcePlan{}, invalid()
		}
		seen[number] = true
	}
	channels := map[string]bool{}
	for _, channel := range c.Channels {
		if !validChannel(channel) || channels[channel] {
			return SourcePlan{}, invalid()
		}
		channels[channel] = true
	}
	if !slices.Contains(c.Queue, request.PullNumber) {
		return SourcePlan{}, core.Fail("review_not_configured", "The asserted review target is not configured.", 409)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	observed := stamp()
	repo, err := reader.Repository(ctx, repositoryID)
	if err != nil {
		return SourcePlan{}, err
	}
	if repo.ID != repositoryID || !repository.MatchString(repo.FullName) || repo.DefaultBranch == "" {
		return SourcePlan{}, sourceHold("repository_changed")
	}
	pull, err := reader.Pull(ctx, repo.FullName, request.PullNumber)
	if err != nil {
		return SourcePlan{}, err
	}
	if !sameTarget(pull, repositoryID, request.PullNumber) || pull.State != "open" || pull.Merged || pull.HeadSHA != request.HeadSHA || pull.ChangedFiles < 1 {
		failure := sourceHold("target_changed")
		if obsolete := obsoleteTargetReason(pull, repositoryID, request.PullNumber, request.HeadSHA); obsolete != "" {
			failure.(*core.Error).Details.(map[string]string)["stop_reason"] = obsolete
		}
		return SourcePlan{}, failure
	}
	if execution && pull.IsDraft != nil && *pull.IsDraft {
		return SourcePlan{}, sourceHold("pull_draft")
	}
	plan := SourcePlan{Repository: repo, Pull: pull, ParentSHA: pull.BaseSHA, ObservedAt: observed}
	if c.Mode == "stacked" && pull.BaseRef != repo.DefaultBranch {
		parents, ok := reader.(ParentReader)
		if !ok {
			return SourcePlan{}, unavailableParentHold(pull)
		}
		parent, err := parents.ParentPull(ctx, repo.FullName, pull.BaseRef)
		if err != nil {
			if errors.Is(err, reviewprovider.ErrParentAmbiguous) {
				return SourcePlan{}, sourceHold("parent_ambiguous")
			}
			var hold *core.Error
			if errors.As(err, &hold) && hold.Code == "review_held" {
				if details, ok := hold.Details.(map[string]string); ok && details["reason"] == "parent_unavailable" {
					return SourcePlan{}, unavailableParentHold(pull)
				}
			}
			return SourcePlan{}, err
		}
		if parent.Number <= 0 || parent.State != "open" || parent.Merged {
			return SourcePlan{}, unavailableParentHold(pull)
		}
		if !sameTarget(parent, repositoryID, parent.Number) || parent.Number == pull.Number || parent.HeadRef != pull.BaseRef {
			return SourcePlan{}, sourceHold("parent_identity_changed")
		}
		plan.ParentPullNumber, plan.ParentSHA = parent.Number, parent.HeadSHA
	}
	if plan.ParentPullNumber == 0 && pull.BaseRef != repo.DefaultBranch {
		return SourcePlan{}, sourceHold("default_base_changed")
	}
	if plan.ParentSHA != pull.BaseSHA {
		if execution && plan.ParentPullNumber != 0 {
			if refresh, ok := reader.(ParentMismatchRefresher); ok {
				fresh, verified, err := refresh.RefreshParentMismatch(ctx, plan)
				if err != nil {
					return SourcePlan{}, err
				}
				if verified {
					return fresh, nil
				}
			}
		}
		return SourcePlan{}, &core.Error{Code: "review_held", Message: "The selected parent and observed base differ.", Status: 409, Details: map[string]string{"reason": "parent_moved", "pull_number": strconv.FormatInt(pull.Number, 10), "parent_pull_number": strconv.FormatInt(plan.ParentPullNumber, 10), "observed_base_sha": pull.BaseSHA, "expected_parent_sha": plan.ParentSHA}}
	}
	if ctx.Err() != nil {
		return SourcePlan{}, sourceHold("observation_incomplete")
	}
	return plan, nil
}

func sameTarget(p reviewprovider.Pull, repo, number int64) bool {
	return p.RepositoryID == repo && p.Number == number && sha.MatchString(p.HeadSHA) && sha.MatchString(p.BaseSHA)
}

func sourceHold(reason string) error {
	return &core.Error{Code: "review_held", Message: "Fresh source facts do not establish the asserted review target.", Status: 409, Details: map[string]string{"reason": reason}}
}

// RecheckSource repeats the required source reads at the final action boundary.
// It never silently adopts a moved candidate, parent or repository identity.
func RecheckSource(ctx context.Context, reader TargetReader, repositoryID int64, c Configuration, request Request, prepared SourcePlan) error {
	current, err := ResolveSource(ctx, reader, repositoryID, c, request)
	if err != nil {
		return err
	}
	if current.Repository != prepared.Repository || current.Pull.Number != prepared.Pull.Number || current.Pull.RepositoryID != prepared.Pull.RepositoryID || current.Pull.HeadSHA != prepared.Pull.HeadSHA || current.Pull.BaseSHA != prepared.Pull.BaseSHA || current.Pull.BaseRef != prepared.Pull.BaseRef || current.ParentSHA != prepared.ParentSHA || current.ParentPullNumber != prepared.ParentPullNumber {
		return sourceHold("comparison_changed")
	}
	return nil
}

// The failed lookup may have no parent identity. Retain only facts established
// by the checked child; later provider observations cannot fill this history in.
func unavailableParentHold(pull reviewprovider.Pull) error {
	return &core.Error{Code: "review_held", Message: "The checked PR base branch has no available open parent.", Status: 409, Details: map[string]string{"reason": "parent_unavailable", "pull_number": strconv.FormatInt(pull.Number, 10), "base_ref": pull.BaseRef}}
}

// Classification requires the original target identity and valid source fields.
// An invalid or ambiguous provider response never establishes obsolescence.
func obsoleteTargetReason(pull reviewprovider.Pull, repositoryID, number int64, head string) string {
	if !sameTarget(pull, repositoryID, number) {
		return ""
	}
	if pull.Merged {
		return "target_merged"
	}
	if pull.State == "closed" {
		return "target_closed"
	}
	if pull.State == "open" && pull.HeadSHA != head {
		return "target_superseded"
	}
	return ""
}
