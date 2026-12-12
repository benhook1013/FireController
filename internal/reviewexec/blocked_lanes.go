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
	// Recipient, when set, is who must act instead of the PR's review owner:
	// the worker whose explicit request went stale.
	Recipient string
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
	pulls, err := blockedPullsFor(ctx, tx, since, restackHolds, restackRunning.Load())
	if err != nil {
		return nil, err
	}
	// Where auto-restack runs, a moved or merged parent is the owner's to fix
	// only once a restack tried and hit a conflict (or kept failing); a clean
	// restack stays silent. Without it a moved parent is the owner's at once
	// and a merged parent stays silent, as before.
	out := pulls[:0]
	now := time.Now()
	for _, p := range pulls {
		switch {
		case !slices.Contains(restackHolds, p.Reason):
			out = append(out, p)
		case restackRunning.Load():
			if outcome := lastRestack(p.ProjectID, p.PullNumber, p.Head, now); outcome == "conflict" || outcome == "failed" {
				out = append(out, p)
			}
		case slices.Contains(ownerFixedHolds, p.Reason):
			out = append(out, p)
		}
	}
	return out, nil
}

// blockedPullsFor is BlockedPulls for the given selection hold reasons. With
// withBlockers (auto-restack running), a PR held on a restack hold also counts,
// whatever it owes itself, when a PR stacked on it still owes a review and is
// held behind it (predecessor_unfinished): restacking it is the only way that
// PR can move. Candidates come in walk (queue) order, so parents come first.
// Every stale queued PR counts, not only the next in line: Ben replaced the
// next-in-line rule (62bfccee, B10) on 12 Dec 2026 after it stranded #140,
// #163 and #143.
func blockedPullsFor(ctx context.Context, tx *sql.Tx, since time.Time, holds []string, withBlockers bool) ([]BlockedPull, error) {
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
		// blocker is the PR, held on its stack, that a PR owing a review
		// waits behind; it counts whatever it owes itself.
		blocker bool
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
			if c.Outcome == "held" && slices.Contains(holds, c.Reason) && sha.MatchString(c.HeadSHA) {
				found = append(found, held{project: project, name: name, channel: channel, repository: repository.Int64, candidate: c})
			}
			if withBlockers && c.Outcome == "held" && c.Reason == "predecessor_unfinished" && c.BlockingPullNumber > 0 {
				j := slices.IndexFunc(decision.Candidates, func(b SelectionCandidateDecision) bool { return b.PullNumber == c.BlockingPullNumber })
				if j < 0 || decision.Candidates[j].Outcome != "held" || !slices.Contains(holds, decision.Candidates[j].Reason) || !sha.MatchString(decision.Candidates[j].HeadSHA) {
					continue
				}
				// Counts only while the waiting PR still owes this lane a review.
				state, err := channelProgress(ctx, tx, project, repository.Int64, c.PullNumber, channel)
				if err != nil {
					if ctx.Err() != nil {
						rows.Close()
						return nil, ctx.Err()
					}
					continue
				}
				if state.RoundsConfigured && state.RoundsComplete || !state.RoundsConfigured && state.Covered {
					continue
				}
				found = append(found, held{project: project, name: name, channel: channel, repository: repository.Int64, candidate: decision.Candidates[j], blocker: true})
			}
		}
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	var out []BlockedPull
	for _, h := range found {
		// No review owed on this lane: the merge gate still enforces the
		// stack, so an idle PR's stale base troubles nobody yet, unless a PR
		// owing a review waits behind it.
		if !h.blocker {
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
		}
		i := slices.IndexFunc(out, func(b BlockedPull) bool {
			return b.ProjectID == h.project && b.PullNumber == h.candidate.PullNumber && b.Head == h.candidate.HeadSHA && b.Reason == h.candidate.Reason
		})
		if i >= 0 && slices.Contains(out[i].Lanes, h.channel) {
			continue
		}
		if i < 0 {
			out = append(out, BlockedPull{ProjectID: h.project, ProjectName: h.name, PullNumber: h.candidate.PullNumber, Head: h.candidate.HeadSHA, Reason: h.candidate.Reason})
			i = len(out) - 1
		}
		out[i].Lanes = append(out[i].Lanes, h.channel)
	}
	unanswered, err := unansweredHostedPulls(ctx, tx, since)
	if err != nil {
		return nil, err
	}
	stale, err := staleExplicitRequests(ctx, tx, since)
	if err != nil {
		return nil, err
	}
	return append(append(out, unanswered...), stale...), nil
}

// unansweredHostedReplyAge bounds how old an ended reply-wait chain may be and
// still count as current blocked work rather than history.
const unansweredHostedReplyAge = 7 * 24 * time.Hour

