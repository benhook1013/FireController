package reviewruntime

import (
	"context"
	"fmt"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/instancehealth"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviewworkspace"
)

// NewRestacker restacks with one capability's GitHub credential and review
// workspace. Only a same-repository, open PR whose head is still the held one
// is touched. A moved parent rebases the PR onto the parent's current head;
// a merged parent rebases it onto the merged parent's base and then retargets
// the PR there. Nothing is pushed or retargeted on a conflict.
func NewRestacker(provider *reviewprovider.GitHub, manager *reviewworkspace.Manager, token string) reviewexec.Restacker {
	return func(ctx context.Context, t reviewexec.RestackTarget) (reviewexec.RestackOutcome, error) {
		repo, err := provider.Repository(ctx, t.RepositoryID)
		if err != nil {
			return reviewexec.RestackOutcome{}, err
		}
		pull, err := provider.Pull(ctx, repo.FullName, t.PullNumber)
		if err != nil {
			return reviewexec.RestackOutcome{}, err
		}
		if pull.State != "open" || pull.HeadSHA != t.Head || pull.HeadRepositoryID != repo.ID || pull.HeadRef == "" || pull.BaseRef == repo.DefaultBranch {
			return reviewexec.RestackOutcome{Outcome: "skipped"}, nil
		}
		var outcome reviewexec.RestackOutcome
		var oldBase, retarget string
		parent, err := provider.ParentPull(ctx, repo.FullName, pull.BaseRef)
		switch {
		case err == nil && parent.State == "open" && !parent.Merged && parent.HeadRef == pull.BaseRef:
			outcome.Parent, outcome.NewBase = parent.Number, parent.HeadSHA
			// GitHub's recorded base is usually the parent head this PR was
			// built on; the workspace falls back to the merge base if not.
			oldBase = pull.BaseSHA
		default:
			merged, found, mergedErr := provider.MergedParentPull(ctx, repo.FullName, pull.BaseRef)
			if mergedErr != nil {
				return reviewexec.RestackOutcome{}, mergedErr
			}
			if !found {
				return reviewexec.RestackOutcome{Outcome: "skipped"}, nil
			}
			target, err := provider.BranchHead(ctx, repo.FullName, merged.BaseRef)
			if err != nil {
				return reviewexec.RestackOutcome{}, err
			}
			outcome.Parent, outcome.NewBase = merged.Number, target
			oldBase, retarget = merged.HeadSHA, merged.BaseRef
		}
		if outcome.NewBase == pull.BaseSHA && retarget == "" {
			return reviewexec.RestackOutcome{Outcome: "skipped"}, nil
		}
		result, err := manager.Restack(ctx, token, reviewworkspace.RestackRequest{RepositoryID: repo.ID, Repository: repo.FullName, Branch: pull.HeadRef, Head: pull.HeadSHA, OldBase: oldBase, NewBase: outcome.NewBase, QuietFor: 15 * time.Minute})
		if err != nil {
			return reviewexec.RestackOutcome{}, err
		}
		outcome.Outcome, outcome.NewHead, outcome.Conflicts = result.Outcome, result.NewHead, result.Conflicts
		if result.Outcome == "pushed" && retarget != "" {
			if _, err = provider.RetargetPull(ctx, repo.FullName, pull.Number, retarget); err != nil {
				return outcome, err
			}
			outcome.Retargeted = retarget
		}
		return outcome, nil
	}
}

// NewRestackPermission checks the capability credential's push permission
// and opens a controller fault when GitHub says it cannot push, since every
// restack of that repository would then fail.
func NewRestackPermission(store *core.Store, provider *reviewprovider.GitHub, capabilityID string) reviewexec.RestackPermission {
	return func(ctx context.Context, repositoryID int64) (bool, error) {
		name, allowed, err := provider.RepositoryPushAllowed(ctx, repositoryID)
		if err != nil || allowed {
			return allowed, err
		}
		detail := fmt.Sprintf("Auto-restack cannot push to %s: GitHub reports no push permission for capability %s's credential. Stacked PRs there are not restacked until the credential can push (contents: write) and FireController restarts.", name, capabilityID)
		if err := instancehealth.ObserveControllerFault(ctx, store, fmt.Sprintf("restack_push_denied/%d", repositoryID), detail); err != nil {
			return false, err
		}
		return false, nil
	}
}
