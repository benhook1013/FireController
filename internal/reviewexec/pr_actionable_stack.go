package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// reviewIdleStackLimit bounds the current ancestry candidates, not the
// configured execution queue's retained history.
const reviewIdleStackLimit = 100

type reviewIdleStackPull struct {
	number    int64
	state, ci string
	PRActionableDebt
	meta reviews.PullDisplayMetadata
}

// prCIFailureStackHeld checks whether the PR's exact failed comparison is
// work for later. Queue adjacency is not ancestry: follow only a unique
// same-repository branch to an open, enrolled predecessor in this snapshot.
func prCIFailureStackHeld(ctx context.Context, tx *sql.Tx, project string, number, repository int64, d PRActionableDebt, meta reviews.PullDisplayMetadata) (bool, error) {
	b := meta.Branches
	if b == nil || b.HeadRepositoryID != repository || d.BaseRef == b.DeliveryRef {
		return false, nil
	}
	c, _, err := readConfiguration(ctx, tx, project)
	var failure *core.Error
	if errors.As(err, &failure) && failure.Code == "reviews_unconfigured" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !slices.Contains(c.Queue, number) {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT v.number,v.state,v.ci_state,v.head_sha,v.base_sha,v.base_ref,v.metadata_json
FROM json_each(?) enrolled
JOIN review_current_pulls p ON p.project_id=? AND p.number=enrolled.value
JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision
JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=v.version_revision AND s.repository_id=?
WHERE v.state IN ('open','unknown') AND NOT EXISTS (
 SELECT 1 FROM review_current_retired r WHERE r.project_id=p.project_id AND r.number=p.number
)
AND CASE WHEN json_valid(v.metadata_json)
 THEN json_extract(v.metadata_json,'$.branches.head_repository_id')=? ELSE 1 END
LIMIT ?`, encoded(c.Queue), project, repository, repository, reviewIdleStackLimit+1)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	byBranch := make(map[string]reviewIdleStackPull)
	for count := 0; rows.Next(); count++ {
		if count == reviewIdleStackLimit {
			// A truncated graph cannot rule out an ambiguous predecessor.
			return false, nil
		}
		var p reviewIdleStackPull
		var metadata string
		if err := rows.Scan(&p.number, &p.state, &p.ci, &p.HeadSHA, &p.BaseSHA, &p.BaseRef, &metadata); err != nil {
			return false, err
		}
		p.meta, err = reviews.ReadPullMetadata(metadata, p.state)
		if err != nil {
			return false, err
		}
		if pb := p.meta.Branches; pb != nil && pb.HeadRepositoryID == repository {
			if _, ambiguous := byBranch[pb.HeadRef]; ambiguous {
				byBranch[pb.HeadRef] = reviewIdleStackPull{}
			} else {
				byBranch[pb.HeadRef] = p
			}
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}

	base, branch := d.BaseSHA, d.BaseRef
	seen := map[int64]bool{number: true}
	var ancestors []reviewIdleStackPull
	var moved bool
	for branch != b.DeliveryRef {
		p, ok := byBranch[branch]
		if !ok {
			// A retained merged parent is not an open predecessor. A known
			// open prefix can still prove the obligation itself is parked.
			break
		}
		if p.number == 0 || p.state != "open" || seen[p.number] ||
			p.meta.Branches.DeliveryRef != b.DeliveryRef || !sha.MatchString(p.HeadSHA) || !sha.MatchString(p.BaseSHA) {
			return false, nil
		}
		seen[p.number] = true
		ancestors = append(ancestors, p)
		moved = moved || p.HeadSHA != base
		base, branch = p.BaseSHA, p.BaseRef
	}
	if moved {
		return true, nil
	}
	for _, p := range ancestors {
		switch p.meta.MergeStateStatus {
		case "BLOCKED", "BEHIND", "DIRTY", "DRAFT", "UNSTABLE", "HAS_HOOKS":
			return true, nil
		}
		if p.meta.IsDraft != nil && *p.meta.IsDraft {
			return true, nil
		}
		if p.ci == "pending" || p.ci == "failure" {
			if _, known, err := readPRCIStateOnset(ctx, tx, project, p.number, repository, p.PRActionableDebt, p.ci); err != nil || known {
				return known, err
			}
		}
		for _, channel := range c.Channels {
			rounds, err := readRoundControl(ctx, tx, project, p.number, channel)
			if err != nil {
				return false, err
			}
			if rounds.Configured && !rounds.Closed && !roundDone(rounds) {
				return true, nil
			}
		}
	}
	if c.Mode != "stacked" || len(ancestors) == 0 || d.CIFailureSince.IsZero() {
		return false, nil
	}
	// The scheduler can prove parent_moved even when GitHub reports matching
	// branch SHAs (the actual merge base may differ). Read only each lane's
	// newest selection, tied to this head and no older than its CI episode.
	rows, err = tx.QueryContext(ctx, `SELECT h.body FROM review_selection_decision_history h
WHERE h.project_id=? AND h.phase='selection' AND h.last_seen_at>=?
AND h.sequence=(SELECT MAX(latest.sequence) FROM review_selection_decision_history latest
 WHERE latest.project_id=h.project_id AND latest.channel=h.channel AND latest.phase='selection')`, project, d.CIFailureSince.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return false, err
		}
		var decision SelectionDecision
		if json.Unmarshal([]byte(body), &decision) != nil {
			continue
		}
		for _, candidate := range decision.Candidates {
			if candidate.PullNumber == number && candidate.HeadSHA == d.HeadSHA && candidate.Outcome == "held" &&
				(candidate.Reason == "parent_moved" || candidate.Reason == "predecessor_parent_moved") {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}
