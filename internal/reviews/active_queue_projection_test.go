package reviews

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewqueueprojection"
)

func TestActiveQueueProjectionMigratesAndPaginatesThroughWriter(t *testing.T) {
	f := newAPIFixture(t)
	exerciseActiveQueueProjectionMigration(t, f, nil)
}

func exerciseActiveQueueProjectionMigration(t *testing.T, f *apiFixture, beforeMigration func()) {
	t.Helper()
	ctx := t.Context()
	base := importBase(f) + "/queue/active"
	a, b, c := samplePull(1, "one"), samplePull(2, "two"), samplePull(3, "three")
	a.State, c.State = "open", "open"
	f.observe(t, reviewRequest(0, []PullInput{a, b, c}), "active-domain-predecessor")
	read := func(path string) ActiveQueueResponse {
		t.Helper()
		w := f.call("GET", path, f.readToken, "", nil)
		var page ActiveQueueResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("active page failed: %d %s", w.Code, w.Body.String())
		}
		return page
	}
	first := read(base + "?limit=1")
	if len(first.Items) != 1 || first.Items[0].Number != 1 || !first.HasMore || first.Cursor == "" {
		t.Fatalf("unqualified predecessor page: %+v", first)
	}
	if beforeMigration != nil {
		beforeMigration()
	}
	if err := EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal("restart compatibility", err)
	}
	continuation := base + "?limit=1&cursor=" + url.QueryEscape(first.Cursor)
	if r := read(continuation); r.SnapshotID != first.SnapshotID || len(r.Items) != 1 || r.Items[0].Number != 3 || r.HasMore {
		t.Fatalf("predecessor cursor did not survive migration: %+v", r)
	}
	update := queueEditRequest(first.Revision, []QueuePullInput{{Number: 2, Title: "now open", State: "open", CIState: "unknown", Mergeability: "unknown"}}, []RetiredPull{{Number: 1, Reason: "defunct"}})
	if w := queueEditHTTP(f, update, "active-domain-real-write"); w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	post := read(base + "?limit=2")
	if post.SnapshotID == first.SnapshotID || len(post.Items) != 2 || post.Items[0].Number != 2 || post.Items[1].Number != 3 {
		t.Fatalf("new projection not published with workspace: %+v", post)
	}
	db := f.store.DB()
	if err := validateProjectionBoth(t, ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO metadata VALUES (?,?)", core.ReviewHistoryFloorPrefix+f.project, "2"); err != nil {
		t.Fatal(err)
	}
	if w := f.call("GET", continuation, f.readToken, "", nil); w.Code != 404 {
		t.Fatal(w.Code, w.Body.String())
	}
	// Below-floor projections remain inert until bounded cleanup gets to them.
	if err := validateProjectionBoth(t, ctx, db); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 3, 1); err == nil {
		t.Fatal("prune accepted a floor not retained by the project")
	}
	for _, malformed := range []string{"2tail", "02", "+2", "2 ", "2.0", "0", "-2", "9223372036854775808"} {
		if _, err := tx.Exec("UPDATE metadata SET value=? WHERE key=?", malformed, core.ReviewHistoryFloorPrefix+f.project); err != nil {
			t.Fatal(err)
		}
		if n, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 2, 2); n != 0 || err == nil {
			t.Fatalf("malformed durable floor %q authorized cleanup: %d %v", malformed, n, err)
		}
	}
	if _, err := tx.Exec("UPDATE metadata SET value='2' WHERE key=?", core.ReviewHistoryFloorPrefix+f.project); err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM review_active_queue_snapshots WHERE project_id=? AND snapshot_id=?)`, f.project, first.SnapshotID).Scan(&linked); err != nil || !linked {
		t.Fatal("invalid floor checks did not preserve the original link", linked, err)
	}

	if n, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 2, 2); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	if err := validateProjectionBoth(t, ctx, tx); err != nil {
		t.Fatal(err)
	}
	for _, step := range []int{1, 1, 1, 0} {
		if writes, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 2, 1); writes != step || err != nil {
			t.Fatal(writes, step, err)
		}
		if err := validateProjectionBoth(t, ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM review_active_queue_snapshots WHERE project_id=? AND snapshot_id=?", f.project, post.SnapshotID); err != nil {
		t.Fatal(err)
	}
	if w := f.call("GET", base, f.readToken, "", nil); w.Code != 500 {
		t.Fatal("missing readable link was not rejected", w.Code, w.Body.String())
	}
}

func TestActiveQueueProjectionReactivatesPartiallyCollectedVersion(t *testing.T) {
	f := newAPIFixture(t)
	ctx := t.Context()
	if err := EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	a, b := samplePull(1, "one"), samplePull(2, "two")
	a.State, b.State = "open", "open"
	f.observe(t, reviewRequest(0, []PullInput{a, b}), "projection-reactivation-initial")
	db := f.store.DB()
	version := func() (id string) {
		t.Helper()
		if err := db.QueryRow(`SELECT version_id FROM review_active_queue_snapshots a JOIN review_workspace w USING(project_id,snapshot_id) WHERE a.project_id=?`, f.project).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return
	}
	before := version()
	update := func(revision int64, state, key string) {
		t.Helper()
		q := queueEditRequest(revision, []QueuePullInput{{Number: 1, Title: "one", State: state, CIState: "unknown", Mergeability: "unknown"}}, nil)
		if w := queueEditHTTP(f, q, key); w.Code != 201 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	update(1, "merged", "projection-reactivation-mark")
	if version() == before {
		t.Fatal("state change retained old sparse order")
	}
	if _, err := db.Exec("INSERT INTO metadata VALUES (?,?)", core.ReviewHistoryFloorPrefix+f.project, "2"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if n, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 2, 3); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	var gc, remain int
	if err := tx.QueryRow(`SELECT gc_pending,(SELECT count(*) FROM review_active_queue_positions WHERE project_id=?1 AND version_id=?2) FROM review_active_queue_versions WHERE project_id=?1 AND id=?2`, f.project, before).Scan(&gc, &remain); err != nil || gc != 1 || remain != 1 {
		t.Fatal(gc, remain, err)
	}
	if err := validateProjectionBoth(t, ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	update(2, "open", "projection-reactivation-resume")
	if version() != before {
		t.Fatal("identical sparse order did not reactivate its exact identity")
	}
	if err := validateProjectionBoth(t, ctx, db); err != nil {
		t.Fatal(err)
	}
}

// validateProjectionBoth checks that the bounded backup validation agrees with
// the full image validation on these small fixtures (all inside its window).
func validateProjectionBoth(t *testing.T, ctx context.Context, q HistoryQuery) error {
	t.Helper()
	full := ValidateActiveQueueProjectionImage(ctx, q)
	bounded := ValidateActiveQueueProjectionBackup(ctx, q)
	if (full == nil) != (bounded == nil) {
		t.Fatalf("bounded backup validation disagrees with full validation: full=%v bounded=%v", full, bounded)
	}
	return full
}
