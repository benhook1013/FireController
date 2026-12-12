package retention

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func TestRetainedQueueOrdersFollowTheirSnapshotOrConfiguration(t *testing.T) {
	ctx := t.Context()
	project := "project-fixture"
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err = reviews.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err = reviewexec.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	put := func(query string, args ...any) {
		t.Helper()
		if _, err := store.DB().ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	put(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES(?,'Fixture',1,'test/retention')`, project)
	now := time.Now().UTC()
	old, fresh := stamp(now.Add(-31*24*time.Hour)), stamp(now)
	pruned := core.NewID("review_snapshot")
	anchored := core.NewID("review_snapshot")
	floor := core.NewID("review_snapshot")
	current := core.NewID("review_snapshot")
	for i, snapshot := range []string{pruned, anchored, floor, current} {
		revision := i + 1
		stored := old
		if snapshot == current {
			stored = fresh
		}
		put(`INSERT INTO review_snapshots VALUES(?,?,?,1,'fixture',?,?,printf('%064d',?))`, project, snapshot, revision, stored, stored, revision)
		number := revision * 10
		put(`INSERT INTO review_pull_versions(project_id,number,version_revision,title,state,head_sha,base_ref,base_sha,ci_state,mergeability,complete,run_count,attempt_count,recent_runs_json,latest_attempts_json)
 VALUES(?,?,?,'Fixture','open','','main','','unknown','unknown',0,0,0,'[]','[]')`, project, number, revision)
		// Install end revisions once their foreign-key target snapshot exists.
		if revision > 1 {
			put(`UPDATE review_pull_memberships SET end_revision=? WHERE project_id=? AND start_revision=?`, revision, project, revision-1)
		}
		put(`INSERT INTO review_pull_memberships VALUES(?,?,?,NULL,?,0)`, project, number, revision, revision)
		if snapshot == current {
			put(`INSERT INTO review_current_pulls(project_id,number,start_revision,position) VALUES(?,?,?,0)`, project, number, revision)
		}
	}
	put(`INSERT INTO review_workspace VALUES(?,4,?)`, project, current)
	put(`CREATE TABLE test_retained_proof(project_id TEXT,snapshot_id TEXT,FOREIGN KEY(project_id,snapshot_id) REFERENCES review_snapshots(project_id,snapshot_id))`)
	put(`INSERT INTO test_retained_proof VALUES(?,?)`, project, anchored)
	if err = reviews.MigrateQueueMembership(ctx, store); err != nil {
		t.Fatal(err)
	}
	configOnly, err := reviews.RetainQueueMembership(ctx, store.DB(), project, []int64{50})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = reviews.RetainQueueMembership(ctx, store.DB(), project, []int64{60}); err != nil {
		t.Fatal(err)
	}
	put(`INSERT INTO review_execution_config VALUES(?,1,json_object('expected_revision',0,'capability_id','fixture','mode','independent','queue',?,'channels',json('["hosted"]'),'paused',json('false')))`, project, configOnly)
	put(`INSERT INTO review_execution_config SELECT project_id,2,json_object('expected_revision',1,'capability_id','fixture','mode','independent','queue',queue_version,'channels',json('["hosted"]'),'paused',json('false')) FROM review_queue_snapshots WHERE project_id=? AND snapshot_id=?`, project, current)
	count := func(query string, args ...any) int64 {
		t.Helper()
		var got int64
		if err := store.DB().QueryRowContext(ctx, query, args...).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	cutoff := now.Add(-30 * 24 * time.Hour)
	dry := &pass{store: store, dryRun: true, deleted: make(map[string]int64)}
	if err = pruneReviewHistory(ctx, dry, cutoff); err != nil {
		t.Fatal(err)
	}
	if dry.deleted["review_snapshots"] != 1 || dry.deleted["review_queue_versions"] != 1 ||
		count(`SELECT count(*) FROM review_queue_snapshots`) != 4 || count(`SELECT count(*) FROM review_queue_versions`) != 6 {
		t.Fatalf("dry run did not recognize the orphan without deleting: %+v", dry.deleted)
	}
	actual := &pass{store: store, deleted: make(map[string]int64)}
	if err = pruneReviewHistory(ctx, actual, cutoff); err != nil {
		t.Fatal(err)
	}
	if actual.deleted["review_snapshots"] != 1 || actual.deleted["review_queue_versions"] != 2 {
		t.Fatalf("wrong actual prune counts: %+v", actual.deleted)
	}
	if count(`SELECT count(*) FROM review_queue_snapshots WHERE snapshot_id=?`, pruned) != 0 ||
		count(`SELECT count(*) FROM review_queue_snapshots WHERE snapshot_id IN (?,?,?)`, anchored, floor, current) != 3 ||
		count(`SELECT count(*) FROM review_queue_versions`) != 4 ||
		count(`SELECT count(*) FROM review_queue_versions WHERE queue_json IN ('[20]','[30]','[40]','[50]')`) != 4 {
		t.Fatal("pruning removed retained proof or execution order, or left the orphan link")
	}
}
