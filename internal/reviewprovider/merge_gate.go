package reviewprovider

import (
	"context"
	"slices"
	"strings"
	"time"
)

// ObserveMergeGateCI reads the explicitly configured native checks for an exact
// top PR. Passing requires a verified test merge and uses the ordinary native
// result selection for that exact comparison. The gate marker is filtered from
// every result inventory.
func (g *GitHub) ObserveMergeGateCI(ctx context.Context, target CITarget, gateRef string, required []RequiredCheck, gateContext string) (out CIObservation, err error) {
	if ctx == nil || !validRepositorySelector(target.Repository) || target.RepositoryID <= 0 || !validPullNumber(target.PullNumber) ||
		!lowerCISHA(target.HeadSHA) || !lowerCISHA(target.BaseSHA) || !validRequiredBranch(target.BaseRef) ||
		!validRequiredBranch(gateRef) || !validRequiredContext(gateContext) || !validMergeGateChecks(required, gateContext) {
		return CIObservation{}, invalidSelector()
	}
	now := time.Now().UTC()
	out = CIObservation{
		Target: target, State: "unproven", Reason: "ci_target_unproven", StartedAt: now,
		Authority: RequiredCheckAuthority{
			State: "complete", Repository: target.Repository, Branch: gateRef,
			ObservedAt: now, Strict: true, Checks: slices.Clone(required),
		},
	}
	sortRequiredChecks(out.Authority.Checks)
	stage := "candidate"
	defer func() {
		out.ObservedAt = time.Now().UTC()
		if err != nil {
			err = &ciCollectionError{stage: stage, cause: err}
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, CIObservationTimeout)
	defer cancel()

	commits := make(map[string]githubCIMerge, 2)
	candidate, err := g.pullCICandidate(ctx, target.Repository, target.RepositoryID, target.PullNumber, target.HeadSHA, commits)
	out.Candidate, out.MergeState = &candidate, candidate.MergeState
	if err != nil {
		out.Reason = "ci_source_unavailable"
		return out, err
	}
	if !matchesCITarget(candidate, target) || candidate.MergeState != "verified" || candidate.MergeBaseParentSHA != target.BaseSHA {
		if candidate.Reason != "" {
			out.Reason = candidate.Reason
		}
		return out, nil
	}

	read := func(ctx context.Context, repository, sha string) (CIResultInventory, error) {
		inventory, err := g.CIResults(ctx, repository, sha)
		if err != nil {
			return CIResultInventory{}, err
		}
		inventory.Checks = slices.DeleteFunc(inventory.Checks, func(check CICheckRun) bool {
			return strings.EqualFold(check.Name, gateContext)
		})
		inventory.Statuses = slices.DeleteFunc(inventory.Statuses, func(status CICommitStatus) bool {
			return strings.EqualFold(status.Context, gateContext)
		})
		return inventory, nil
	}

	if err = g.collectCIBodyWithResults(ctx, candidate, &out, &stage, read); err != nil || out.State != "satisfied" {
		return out, err
	}

	// The first passing assessment is provisional until the exact source and
	// relevant check and run inventories have been read again.
	out.State, out.Reason = "unproven", "ci_observation_changed"
	stage = "candidate_recheck"
	final, err := g.pullCICandidate(ctx, target.Repository, target.RepositoryID, target.PullNumber, target.HeadSHA, commits)
	if err != nil || !sameCICandidate(candidate, final) {
		return out, err
	}
	err = g.finishCIResultsWithReader(ctx, candidate, &out, &stage, read)
	return out, err
}

func validMergeGateChecks(checks []RequiredCheck, gateContext string) bool {
	if len(checks) == 0 || len(checks) > 128 {
		return false
	}
	seen := make(map[string]bool, len(checks))
	for _, check := range checks {
		if !validRequiredContext(check.Context) || check.AppID < 0 || strings.EqualFold(check.Context, gateContext) || seen[check.Context] {
			return false
		}
		seen[check.Context] = true
	}
	return true
}
