package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"
)

// BlockedPull is one open PR that an automatic review lane tried to review
// and could not, for a reason its owner has to fix. Lanes names every lane
// held on it; Head is the PR head the hold applies to.
type BlockedPull struct {
	ProjectID   string
	ProjectName string
	PullNumber  int64
	Head        string
	Reason      string
	Lanes       []string
}

// ownerFixedHolds are lane holds only the PR's owner can clear. A
// parent_moved hold reaches here only after selection's same-base repair
// failed, so the child really is not on its parent's head (or GitHub
// refused the repair).
var ownerFixedHolds = []string{"parent_moved"}

// BlockedPulls reads each review lane's latest selection decision seen at or
// after since and returns the PRs it held for an owner-fixed reason, when that
// lane still owes the PR a review. A lane that is not scanning (paused, or no
// longer reaching the PR) has no recent decision, so its PRs drop out and
// their conditions clear. Read-only; provider-free.
func BlockedPulls(ctx context.Context, tx *sql.Tx, since time.Time) ([]BlockedPull, error) {
	rows, err := tx.QueryContext(ctx, `SELECT h.project_id,p.name,p.github_repository_id,h.channel,h.body FROM review_selection_decision_history h JOIN projects p ON p.id=h.project_id
 WHERE h.sequence IN (SELECT max(sequence) FROM review_selection_decision_history WHERE phase='selection' GROUP BY project_id,channel)
 AND h.last_seen_at>=? ORDER BY h.project_id,h.channel LIMIT 200`, since.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	type held struct {
		project, name, channel string
		repository             int64
		candidate              SelectionCandidateDecision
	}
	var found []held
	for rows.Next() {
		var project, name, channel, body string
		var repository sql.NullInt64
		if err = rows.Scan(&project, &name, &repository, &channel, &body); err != nil {
			rows.Close()
			return nil, err
		}
		var decision SelectionDecision
		if json.Unmarshal([]byte(body), &decision) != nil || !repository.Valid {
			continue
		}
		for _, c := range decision.Candidates {
			if c.Outcome == "held" && slices.Contains(ownerFixedHolds, c.Reason) && sha.MatchString(c.HeadSHA) {
				found = append(found, held{project, name, channel, repository.Int64, c})
			}
		}
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	var out []BlockedPull
	for _, h := range found {
		// No review owed on this lane: the merge gate still enforces the
		// stack, so an idle PR's stale base troubles nobody yet.
		state, err := channelProgress(ctx, tx, h.project, h.repository, h.candidate.PullNumber, h.channel)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue // Unreadable progress proves nothing owed; next check retries.
		}
		if state.RoundsConfigured && state.RoundsComplete || !state.RoundsConfigured && state.Covered {
			continue
		}
		i := slices.IndexFunc(out, func(b BlockedPull) bool {
			return b.ProjectID == h.project && b.PullNumber == h.candidate.PullNumber && b.Head == h.candidate.HeadSHA && b.Reason == h.candidate.Reason
		})
		if i < 0 {
			out = append(out, BlockedPull{ProjectID: h.project, ProjectName: h.name, PullNumber: h.candidate.PullNumber, Head: h.candidate.HeadSHA, Reason: h.candidate.Reason})
			i = len(out) - 1
		}
		out[i].Lanes = append(out[i].Lanes, h.channel)
	}
	return out, nil
}
