package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
)

// PullStackWait says one review lane of a PR is held because an earlier PR in
// its stack is not ready: the scheduler's own predecessor_unfinished hold, read
// from the lane's latest selection walk. Reason is the blocking PR's hold
// (parent_moved when its base is stale).
type PullStackWait struct {
	Channel    string `json:"channel"`
	PullNumber int64  `json:"pull_number"`
	Reason     string `json:"reason"`
	head       string
}

// readStackWaits returns, per PR, the lanes whose latest selection walk held it
// behind an earlier PR. Provider-free; empty when the scheduler has recorded
// no walk yet (or its history table is absent).
func readStackWaits(ctx context.Context, tx *sql.Tx, project string) (map[int64][]PullStackWait, error) {
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='review_selection_decision_history')`).Scan(&present); err != nil || !present {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT channel,body FROM review_selection_decision_history WHERE sequence IN (SELECT max(sequence) FROM review_selection_decision_history WHERE project_id=? AND phase='selection' GROUP BY channel) ORDER BY channel`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type candidate struct {
		PullNumber int64  `json:"pull_number"`
		HeadSHA    string `json:"head_sha"`
		Outcome    string `json:"outcome"`
		Reason     string `json:"reason"`
		Blocking   int64  `json:"blocking_pull_number"`
	}
	out := map[int64][]PullStackWait{}
	for rows.Next() {
		var channel, body string
		if err := rows.Scan(&channel, &body); err != nil {
			return nil, err
		}
		var decision struct {
			Candidates []candidate `json:"candidates"`
		}
		if json.Unmarshal([]byte(body), &decision) != nil {
			continue
		}
		for _, c := range decision.Candidates {
			if c.Outcome != "held" || c.Reason != "predecessor_unfinished" || c.Blocking <= 0 || !canonicalReviewSHA(c.HeadSHA) {
				continue
			}
			reason := "predecessor_unfinished"
			if i := slices.IndexFunc(decision.Candidates, func(b candidate) bool { return b.PullNumber == c.Blocking }); i >= 0 && decision.Candidates[i].Outcome == "held" && decision.Candidates[i].Reason != "" {
				reason = decision.Candidates[i].Reason
			}
			out[c.PullNumber] = append(out[c.PullNumber], PullStackWait{Channel: channel, PullNumber: c.Blocking, Reason: reason, head: c.HeadSHA})
		}
	}
	return out, rows.Err()
}

// stackWaitsFor keeps only the waits recorded for the PR's displayed head.
func stackWaitsFor(waits map[int64][]PullStackWait, number int64, head string) []PullStackWait {
	var out []PullStackWait
	for _, w := range waits[number] {
		if w.head == head {
			out = append(out, w)
		}
	}
	return out
}
