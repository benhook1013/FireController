package reviews

import (
	"database/sql"
	"testing"
)

func TestOrdinaryCompactPartialInventoryOmitsBrowserDisplayCounts(t *testing.T) {
	f := newAPIFixture(t)
	run := nativeUndecidedRun("compact-partial", 1)
	run.Outcome, run.Complete, run.Attributable = "failed", false, false
	mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &run})
	var pull PullResponse
	nativeRead(t, f, "/pulls/1", &pull)
	if len(pull.Pull.RecentRuns) != 1 || pull.Pull.RecentRuns[0].RetainedUndecided != nil {
		t.Fatal("compact summary must not claim an inventory it did not read")
	}
	currentFindingsDisplayRead(t, f, "/pulls/1", &pull)
	if len(pull.Pull.RecentRuns) != 1 {
		t.Fatal("optional display must preserve the compact summary")
	}
	if count := pull.Pull.RecentRuns[0].RetainedUndecided; count != nil && *count != 1 {
		t.Fatal("optional display returned the wrong undecided inventory")
	}
	// The HTTP path can omit the optional lookup on timeout; independently
	// require successful enrichment against the very same retained snapshot.
	ctx := t.Context()
	tx, err := f.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := attachRunDisplay(ctx, tx, f.project, pull.SnapshotID, pull.Pull.RecentRuns); err != nil {
		t.Fatal(err)
	}
	if count := pull.Pull.RecentRuns[0].RetainedUndecided; count == nil || *count != 1 {
		t.Fatal("successful display lookup must include the retained undecided inventory")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var timeline RunsResponse
	nativeRead(t, f, "/pulls/1/runs?view=timeline&limit=10", &timeline)
	if len(timeline.Items) != 1 || timeline.Items[0].RetainedUndecided == nil || *timeline.Items[0].RetainedUndecided != 1 {
		t.Fatal("timeline must expose the actual retained undecided inventory")
	}
}
