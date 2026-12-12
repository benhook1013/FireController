package mergegate

import (
	"cmp"
	"slices"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

type group struct {
	pulls []reviewprovider.MergeGatePull // base slice first, top last
	held  string
}

func comparePull(a, b reviewprovider.MergeGatePull) int { return cmp.Compare(a.Number, b.Number) }

// groupsFromInventory selects the front of each queue: every queued PR whose
// base is the configured default branch is judged on its own exact comparison.
// Stacks land one PR at a time, so PRs behind the front never hold it, and PRs
// that do not target the default branch are not subject to the gate.
func groupsFromInventory(repo reviewprovider.Repository, queue []int64, pulls []reviewprovider.MergeGatePull) []group {
	queued := make(map[int64]bool, len(queue))
	for _, number := range queue {
		queued[number] = true
	}
	var groups []group
	for _, pull := range pulls {
		if queued[pull.Number] && pull.BaseRef == repo.DefaultBranch {
			groups = append(groups, group{pulls: []reviewprovider.MergeGatePull{pull}})
		}
	}
	return groups
}

// checkCollision checks both the exact comparison binding and the current
// roles of this SHA in the open-PR inventory. Checks are repository/SHA scoped.
func checkCollision(pull reviewprovider.MergeGatePull, sha string, all []reviewprovider.MergeGatePull) bool {
	return slices.ContainsFunc(all, func(other reviewprovider.MergeGatePull) bool {
		return other.HeadSHA == sha || other.Number != pull.Number &&
			(other.MergeHint == sha || other.HeadSHA == pull.HeadSHA && other.BaseSHA == pull.BaseSHA)
	})
}

func equalComparisons(a, b []reviewprovider.MergeGatePull) bool {
	return slices.EqualFunc(a, b, func(x, y reviewprovider.MergeGatePull) bool {
		x.MergeHint, y.MergeHint = "", ""
		return x == y
	})
}
