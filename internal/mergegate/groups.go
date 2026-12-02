package mergegate

import (
	"cmp"
	"slices"

	"github.com/benhook1013/FireController/internal/reviewprovider"
)

type group struct {
	pulls []reviewprovider.MergeGatePull // base slice first, top last
	held  string
}

func comparePull(a, b reviewprovider.MergeGatePull) int { return cmp.Compare(a.Number, b.Number) }

// groupsFromInventory never infers parentage from queue order. A child on a
// queued parent's branch can change its group even before being enqueued.
func groupsFromInventory(repo reviewprovider.Repository, mode string, queue []int64, pulls []reviewprovider.MergeGatePull) []group {
	queued := make(map[int64]bool, len(queue))
	for _, number := range queue {
		queued[number] = true
	}
	parents := make(map[string]int)
	children := make(map[string][]reviewprovider.MergeGatePull)
	for _, pull := range pulls {
		if pull.BaseRef != repo.DefaultBranch {
			children[pull.BaseRef] = append(children[pull.BaseRef], pull)
		}
		if pull.HeadRepositoryID == repo.ID {
			parents[pull.HeadRef]++
		}
	}
	var groups []group
	seen := make(map[int64]bool)
	for _, pull := range pulls {
		if !queued[pull.Number] || pull.BaseRef != repo.DefaultBranch {
			continue
		}
		next := group{}
		for {
			next.pulls = append(next.pulls, pull)
			seen[pull.Number] = true
			if pull.HeadRepositoryID != repo.ID || len(children[pull.HeadRef]) == 0 {
				break
			}
			if mode == "independent" {
				next.held = "dependent PRs require stacked mode"
				break
			}
			if parents[pull.HeadRef] != 1 || len(children[pull.HeadRef]) != 1 {
				next.held = "stack topology is ambiguous"
				break
			}
			child := children[pull.HeadRef][0]
			if seen[child.Number] || !queued[child.Number] || child.HeadRepositoryID != repo.ID || child.BaseSHA != pull.HeadSHA {
				next.held = "stack membership or parent comparison is unproven"
				break
			}
			pull = child
		}
		groups = append(groups, next)
	}
	for _, pull := range pulls {
		if queued[pull.Number] && !seen[pull.Number] {
			groups = append(groups, group{[]reviewprovider.MergeGatePull{pull}, "queued PR has no proven stack on the configured base"})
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
