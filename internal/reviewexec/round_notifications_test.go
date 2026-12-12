package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func roundNoticeFixture(t *testing.T) *attemptFixture {
	t.Helper()
	f := roundFixture(t)
	if err := inbox.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO workers(project_id,id,name) VALUES(?,'lane-owner','Lane owner')`, attemptProject); err != nil {
		t.Fatal(err)
	}
	roundHook(t, f, func(ctx context.Context, tx *sql.Tx) error {
		return reviews.AutoFollow(ctx, tx, core.Scope{ProjectID: attemptProject, WorkerID: "lane-owner"}, 2)
	})
	return f
}

func roundNotices(t *testing.T, f *attemptFixture) (all, pending int, latest string) {
	t.Helper()
	db := f.store.DB()
	if err := db.QueryRow(`SELECT count(*),COALESCE(sum(inactive=0),0) FROM inbox_attention WHERE kind='rounds' AND pull_number=2 AND lane='cli'`).Scan(&all, &pending); err != nil {
		t.Fatal(err)
	}
	if all > 0 {
		if err := db.QueryRow(`SELECT m.body FROM inbox_messages m JOIN inbox_attention a ON a.project_id=m.project_id AND a.message_id=m.id
 WHERE a.kind='rounds' AND m.recipient_worker_id='lane-owner' ORDER BY m.sequence DESC LIMIT 1`).Scan(&latest); err != nil {
			t.Fatal(err)
		}
	}
	return all, pending, latest
}

func roundClose(t *testing.T, f *attemptFixture, scope core.Scope, revision int64, key string) {
	t.Helper()
	if _, err := f.e.ConfigureRoundControl(t.Context(), scope, key, 2, "cli", RoundControlRequest{ExpectedRevision: &revision, Action: "close"}); err != nil {
		t.Fatal(err)
	}
}

// Closing and reopening tell the lane's worker; a newer notice supersedes an
// unread older one, and changes that do not alter its next step stay silent.
func TestRoundChangeNoticeCoalescesAndStaysSilentOtherwise(t *testing.T) {
	f := roundNoticeFixture(t)
	admin := f.scope(t, attemptProject, f.admin, true)
	roundGrant(t, f, 2, "cli", 0, 0, 2, "open")
	if all, _, _ := roundNotices(t, f); all != 0 {
		t.Fatal("opening an unconfigured lane notified", all)
	}
	roundClose(t, f, admin, 1, "close")
	all, pending, body := roundNotices(t, f)
	if all != 1 || pending != 1 || !strings.Contains(body, "PR #2 CLI review rounds: the lane was closed.") || !strings.Contains(body, "reviews rounds read --pr 2 --channel cli") {
		t.Fatal("close notice", all, pending, body)
	}
	roundGrant(t, f, 2, "cli", 2, 0, 3, "reopen")
	all, pending, body = roundNotices(t, f)
	if all != 2 || pending != 1 || !strings.Contains(body, "the lane was reopened, with a limit of 3 total with 0 taken.") {
		t.Fatal("reopen notice did not supersede the close notice", all, pending, body)
	}
	setRoundTaper(t, f, 2, "cli", 3, 1, "retune")
	roundGrant(t, f, 2, "cli", 4, 0, 5, "raise")
	roundGrant(t, f, 2, "cli", 5, 0, 1, "lower-with-room")
	if all, _, _ := roundNotices(t, f); all != 2 {
		t.Fatal("a taper retune, raise or lowering that leaves room notified", all)
	}
	// The worker that makes the change is not told about it.
	roundClose(t, f, followingScope(t, f, "lane-owner"), 6, "self-close")
	if all, _, _ := roundNotices(t, f); all != 2 {
		t.Fatal("the changing worker was notified of its own change", all)
	}
}

// Lowering the limit to the rounds already taken stops new reviews, so the
// worker is told; the same lowering with room left is silent (above).
func TestRoundChangeNoticeLimitLoweredBelowTaken(t *testing.T) {
	f := roundNoticeFixture(t)
	scope := f.scope(t, attemptProject, f.admin, true)
	roundHook(t, f, func(ctx context.Context, tx *sql.Tx) error {
		before := roundRecord{RoundControl: RoundControl{ProjectID: attemptProject, PullNumber: 2, Channel: "cli", Configured: true, Revision: 1, Epoch: 1, Maximum: 3, Used: 1}}
		after := before
		after.Revision, after.Maximum = 2, 1
		return notifyRoundChange(ctx, tx, scope, 2, "cli", before, after)
	})
	if _, _, body := roundNotices(t, f); !strings.Contains(body, "the limit was lowered to 1 total with 1 taken, so no new CLI review will start.") {
		t.Fatal("lowered notice", body)
	}
}
