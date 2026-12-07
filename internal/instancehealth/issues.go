package instancehealth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
)

const (
	// Steady repeats only rewrite last_seen_at this often.
	seenWriteInterval = time.Hour
	reminderInterval  = 24 * time.Hour
	maxReminders      = 3
	// Resolved issues are kept this long, then pruned in small batches.
	resolvedRetention = 90 * 24 * time.Hour
	servicePrincipal  = "service-instance-health"
)

// Issue is one stored row. It never holds secrets or private paths.
type Issue struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Subject        string `json:"subject,omitempty"`
	Severity       string `json:"severity"`
	State          string `json:"state"`
	FirstSeenAt    string `json:"first_seen_at"`
	LastSeenAt     string `json:"last_seen_at"`
	Occurrences    int64  `json:"occurrences"`
	Detail         string `json:"detail"`
	ResolvedAt     string `json:"resolved_at,omitempty"`
	ResolutionNote string `json:"resolution_note,omitempty"`
	NotifiedAt     string `json:"notified_at,omitempty"`
	Reminders      int    `json:"reminders"`
	LastReminderAt string `json:"last_reminder_at,omitempty"`
	LastPushAt     string `json:"last_push_at,omitempty"`
}

const issueColumns = `id,kind,subject,severity,state,first_seen_at,last_seen_at,occurrences,detail,resolved_at,resolution_note,notified_at,reminders,last_reminder_at,last_push_at`

func scanIssue(row interface{ Scan(...any) error }) (Issue, error) {
	var i Issue
	err := row.Scan(&i.ID, &i.Kind, &i.Subject, &i.Severity, &i.State, &i.FirstSeenAt, &i.LastSeenAt, &i.Occurrences, &i.Detail, &i.ResolvedAt, &i.ResolutionNote, &i.NotifiedAt, &i.Reminders, &i.LastReminderAt, &i.LastPushAt)
	return i, err
}

// observation is one detector's finding that a problem is present now.
type observation struct {
	kind, subject, severity, detail string
	// escalate makes a warning critical once the issue has been open this long.
	escalate time.Duration
	// repeat counts a new discrete occurrence (an unclean start) immediately.
	repeat bool
}

// finding is one detector's complete result for a kind. Open issues of an
// evaluated kind that are neither present nor kept are resolved.
type finding struct {
	kind     string
	ok       bool
	problems []observation
	keep     map[string]bool
	// resolveAfter resolves an open issue once it has not been seen this long,
	// for kinds whose detector reports discrete events rather than a state.
	resolveAfter time.Duration
}

func stamp(t time.Time) string { return core.ReceiptTimestamp(t) }

func parse(value string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return t
}

func newIssueID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", core.Fail("internal_error", "Secure randomness is unavailable.", 500)
	}
	return "health_issue_" + hex.EncodeToString(raw), nil
}

// short keeps a stored or sent text compact and printable.
func short(value string, limit int) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.TrimSpace(value))
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}

// Name is the display identity, kind plus subject.
func (i Issue) Name() string {
	if i.Subject == "" {
		return i.Kind
	}
	return i.Kind + ":" + i.Subject
}

type operators struct {
	home    string
	workers []string
}

func readOperators(ctx context.Context, tx *sql.Tx) (operators, error) {
	var o operators
	err := tx.QueryRowContext(ctx, `SELECT operations_home_project_id FROM instance_health_settings WHERE id=1`).Scan(&o.home)
	if errors.Is(err, sql.ErrNoRows) {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT worker_id FROM instance_operators WHERE project_id=? ORDER BY worker_id LIMIT 16`, o.home)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	for rows.Next() {
		var worker string
		if err = rows.Scan(&worker); err != nil {
			return o, err
		}
		o.workers = append(o.workers, worker)
	}
	return o, rows.Err()
}

// notify sends one Controller notice per operator and reports whether any
// operator received it. A pending notice supersedes older ones for the issue.
func notify(ctx context.Context, tx *sql.Tx, ops operators, issue Issue, key, body string) (bool, error) {
	sent := false
	for _, worker := range ops.workers {
		id, err := inbox.PublishHealthNotice(ctx, tx, core.Scope{ProjectID: ops.home, PrincipalID: servicePrincipal}, "health:"+issue.ID+":"+key, worker, body, issue.ID, true)
		if err != nil {
			return sent, err
		}
		sent = sent || id != ""
	}
	return sent, nil
}

func noticeBody(issue Issue, lead string) string {
	return short(fmt.Sprintf("FireController health %s: [%s] %s. %s First seen %s. Read it with health_issue_read %s (CLI: fc health read %s); close a kind that does not clear itself with health_issue_resolve.", lead, issue.Severity, issue.Name(), issue.Detail, issue.FirstSeenAt, issue.ID, issue.ID), 2000)
}

// reconcile applies detector findings in one transaction: opens, bumps,
// escalates, reminds and resolves issues, and sends operator notices.
func reconcile(ctx context.Context, tx *sql.Tx, now time.Time, findings []finding) error {
	ops, err := readOperators(ctx, tx)
	if err != nil {
		return err
	}
	at := stamp(now)
	for _, f := range findings {
		if !f.ok {
			continue
		}
		present := map[string]bool{}
		for _, o := range f.problems {
			present[o.subject] = true
			if err = observe(ctx, tx, ops, now, o); err != nil {
				return err
			}
		}
		open, err := openIssues(ctx, tx, f.kind)
		if err != nil {
			return err
		}
		for _, issue := range open {
			if present[issue.Subject] {
				continue
			}
			if f.resolveAfter > 0 {
				if now.Sub(parse(issue.LastSeenAt)) < f.resolveAfter {
					continue
				}
			} else if f.keep[issue.Subject] {
				continue
			}
			if err = resolve(ctx, tx, ops, issue, at, "cleared"); err != nil {
				return err
			}
		}
	}
	return remind(ctx, tx, ops, now)
}

func openIssues(ctx context.Context, tx *sql.Tx, kind string) ([]Issue, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues WHERE state='open' AND kind=? ORDER BY subject LIMIT 200`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Issue
	for rows.Next() {
		issue, err := scanIssue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, issue)
	}
	return out, rows.Err()
}

