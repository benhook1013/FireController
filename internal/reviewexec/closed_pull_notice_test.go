package reviewexec

import (
	"context"
	"database/sql"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// Closing a PR unmerged retires its findings notice while the findings stay
// undecided; reopening it brings the notice back.
func TestClosedPullRetiresUnhandledFindingsNotice(t *testing.T) {
	f, a, evidence := completionNoticeFixture(t, "hosted", true)
	if _, err := f.e.Advance(t.Context(), a.ProjectID, a.ID, a.Revision, "completed", "capture_retained", ""); err != nil {
		t.Fatal(err)
	}
	if state := adjudicationRead(t, f, evidence.ID); state.Finalized {
		t.Fatal("fixture has no undecided findings", state)
	}
	publish := func(state string) {
		t.Helper()
		pull := projectionPull(2)
		pull.State = state
		pull.Complete, pull.CIState, pull.Mergeability = false, "", ""
		if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			pins, err := reviews.PinSourceMetadata(ctx, tx, a.ProjectID, []int64{pull.Number})
			if err != nil {
				return err
			}
			_, err = reviews.PublishSourceStatus(ctx, tx, core.Scope{ProjectID: a.ProjectID, PrincipalID: "service-lifecycle-sync"}, a.Anchor.RepositoryID, pins, []reviews.SourceStatus{{Pull: pull}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	pending := func() int {
		t.Helper()
		return attemptCount(t, f.store, `SELECT count(*) FROM inbox_attention WHERE evidence_id=? AND inactive=0`, evidence.ID)
	}
	if pending() != 1 {
		t.Fatal("fixture lacks a pending findings notice")
	}
	publish("closed")
	if pending() != 0 {
		t.Fatal("closing the PR did not retire its findings notice")
	}
	if state := adjudicationRead(t, f, evidence.ID); state.Finalized {
		t.Fatal("closing the PR changed finding decisions", state)
	}
	publish("open")
	if pending() != 1 {
		t.Fatal("reopening the PR did not restore its findings notice")
	}
}