// unansweredHostedPulls returns open PRs whose newest Hosted operation is a
// reply-pending hold whose wait ended (window, re-ask or generation cap, or a
// refused replacement) without filing a replacement. Only the owner can unblock
// it, by checking CodeRabbit and requesting the review again; a newer request,
// a new head or closing the PR clears it.
func unansweredHostedPulls(ctx context.Context, tx *sql.Tx, since time.Time) ([]BlockedPull, error) {
	present, err := hostedReplyWaitsPresent(ctx, tx)
	if err != nil || !present {
		return nil, err
	}
	cutoff := since.Add(-unansweredHostedReplyAge).UTC().Format(time.RFC3339Nano)
	rows, err := tx.QueryContext(ctx, `SELECT o.project_id,p.name,o.pull_number,o.head_sha FROM review_operations o JOIN projects p ON p.id=o.project_id
 JOIN review_hosted_reply_waits w ON w.operation_id=o.id
 WHERE o.channel='hosted' AND o.state='held' AND o.reason=? AND w.state IN ('expired','replied') AND w.replacement_operation_id='' AND w.updated_at>=?
 AND NOT `+HostedPullClosedSQL("o")+`
 AND NOT EXISTS(SELECT 1 FROM review_operations n WHERE n.project_id=o.project_id AND n.pull_number=o.pull_number AND n.channel='hosted' AND n.id<>o.id AND (n.created_at>o.created_at OR n.created_at=o.created_at AND n.id>o.id))
 ORDER BY o.project_id,o.pull_number LIMIT 200`, HostedReplyWaitReason, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BlockedPull
	for rows.Next() {
		var b BlockedPull
		if err := rows.Scan(&b.ProjectID, &b.ProjectName, &b.PullNumber, &b.Head); err != nil {
			return nil, err
		}
		if !sha.MatchString(b.Head) {
			continue
		}
		b.Reason, b.Lanes = HostedReplyWaitReason, []string{"hosted"}
		out = append(out, b)
	}
	return out, rows.Err()
}

// staleRequestNoticeFor is shorter than the owned-condition first reminder
// (one hour), so a stale explicit request is one notice, never a reminder.
const staleRequestNoticeFor = 50 * time.Minute

// staleExplicitRequests returns explicit review requests that ended held
// target_changed (the PR moved to a new head before the review started) and
// are still their PR lane's newest operation, so their requester learns to ask
// again for the current head. Automatic requests are excluded: the scheduler
// asks again by itself. The requester is told once: the condition lasts less
// than the hour before the first owned-condition reminder and then clears
// silently, as do a newer request and closing the PR.
func staleExplicitRequests(ctx context.Context, tx *sql.Tx, since time.Time) ([]BlockedPull, error) {
	// since is the monitor's lane freshness bound, 30 minutes before now.
	cutoff := since.Add(30*time.Minute - staleRequestNoticeFor).UTC().Format(time.RFC3339Nano)
	rows, err := tx.QueryContext(ctx, `SELECT o.project_id,p.name,o.pull_number,o.head_sha,o.channel,o.worker_id FROM review_operations o JOIN projects p ON p.id=o.project_id
 WHERE o.state='held' AND o.reason='target_changed' AND o.updated_at>=? AND o.worker_id<>''
 AND NOT `+HostedPullClosedSQL("o")+`
 AND NOT EXISTS(SELECT 1 FROM review_selections s JOIN review_automatic_selections a ON a.selection_id=s.id AND a.project_id=s.project_id WHERE s.project_id=o.project_id AND s.operation_id=o.id)
 AND NOT EXISTS(SELECT 1 FROM review_operations n WHERE n.project_id=o.project_id AND n.pull_number=o.pull_number AND n.channel=o.channel AND n.id<>o.id AND (n.created_at>o.created_at OR n.created_at=o.created_at AND n.id>o.id))
 AND NOT EXISTS(SELECT 1 FROM worker_retirements r WHERE r.project_id=o.project_id AND r.worker_id=o.worker_id)
 ORDER BY o.project_id,o.pull_number LIMIT 200`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BlockedPull
	for rows.Next() {
		var b BlockedPull
		var channel string
		if err := rows.Scan(&b.ProjectID, &b.ProjectName, &b.PullNumber, &b.Head, &channel, &b.Recipient); err != nil {
			return nil, err
		}
		if !sha.MatchString(b.Head) {
			continue
		}
		b.Reason, b.Lanes = "target_changed", []string{channel}
		out = append(out, b)
	}
	return out, rows.Err()
}
