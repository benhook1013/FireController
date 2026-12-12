package instancehealth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/logring"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// Triage is the evidence a controller_fault arrives with, gathered by plain
// lookups of stores the controller already keeps. It is rebuilt on each read,
// never stored, and makes no provider call. GitHub answers and log lines are
// process memory, so after a restart they cover only the new process.
type Triage struct {
	Reference       string   `json:"reference,omitempty"`
	PullNumber      int64    `json:"pull_number,omitempty"`
	Channel         string   `json:"channel,omitempty"`
	FaultClass      string   `json:"fault_class,omitempty"`
	LikelyCause     string   `json:"likely_cause"`
	GitHubAnswers   []string `json:"github_answers"`
	ReviewAnswers   []string `json:"review_answers"`
	Deploys         []string `json:"deploys"`
	EarlierThisWeek []string `json:"earlier_this_week"`
	LogLines        []string `json:"log_lines"`
}

var (
	triageReference = regexp.MustCompile(`[a-z]+(_[a-z]+)*_[0-9a-f]{32}$`)
	triageCode      = regexp.MustCompile(`\b[a-z]+(_[a-z]+)+\b`)
)

const (
	triageWindow    = 24 * time.Hour
	triageWeek      = 7 * 24 * time.Hour
	triageDeployGap = 30 * time.Minute
)

type triageOperation struct {
	id, attempt, channel, state, reason, updated string
	pull                                         int64
}

// buildTriage gathers the bundle for one controller_fault issue as of now.
func buildTriage(ctx context.Context, tx *sql.Tx, issue Issue, now time.Time) (*Triage, error) {
	if issue.Kind != "controller_fault" {
		return nil, nil
	}
	t := &Triage{GitHubAnswers: []string{}, ReviewAnswers: []string{}, Deploys: []string{}, EarlierThisWeek: []string{}, LogLines: []string{}}
	project, _, _ := strings.Cut(issue.Subject, "/")
	t.Reference = triageReference.FindString(issue.Subject)
	first := parse(issue.FirstSeenAt)
	if first.IsZero() {
		first = now
	}
	op, err := triageResolve(ctx, tx, project, t.Reference)
	if err != nil {
		return nil, err
	}
	since := first.Add(-triageWindow)
	if op != nil {
		t.PullNumber, t.Channel = op.pull, op.channel
		if op.reason != "" {
			t.FaultClass = op.reason
		}
		if t.ReviewAnswers, err = triageReviewAnswers(ctx, tx, project, op.pull, since); err != nil {
			return nil, err
		}
		for _, a := range reviewprovider.RecentGitHubAnswers(op.pull, since, 8) {
			t.GitHubAnswers = append(t.GitHubAnswers, githubAnswerLine(a))
		}
	}
	if t.FaultClass == "" {
		t.FaultClass = triageCode.FindString(issue.Detail)
	}
	if t.Deploys, err = triageDeploys(ctx, tx, first, now); err != nil {
		return nil, err
	}
	if t.EarlierThisWeek, err = triageEarlier(ctx, tx, issue, t.FaultClass, first); err != nil {
		return nil, err
	}
	needles := []string{t.Reference}
	if op != nil {
		needles = append(needles, op.id, op.attempt, fmt.Sprintf("PR #%d", op.pull), fmt.Sprintf("pull_number=%d", op.pull))
	}
	if lines := logring.Default.Match(since, 12, needles...); lines != nil {
		t.LogLines = lines
	}
	t.LikelyCause = likelyCause(t, op, first, now)
	return t, nil
}