func observe(ctx context.Context, tx *sql.Tx, ops operators, now time.Time, o observation) error {
	at := stamp(now)
	o.subject, o.detail = short(o.subject, 160), short(o.detail, 400)
	issue, err := scanIssue(tx.QueryRowContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues WHERE kind=? AND subject=? AND state='open'`, o.kind, o.subject))
	if errors.Is(err, sql.ErrNoRows) {
		id, err := newIssueID()
		if err != nil {
			return err
		}
		issue = Issue{ID: id, Kind: o.kind, Subject: o.subject, Severity: o.severity, State: "open", FirstSeenAt: at, LastSeenAt: at, Occurrences: 1, Detail: o.detail}
		if sent, err := notify(ctx, tx, ops, issue, "open", noticeBody(issue, "issue opened")); err != nil {
			return err
		} else if sent {
			issue.NotifiedAt = at
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO instance_health_issues(`+issueColumns+`,clear_pushed_at) VALUES(?,?,?,?,?,?,?,?,?,'','',?,0,'','','')`, issue.ID, issue.Kind, issue.Subject, issue.Severity, issue.State, issue.FirstSeenAt, issue.LastSeenAt, issue.Occurrences, issue.Detail, issue.NotifiedAt)
		return err
	}
	if err != nil {
		return err
	}
	severity := o.severity
	if severity == "warning" && o.escalate > 0 && now.Sub(parse(issue.FirstSeenAt)) > o.escalate {
		severity = "critical"
	}
	changed := severity != issue.Severity || o.detail != issue.Detail
	if !o.repeat && !changed && now.Sub(parse(issue.LastSeenAt)) < seenWriteInterval {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE instance_health_issues SET severity=?,detail=?,last_seen_at=?,occurrences=occurrences+1 WHERE id=? AND state='open'`, severity, o.detail, at, issue.ID)
	return err
}

func resolve(ctx context.Context, tx *sql.Tx, ops operators, issue Issue, at, note string) error {
	if ops.home != "" {
		if err := inbox.SupersedeHealthAttention(ctx, tx, ops.home, issue.ID); err != nil {
			return err
		}
	}
	// No resolved notice: it needs no action, and every inbox message wakes
	// its recipient. Superseding the open notices is the whole signal.
	_, err := tx.ExecContext(ctx, `UPDATE instance_health_issues SET state='resolved',resolved_at=?,resolution_note=? WHERE id=? AND state='open'`, at, short(note, 400), issue.ID)
	return err
}

// remind sends a late first notice once operators exist, then up to three
// reminders a day apart while an issue stays open.
func remind(ctx context.Context, tx *sql.Tx, ops operators, now time.Time) error {
	if len(ops.workers) == 0 {
		return nil
	}
	cutoff := stamp(now.Add(-reminderInterval))
	rows, err := tx.QueryContext(ctx, `SELECT `+issueColumns+` FROM instance_health_issues WHERE state='open' AND (notified_at='' OR reminders<? AND max(notified_at,last_reminder_at)<=?) LIMIT 50`, maxReminders, cutoff)
	if err != nil {
		return err
	}
	var due []Issue
	for rows.Next() {
		issue, err := scanIssue(rows)
		if err != nil {
			rows.Close()
			return err
		}
		due = append(due, issue)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	at := stamp(now)
	for _, issue := range due {
		if issue.NotifiedAt == "" {
			sent, err := notify(ctx, tx, ops, issue, "open", noticeBody(issue, "issue opened"))
			if err != nil {
				return err
			}
			if sent {
				if _, err = tx.ExecContext(ctx, `UPDATE instance_health_issues SET notified_at=? WHERE id=?`, at, issue.ID); err != nil {
					return err
				}
			}
			continue
		}
		n := issue.Reminders + 1
		if _, err := notify(ctx, tx, ops, issue, fmt.Sprintf("reminder:%d", n), noticeBody(issue, fmt.Sprintf("reminder %d of %d, still open", n, maxReminders))); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE instance_health_issues SET reminders=?,last_reminder_at=? WHERE id=?`, n, at, issue.ID); err != nil {
			return err
		}
	}
	return nil
}

// pruneResolved drops old resolved rows in one bounded batch.
func pruneResolved(ctx context.Context, tx *sql.Tx, now time.Time) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM instance_health_issues WHERE id IN (SELECT id FROM instance_health_issues WHERE state='resolved' AND last_seen_at<? ORDER BY last_seen_at LIMIT 100)`, stamp(now.Add(-resolvedRetention)))
	return err
}

// ObserveControllerFault opens (or re-sees) a controller_fault the service
// itself detects, notifying the instance operators like a reported one.
func ObserveControllerFault(ctx context.Context, store *core.Store, subject, detail string) error {
	return store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		ops, err := readOperators(ctx, tx)
		if err != nil {
			return err
		}
		return observe(ctx, tx, ops, time.Now().UTC(), observation{kind: "controller_fault", subject: subject, severity: "warning", escalate: reportEscalate, detail: detail})
	})
}
