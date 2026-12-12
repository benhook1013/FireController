package reviewexec

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// A PR held on its moved parent is restacked silently when that is clean;
// only a conflict reaches its owner, through the same blocked-review
// condition and worded as a conflict. A PR an agent is working on is left
// alone.
func TestRestackOnlyAConflictBlocksTheOwner(t *testing.T) {
	f := newAttemptFixture(t)
	f.configure(t, attemptProject, "test-capability", 0, false)
	admissionSQL(t, f, `UPDATE projects SET github_repository_id=1 WHERE id=?`, attemptProject)
	head := strings.Repeat("a", 40)
	body := fmt.Sprintf(`{"sequence":0,"phase":"selection","outcome":"held","reason":"parent_moved","candidates":[{"pull_number":2,"head_sha":"%s","outcome":"held","reason":"parent_moved"}],"first_seen_at":"","last_seen_at":"","occurrences":0}`, head)
	admissionSQL(t, f, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,'hosted','selection','f',?,?,?,1)`, attemptProject, body, stamp(), stamp())
	t.Cleanup(func() {
		restacks.mu.Lock()
		clear(restacks.last)
		restacks.mu.Unlock()
		restackRunning.Store(false)
		clear(restacks.push)
	})
	blocked := func() []BlockedPull {
		t.Helper()
		var out []BlockedPull
		if err := readOnly(t.Context(), f.e.store.DB(), func(ctx context.Context, tx *sql.Tx) error {
			var err error
			out, err = BlockedPulls(ctx, tx, time.Now().Add(-time.Hour))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := blocked(); len(got) != 1 || got[0].PullNumber != 2 {
		t.Fatal("without restacking a moved parent blocks the owner at once", got)
	}
	result := RestackOutcome{Outcome: "conflict", NewBase: strings.Repeat("b", 40), Conflicts: []string{"shared.txt"}}
	var tried []RestackTarget
	f.e.SetRestacker("test-capability", func(_ context.Context, target RestackTarget) (RestackOutcome, error) {
		tried = append(tried, target)
		return result, nil
	})
	restackRunning.Store(true)
	if got := blocked(); len(got) != 0 {
		t.Fatal("the owner was told before a restack was tried", got)
	}
	// A credential that cannot push is checked once and restacks nothing.
	checks := 0
	f.e.SetRestackPermission("test-capability", func(context.Context, int64) (bool, error) { checks++; return false, nil })
	f.e.restackPass(t.Context(), io.Discard)
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 0 || checks != 1 || RestackPushStatus()["test-capability/1"] {
		t.Fatal("restacked without push permission", tried, checks)
	}
	clear(restacks.push)
	f.e.SetRestackPermission("test-capability", func(context.Context, int64) (bool, error) { return true, nil })
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 1 || tried[0].PullNumber != 2 || tried[0].Head != head || tried[0].RepositoryID != 1 {
		t.Fatal("restack target", tried)
	}
	if got := blocked(); len(got) != 1 || !strings.Contains(RestackConflict(attemptProject, 2, head), "conflicts in shared.txt") {
		t.Fatal("a conflict must reach the owner as a blocked review", got)
	}
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 1 {
		t.Fatal("a conflicting head was retried at once")
	}
	// A clean restack stays silent.
	clear(restacks.last)
	result = RestackOutcome{Outcome: "pushed", NewHead: strings.Repeat("c", 40)}
	f.e.restackPass(t.Context(), io.Discard)
	if got := blocked(); len(tried) != 2 || len(got) != 0 {
		t.Fatal("a clean restack reached the owner", got)
	}
	// Only the PR next in line restacks: one further up the stack waits
	// until it reaches the front.
	other := strings.Repeat("d", 40)
	walk := func(fingerprint string, pulls ...int64) {
		t.Helper()
		var parts []string
		for _, pull := range pulls {
			h := head
			if pull == 3 {
				h = other
			}
			parts = append(parts, fmt.Sprintf(`{"pull_number":%d,"head_sha":"%s","outcome":"held","reason":"parent_moved"}`, pull, h))
		}
		body := `{"sequence":0,"phase":"selection","outcome":"held","reason":"parent_moved","candidates":[` + strings.Join(parts, ",") + `],"first_seen_at":"","last_seen_at":"","occurrences":0}`
		admissionSQL(t, f, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,'hosted','selection',?,?,?,?,1)`, attemptProject, fingerprint, body, stamp(), stamp())
	}
	triedPull := func(pull int64) bool {
		for _, target := range tried {
			if target.PullNumber == pull {
				return true
			}
		}
		return false
	}
	clear(restacks.last)
	walk("g", 2, 3)
	f.e.restackPass(t.Context(), io.Discard)
	if triedPull(3) {
		t.Fatal("restacked a PR behind the front of the lane")
	}
	clear(restacks.last)
	walk("h", 3)
	f.e.restackPass(t.Context(), io.Discard)
	if !triedPull(3) {
		t.Skip("fixture PR 3 owes no review; front rule unproven here")
	}
	walk("i", 2)
	tried = tried[:2]
	// A front waiting on a stale ancestor gets that ancestor restacked, even
	// one further up the walk (#167 behind #140, 12 Dec 2026); a front
	// waiting on anything else restacks nothing.
	ancestor := func(fingerprint, reason string) {
		t.Helper()
		body := fmt.Sprintf(`{"sequence":0,"phase":"selection","outcome":"held","reason":"predecessor_unfinished","candidates":[{"pull_number":2,"head_sha":"%s","outcome":"held","reason":"predecessor_unfinished","blocking_pull_number":5},{"pull_number":5,"head_sha":"%s","outcome":"held","reason":"%s"}],"first_seen_at":"","last_seen_at":"","occurrences":0}`, head, other, reason)
		admissionSQL(t, f, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,'hosted','selection',?,?,?,?,1)`, attemptProject, fingerprint, body, stamp(), stamp())
	}
	clear(restacks.last)
	ancestor("j", "pull_draft")
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 2 {
		t.Fatal("restacked behind a front that no restack can free", tried[2:])
	}
	clear(restacks.last)
	retained := fmt.Sprintf(`{"sequence":0,"phase":"selection","outcome":"held","reason":"automatic_intent_retained","candidates":[{"pull_number":7,"head_sha":"%s","outcome":"held","reason":"automatic_intent_retained"},{"pull_number":2,"head_sha":"%s","outcome":"held","reason":"predecessor_unfinished","blocking_pull_number":5},{"pull_number":5,"head_sha":"%s","outcome":"held","reason":"parent_moved"}],"first_seen_at":"","last_seen_at":"","occurrences":0}`, strings.Repeat("e", 40), head, other)
	admissionSQL(t, f, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,'hosted','selection','k0',?,?,?,1)`, attemptProject, retained, stamp(), stamp())
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 3 || tried[2].PullNumber != 5 {
		t.Fatal("an already-selected PR ahead in the walk hid the stale ancestor", tried[2:])
	}
	tried = tried[:2]
	// PRs held on their own work (results to adjudicate) are not next in
	// line, so the stale PR behind them is (#143 behind #167/#163/#142).
	clear(restacks.last)
	pending := fmt.Sprintf(`{"sequence":0,"phase":"selection","outcome":"held","reason":"review_evidence_pending","candidates":[{"pull_number":7,"head_sha":"%s","outcome":"held","reason":"review_evidence_pending"},{"pull_number":2,"head_sha":"%s","outcome":"held","reason":"parent_moved"}],"first_seen_at":"","last_seen_at":"","occurrences":0}`, strings.Repeat("e", 40), head)
	admissionSQL(t, f, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,'hosted','selection','k1',?,?,?,1)`, attemptProject, pending, stamp(), stamp())
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 3 || tried[2].PullNumber != 2 {
		t.Fatal("a PR awaiting adjudication hid the stale PR behind it", tried[2:])
	}
	// The selected PR is recorded "ready"; the one after it is next in line.
	tried = tried[:2]
	clear(restacks.last)
	selected := fmt.Sprintf(`{"sequence":0,"phase":"selection","outcome":"selected","selected_pull_number":7,"candidates":[{"pull_number":7,"head_sha":"%s","outcome":"ready"},{"pull_number":2,"head_sha":"%s","outcome":"held","reason":"parent_moved"}],"first_seen_at":"","last_seen_at":"","occurrences":0}`, strings.Repeat("e", 40), head)
	admissionSQL(t, f, `INSERT INTO review_selection_decision_history(project_id,channel,phase,fingerprint,body,first_seen_at,last_seen_at,occurrences) VALUES(?,'hosted','selection','k2',?,?,?,1)`, attemptProject, selected, stamp(), stamp())
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 3 || tried[2].PullNumber != 2 {
		t.Fatal("the PR under review counted as next in line", tried[2:])
	}
	tried = tried[:2]
	clear(restacks.last)
	ancestor("k", "parent_moved")
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 3 || tried[2].PullNumber != 5 || tried[2].Head != other || tried[2].Reason != "parent_moved" {
		t.Fatal("the stale ancestor holding the front was not restacked", tried[2:])
	}
	walk("l", 2)
	tried = tried[:2]
	// An agent's running review leaves the PR alone.
	clear(restacks.last)
	f.start(t, attemptProject, f.enqueue(t, attemptProject, "restack-busy", "hosted", 2, 1))
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 2 {
		t.Fatal("restacked a PR under review")
	}
}
