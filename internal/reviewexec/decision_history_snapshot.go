package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"time"
)

const decisionCandidatesLimit = 100

type SelectionCandidateDecision struct {
	PullNumber         int64  `json:"pull_number"`
	HeadSHA            string `json:"head_sha,omitempty"`
	Outcome            string `json:"outcome"`
	Reason             string `json:"reason,omitempty"`
	BlockingPullNumber int64  `json:"blocking_pull_number,omitempty"`
}
type SelectionDecision struct {
	Sequence           int64                        `json:"sequence"`
	Phase              string                       `json:"phase"`
	SelectionID        string                       `json:"selection_id,omitempty"`
	Outcome            string                       `json:"outcome"`
	Reason             string                       `json:"reason,omitempty"`
	SelectedPullNumber int64                        `json:"selected_pull_number,omitempty"`
	Candidates         []SelectionCandidateDecision `json:"candidates"`
	FirstSeenAt        string                       `json:"first_seen_at"`
	LastSeenAt         string                       `json:"last_seen_at"`
	Occurrences        int64                        `json:"occurrences"`
}

// DecisionHistorySchemaStatements supplies exact schema definitions to backup validation.
func DecisionHistorySchemaStatements() []string {
	return []string{
		`CREATE TABLE review_selection_decision_history(sequence INTEGER PRIMARY KEY AUTOINCREMENT,project_id TEXT NOT NULL REFERENCES projects(id),channel TEXT NOT NULL CHECK(channel IN ('cli','hosted')),phase TEXT NOT NULL CHECK(phase IN ('selection','automatic_plan')),fingerprint TEXT NOT NULL,body TEXT NOT NULL CHECK(length(CAST(body AS BLOB))<=65536),first_seen_at TEXT NOT NULL,last_seen_at TEXT NOT NULL,occurrences INTEGER NOT NULL CHECK(occurrences>=1))`,
		`CREATE INDEX review_selection_decision_lane ON review_selection_decision_history(project_id,channel,sequence DESC)`,
	}
}
func validSelectionDecision(d SelectionDecision) bool {
	if d.Phase != "selection" && d.Phase != "automatic_plan" || !identifier.MatchString(d.Outcome) || len(d.Outcome) > 128 || d.Reason != "" && (!identifier.MatchString(d.Reason) || len(d.Reason) > 128) || d.SelectionID != "" && !validRunID(d.SelectionID) || d.SelectedPullNumber < 0 || d.SelectedPullNumber > 2147483647 || len(d.Candidates) > decisionCandidatesLimit {
		return false
	}
	if d.Phase == "selection" && d.SelectionID == "" || d.Phase == "automatic_plan" && (d.SelectionID != "" || d.SelectedPullNumber != 0) || (d.Outcome == "selected") != (d.SelectedPullNumber != 0) {
		return false
	}
	seen := map[int64]bool{}
	for _, p := range d.Candidates {
		if p.PullNumber < 1 || p.PullNumber > 2147483647 || seen[p.PullNumber] || p.HeadSHA != "" && !sha.MatchString(p.HeadSHA) || !identifier.MatchString(p.Outcome) || len(p.Outcome) > 128 || p.Reason != "" && (!identifier.MatchString(p.Reason) || len(p.Reason) > 128) || p.BlockingPullNumber < 0 || p.BlockingPullNumber > 2147483647 {
			return false
		}
		seen[p.PullNumber] = true
	}
	return true
}

// Retain legacy offsets and fractional precision; the SQL age key needs
// the fixed-width whole-seconds prefix.
func decisionHistoryTime(value string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, value)
	const wholeSeconds = "2006-01-02T15:04:05"
	_, offset := at.Zone()
	// Go accepts a zone minute of 60 and carries it into the hour, but
	// SQLite rejects that spelling and cannot construct the age key.
	if err == nil && value[len(value)-1] != 'Z' && value[len(value)-2] >= '6' {
		return time.Time{}, false
	}
	return at, err == nil && len(value) > len(wholeSeconds) &&
		value[:len(wholeSeconds)] == at.Format(wholeSeconds) &&
		offset > -15*60*60 && offset < 15*60*60
}

// The live history and retained snapshot must agree on the exact body and
// on the canonical timestamp format understood by the SQL age key.
func validatedSelectionDecision(phase, fingerprint, body, first, last string, count int64) (SelectionDecision, bool) {
	var d SelectionDecision
	sum := sha256.Sum256([]byte(body))
	ft, firstOK := decisionHistoryTime(first)
	lt, lastOK := decisionHistoryTime(last)
	if len(body) > 65536 || json.Unmarshal([]byte(body), &d) != nil || !validSelectionDecision(d) ||
		phase != d.Phase || fingerprint != hex.EncodeToString(sum[:]) || !firstOK || !lastOK || lt.Before(ft) || count < 1 {
		return SelectionDecision{}, false
	}
	d.FirstSeenAt, d.LastSeenAt, d.Occurrences = first, last, count
	return d, true
}

func ValidateDecisionHistorySnapshot(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT sequence,phase,fingerprint,CASE WHEN length(CAST(body AS BLOB))<=65536 THEN body END,first_seen_at,last_seen_at,occurrences FROM review_selection_decision_history`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var phase, fingerprint, body, first, last string
		var sequence, count int64
		if err = rows.Scan(&sequence, &phase, &fingerprint, &body, &first, &last, &count); err != nil {
			return err
		}
		if _, ok := validatedSelectionDecision(phase, fingerprint, body, first, last, count); !ok || sequence < 1 {
			return invalid()
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var oversized int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT project_id,channel FROM review_selection_decision_history GROUP BY project_id,channel HAVING count(*)>256)`).Scan(&oversized); err != nil {
		return err
	}
	if oversized != 0 {
		return invalid()
	}
	return nil
}
