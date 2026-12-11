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
	// An agent's running review leaves the PR alone.
	clear(restacks.last)
	f.start(t, attemptProject, f.enqueue(t, attemptProject, "restack-busy", "hosted", 2, 1))
	f.e.restackPass(t.Context(), io.Discard)
	if len(tried) != 2 {
		t.Fatal("restacked a PR under review")
	}
}
