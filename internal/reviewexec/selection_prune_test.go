package reviewexec

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// closePullForRetention records PR pull of project as merged long ago.
func closePullForRetention(t *testing.T, store *core.Store, project string, pull int64) {
	t.Helper()
	var repository int64
	if err := store.DB().QueryRow(`SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?1,'review_snapshot_closed',(SELECT coalesce(max(revision),0)+1 FROM review_snapshots WHERE project_id=?1),?3,'native-executor','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','` + strings.Repeat("a", 64) + `')`,
		`INSERT INTO review_pull_versions(project_id,number,version_revision,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json) VALUES(?1,?2,(SELECT revision FROM review_snapshots WHERE project_id=?1 AND snapshot_id='review_snapshot_closed'),'Retained','merged','','main','','success','mergeable',1,0,0,'[]','[]')`,
		`INSERT INTO review_pull_memberships(project_id,number,start_revision,end_revision,version_revision,position) SELECT ?1,?2,revision,NULL,revision,0 FROM review_snapshots WHERE project_id=?1 AND snapshot_id='review_snapshot_closed'`,
		`INSERT INTO review_current_pulls(project_id,number,start_revision,position) SELECT ?1,?2,revision,0 FROM review_snapshots WHERE project_id=?1 AND snapshot_id='review_snapshot_closed'`,
	} {
		if _, err := store.DB().Exec(stmt, project, pull, repository); err != nil {
			t.Fatal(stmt, err)
		}
	}
}

func TestPruneHeldSelectionsKeepsNewestPerChannel(t *testing.T) {
	f, held := sourceRetryFixture(t)
	later := time.Now().Add(time.Hour)
	// The channel's newest selection stays: retry and supersession read it.
	if n, err := PruneHeldSelections(t.Context(), f.store, later, false); err != nil || n != (SelectionPruneReport{}) {
		t.Fatal("newest selection pruned", n, err)
	}
	newer := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
	for _, stmt := range []string{
		`CREATE TEMP TABLE newer AS SELECT * FROM review_selections WHERE id=?1`,
		`UPDATE newer SET id='review_selection_newer',created_at='` + newer + `',updated_at='` + newer + `'`,
		`INSERT INTO review_selections SELECT * FROM newer`,
	} {
		if _, err := f.store.DB().Exec(stmt, held.ID); err != nil {
			t.Fatal(stmt, err)
		}
	}
	events := int64(attemptCount(t, f.store, `SELECT count(*) FROM events WHERE resource_id=? AND event_type LIKE 'review.selection_%'`, held.ID))
	want := SelectionPruneReport{Selections: 1, Automatic: 1, Events: events}
	if events < 2 {
		t.Fatal("fixture has no selection events", events)
	}
	if n, err := PruneHeldSelections(t.Context(), f.store, time.Now().Add(-time.Hour), false); err != nil || n != (SelectionPruneReport{}) {
		t.Fatal("selection inside the horizon pruned", n, err)
	}
	if n, err := PruneHeldSelections(t.Context(), f.store, later, true); err != nil || n != want || attemptCount(t, f.store, `SELECT count(*) FROM review_selections`) != 2 {
		t.Fatal("dry run miscounted or deleted", n, err)
	}
	if n, err := PruneHeldSelections(t.Context(), f.store, later, false); err != nil || n != want {
		t.Fatal("old held selection not pruned", n, err)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_selections WHERE id='review_selection_newer'`) != 1 ||
		attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections WHERE selection_id=?`, held.ID) != 0 ||
		attemptCount(t, f.store, `SELECT count(*) FROM events WHERE resource_id=?`, held.ID) != 0 {
		t.Fatal("pruning removed the wrong rows")
	}
}

func TestPruneSourceRefreshesKeepsLatestCompletedOfClosedPR(t *testing.T) {
	f := newAttemptFixture(t)
	f.configure(t, attemptProject, "test-capability", 0, false)
	cancel, done := refreshStart(t, f, &refreshTestReader{})
	first := refreshEnqueue(t, f, "first", refreshRequest())
	refreshWait(t, f, first.ID, "completed")
	second := refreshEnqueue(t, f, "second", refreshRequest())
	refreshWait(t, f, second.ID, "completed")
	refreshStop(t, cancel, done)
	later := time.Now().Add(time.Hour)
	report := InternalsPruneReport{}
	if err := PruneSourceRefreshes(t.Context(), f.store, later, false, report); err != nil || len(report) != 0 {
		t.Fatal("refresh of an open PR pruned", report, err)
	}
	closePullForRetention(t, f.store, attemptProject, refreshRequest().PullNumber)
	events := int64(attemptCount(t, f.store, `SELECT count(*) FROM events WHERE resource_id=?`, first.ID))
	if err := PruneSourceRefreshes(t.Context(), f.store, later, false, report); err != nil || report["review_source_refreshes"] != 1 || report["events"] != events || events < 2 {
		t.Fatal("superseded refresh of a closed PR not pruned", report, events, err)
	}
	if latest := refreshRead(t, f, second.ID); latest.State != "completed" || attemptCount(t, f.store, `SELECT count(*) FROM review_source_refreshes WHERE id=?`, first.ID) != 0 {
		t.Fatal("latest refresh lost or superseded kept", latest)
	}
}

// Two selections in the same millisecond tie under julianday; the newer one
// by its full stored time must be the one kept.
func TestNewestChannelSelectionsOrdersWithinOneMillisecond(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE review_selections(project_id TEXT,channel TEXT,id TEXT,created_at TEXT);
INSERT INTO review_selections VALUES('p','cli','z-earlier','2026-12-05T13:00:00.1231Z'),('p','cli','a-later','2026-12-05T13:00:00.1235Z')`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got, err := newestChannelSelections(t.Context(), tx)
	if err != nil || got != `["a-later"]` {
		t.Fatal("same-millisecond selections chose the wrong newest", got, err)
	}
}