func triageResolve(ctx context.Context, tx *sql.Tx, project, reference string) (*triageOperation, error) {
	query := ""
	switch {
	case strings.HasPrefix(reference, "review_operation_"):
		query = `SELECT id,attempt_id,channel,state,reason,updated_at,pull_number FROM review_operations WHERE project_id=? AND id=?`
	case strings.HasPrefix(reference, "review_attempt_"):
		query = `SELECT o.id,o.attempt_id,o.channel,o.state,o.reason,o.updated_at,o.pull_number FROM review_execution_attempts a JOIN review_operations o ON o.id=a.operation_id WHERE a.project_id=? AND a.id=?`
	default:
		return nil, nil
	}
	var op triageOperation
	err := tx.QueryRowContext(ctx, query, project, reference).Scan(&op.id, &op.attempt, &op.channel, &op.state, &op.reason, &op.updated, &op.pull)
	if errors.Is(err, sql.ErrNoRows) || err != nil && strings.Contains(err.Error(), "no such table") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

// triageReviewAnswers lists the PR's latest review transitions: how the
// controller read each CodeRabbit (Hosted or CLI) answer.
func triageReviewAnswers(ctx context.Context, tx *sql.Tx, project string, pull int64, since time.Time) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.created_at,o.channel,t.state,t.reason FROM review_execution_transitions t
JOIN review_execution_attempts a ON a.id=t.attempt_id JOIN review_operations o ON o.id=a.operation_id
WHERE o.project_id=? AND o.pull_number=? AND t.created_at>=? ORDER BY t.created_at DESC LIMIT 8`, project, pull, stamp(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var at, channel, state, reason string
		if err := rows.Scan(&at, &channel, &state, &reason); err != nil {
			return nil, err
		}
		line := fmt.Sprintf("%s %s %s", clock(at), channel, state)
		if reason != "" {
			line += " (" + reason + ")"
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

func githubAnswerLine(a reviewprovider.GitHubAnswer) string {
	status := fmt.Sprintf("HTTP %d", a.Status)
	switch {
	case a.Gated:
		status = "held locally (rate-limit floor)"
	case a.Status == 0:
		status = "no answer (network or timeout)"
	}
	line := fmt.Sprintf("%s %s %s", a.At.Format("15:04:05Z"), status, a.Path)
	if a.Remaining >= 0 {
		line += fmt.Sprintf(", %d requests left", a.Remaining)
	}
	return line
}

// triageDeploys lists daemon starts (each deploy or restart) in the 24 hours
// before the report.
func triageDeploys(ctx context.Context, tx *sql.Tx, first, now time.Time) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT started_at,clean_shutdown,stopped_at FROM instance_boots WHERE started_at>=? AND started_at<=? ORDER BY started_at DESC LIMIT 20`, stamp(first.Add(-triageWindow)), stamp(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var started, stopped string
		var clean bool
		if err := rows.Scan(&started, &clean, &stopped); err != nil {
			return nil, err
		}
		line := "started " + clock(started)
		switch {
		case stopped == "":
			line += ", still running"
		case clean:
			line += ", stopped cleanly " + clock(stopped)
		default:
			line += ", did not stop cleanly"
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

// triageEarlier lists other controller faults this week of the same class:
// the same error or reason code in the detail, or the same operation reason.
func triageEarlier(ctx context.Context, tx *sql.Tx, issue Issue, class string, first time.Time) ([]string, error) {
	if class == "" {
		return []string{}, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues WHERE kind='controller_fault' AND id<>? AND first_seen_at>=? AND first_seen_at<=? ORDER BY first_seen_at DESC LIMIT 200`, issue.ID, stamp(first.Add(-triageWeek)), stamp(first))
	if err != nil {
		return nil, err
	}
	others, err := scanIssues(rows)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, other := range others {
		match := strings.Contains(other.Detail, class)
		if !match {
			project, _, _ := strings.Cut(other.Subject, "/")
			op, err := triageResolve(ctx, tx, project, triageReference.FindString(other.Subject))
			if err != nil {
				return nil, err
			}
			match = op != nil && op.reason == class
		}
		if match && len(out) < 10 {
			out = append(out, fmt.Sprintf("%s %s (%s): %s", clock(other.FirstSeenAt), other.ID, other.State, short(other.Detail, 120)))
		}
	}
	return out, nil
}

// likelyCause applies fixed rules, most specific first. It names a cause only
// from the evidence above; otherwise it says so.
func likelyCause(t *Triage, op *triageOperation, first, now time.Time) string {
	for _, a := range reviewprovider.RecentGitHubAnswers(t.PullNumber, first.Add(-time.Hour), 50) {
		if t.PullNumber == 0 {
			break
		}
		if a.Status >= 500 {
			return fmt.Sprintf("GitHub was failing: HTTP %d on %s shortly before the report.", a.Status, a.Path)
		}
		if a.Gated || (a.Status == 403 || a.Status == 429) && a.Remaining == 0 {
			return "GitHub rate limit: requests for this PR were refused or held just before the report."
		}
	}
	if op != nil && (op.state == "rate_limited" || strings.Contains(op.reason, "allowance") || strings.Contains(op.reason, "cooldown") || strings.Contains(op.reason, "quota")) {
		return fmt.Sprintf("CodeRabbit limit: the operation stopped with %s (%s).", op.state, op.reason)
	}
	// A class already seen this week is named before a deploy is blamed: a
	// deploy shortly before one more case of a recurring fault is chance.
	recurring := len(t.EarlierThisWeek)
	if op != nil && op.reason == "hosted_finished_incomplete" {
		cause := "CodeRabbit finished but the parser couldn't read its review (likely a CodeRabbit layout change). Read it with review_hosted_unread_read."
		if recurring > 0 {
			cause = fmt.Sprintf("Recurring parser gap: CodeRabbit finished but the parser couldn't read its review (likely a CodeRabbit layout change), %d more time(s) this week. Read it with review_hosted_unread_read.", recurring)
		}
		return cause
	}
	if recurring > 0 && t.FaultClass != "" {
		return fmt.Sprintf("Recurring controller fault: %s was reported %d more time(s) this week.", t.FaultClass, recurring)
	}
	if recent := recentStart(t.Deploys, first); recent != "" {
		return "Our deploy or restart at " + recent + " came just before the report; check whether it recovers on its own."
	}
	return "Unknown: no GitHub error, CodeRabbit limit, recent deploy or earlier case of this class was found."
}

// recentStart names the latest daemon start within triageDeployGap before
// the report, if any.
func recentStart(deploys []string, first time.Time) string {
	for _, d := range deploys {
		at, ok := strings.CutPrefix(d, "started ")
		if !ok {
			continue
		}
		at, _, _ = strings.Cut(at, ",")
		when, err := time.Parse("2006-01-02 15:04Z", at)
		if err != nil {
			continue
		}
		if !when.After(first) && first.Sub(when) <= triageDeployGap {
			return at
		}
	}
	return ""
}

// clock shows a stored time as a short UTC date and minute.
func clock(value string) string {
	t := parse(value)
	if t.IsZero() {
		return value
	}
	return t.UTC().Format("2006-01-02 15:04Z")
}

// Text is the bundle as plain lines for an inbox alert.
func (t *Triage) Text() string {
	if t == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Likely cause: %s", t.LikelyCause)
	section := func(name string, lines []string) {
		if len(lines) == 0 {
			fmt.Fprintf(&b, "\n%s: none.", name)
			return
		}
		fmt.Fprintf(&b, "\n%s:", name)
		for _, l := range lines {
			fmt.Fprintf(&b, "\n- %s", l)
		}
	}
	if t.PullNumber > 0 {
		fmt.Fprintf(&b, "\nPR #%d, %s lane.", t.PullNumber, t.Channel)
	}
	section("GitHub's last answers", t.GitHubAnswers)
	section("CodeRabbit's last answers (as the controller read them)", t.ReviewAnswers)
	section("Deploys and restarts in the last 24h", t.Deploys)
	section("Same fault class earlier this week", t.EarlierThisWeek)
	section("Matching log lines", t.LogLines)
	return b.String()
}
