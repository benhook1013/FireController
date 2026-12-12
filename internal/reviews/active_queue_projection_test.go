package reviews

import (
	"context"
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewqueueprojection"
)

func TestActiveQueueProjectionCandidateBackfillAndPinnedSeek(t *testing.T) {
	f := newAPIFixture(t)
	a, b, c := samplePull(1, "one"), samplePull(2, "two"), samplePull(3, "three")
	a.State = "open"
	b.State = "merged"
	c.State = "open"
	f.observe(t, reviewRequest(0, []PullInput{a, b, c}), "projection-initial")
	db := f.store.DB()
	var project, old string
	if err := db.QueryRow("SELECT project_id,snapshot_id FROM review_workspace").Scan(&project, &old); err != nil {
		t.Fatal(err)
	}
	if r := queueEditHTTP(f, queueEditRequest(1, []QueuePullInput{{Number: 2, Title: "now open", State: "open", CIState: "unknown", Mergeability: "unknown"}}, []RetiredPull{{Number: 1, Reason: "defunct"}}), "projection-updated"); r.Code != 201 {
		t.Fatal(r.Code, r.Body.String())
	}
	var newest string
	if err := db.QueryRow("SELECT snapshot_id FROM review_workspace WHERE project_id=?", project).Scan(&newest); err != nil {
		t.Fatal(err)
	}

	if r := queueEditHTTP(f, queueEditRequest(2, []QueuePullInput{{Number: 2, Title: "changed title only", State: "open", CIState: "unknown", Mergeability: "unknown"}}, nil), "projection-fact-only"); r.Code != 201 {
		t.Fatal(r.Code, r.Body.String())
	}
	var factOnly string
	if err := db.QueryRow("SELECT snapshot_id FROM review_workspace WHERE project_id=?", project).Scan(&factOnly); err != nil {
		t.Fatal(err)
	}

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := ValidateActiveQueueProjectionLayout(t.Context(), tx, false); err != nil {
		t.Fatal(err)
	}
	for _, ddl := range activeQueueProjectionDDL {
		if _, err = tx.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	if err := ValidateActiveQueueProjectionLayout(ctx, tx, true); err != nil {
		t.Fatal(err)
	}
	if err := ValidateActiveQueueProjectionLayout(ctx, tx, false); err == nil {
		t.Fatal("predecessor layout accepted hidden projection")
	}
	if err := validateProjectionBoth(t, ctx, tx, false); err == nil {
		t.Fatal("snapshot without projection link accepted")
	}
	stage := func(snapshot string) {
		t.Helper()
		if err := stageActiveQueueProjection(ctx, tx, project, snapshot); err != nil {
			t.Fatal(err)
		}
	}
	link := func(snapshot string) (version string) {
		t.Helper()
		if err := tx.QueryRow("SELECT version_id FROM review_active_queue_snapshots WHERE project_id=? AND snapshot_id=?", project, snapshot).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return
	}
	stage(old)
	linkForOld := link(old)
	stage(newest)
	stage(factOnly)
	page := func(snapshot string, position, limit int) []int64 {
		t.Helper()
		var revision int64
		if err := tx.QueryRow("SELECT revision FROM review_snapshots WHERE project_id=? AND snapshot_id=?", project, snapshot).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		pairs, err := readActiveQueuePairs(ctx, tx, activeQueueProjectionRead, project, link(snapshot), position, limit)
		if err != nil {
			t.Fatal(err)
		}
		out := []int64{}
		for _, pair := range pairs {
			var n, count int64
			var title, head, base, ci, merge string
			var pos int
			if err := tx.QueryRow(activeQueueProjectionFact, project, pair.Number, revision, pair.Position).Scan(&n, &title, &head, &base, &ci, &merge, &pos, &count); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return out
	}
	assert := func(got, want []int64) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("eligible pulls got %v want %v", got, want)
		}
	}
	assert(page(old, -1, 1), []int64{1})
	assert(page(old, 0, 2), []int64{3})
	assert(page(newest, -1, 3), []int64{2, 3})
	if link(old) == link(newest) {
		t.Fatal("modified eligibility reused old version")
	}

	const checkpoint = "projection-test-checkpoint"
	if _, err := tx.Exec(`INSERT INTO review_snapshots
	  (project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256)
	  SELECT project_id,?,revision+1,repository_id,source,observed_at,recorded_at,payload_sha256
	  FROM review_snapshots WHERE project_id=? AND snapshot_id=?`, checkpoint, project, factOnly); err != nil {
		t.Fatal(err)
	}
	w := newHistorySnapshotWrite(project, 4)
	w.pending["run-only"] = historyCurrentChange{spec: historyRunRecord}
	if err := stageActiveQueueProjectionFromWriter(ctx, tx, w, checkpoint, 3); err != nil {
		t.Fatal(err)
	}
	shared := link(newest)
	if link(factOnly) != shared {
		t.Fatal("a title-only update duplicated eligibility")
	}
	var oldTitle, newTitle string
	if err := tx.QueryRow("SELECT title FROM review_pulls WHERE project_id=? AND snapshot_id=? AND number=2", project, newest).Scan(&oldTitle); err != nil {
		t.Fatal(err)
	}
	var ignoredN, ignoredCount int64
	var ignoredHead, ignoredBase, ignoredCI, ignoredMerge string
	var ignoredPos int
	pairs, err := readActiveQueuePairs(ctx, tx, activeQueueProjectionRead, project, shared, -1, 1)
	if err != nil || len(pairs) != 1 {
		t.Fatalf("missing shared eligible row: %v %v", pairs, err)
	}
	if err := tx.QueryRow(activeQueueProjectionFact, project, 2, 3, pairs[0].Position).Scan(&ignoredN, &newTitle, &ignoredHead, &ignoredBase, &ignoredCI, &ignoredMerge, &ignoredPos, &ignoredCount); err != nil {
		t.Fatal(err)
	}
	if oldTitle == newTitle || newTitle != "changed title only" {
		t.Fatal("shared eligibility did not preserve distinct pinned facts", oldTitle, newTitle)
	}
	if link(checkpoint) != shared {
		t.Fatal("unchanged ordered eligibility did not reuse the version")
	}
	assert(page(checkpoint, -1, 3), []int64{2, 3})
	var versions, positions, links int
	measure := func(v, p, l int) {
		t.Helper()
		if err := tx.QueryRow(`SELECT (SELECT count(*) FROM review_active_queue_versions), (SELECT count(*) FROM review_active_queue_positions), (SELECT count(*) FROM review_active_queue_snapshots)`).Scan(&versions, &positions, &links); err != nil || versions != v || positions != p || links != l {
			t.Fatalf("versions/positions/links %d/%d/%d want %d/%d/%d: %v", versions, positions, links, v, p, l, err)
		}
	}
	measure(2, 4, 4)
	if err := validateProjectionBoth(t, ctx, tx, false); err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range []string{old, newest, factOnly, checkpoint} {
		if err := validateActiveQueueProjectionSnapshot(ctx, tx, project, snapshot, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec("SAVEPOINT integrity_probe"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM review_active_queue_positions WHERE project_id=? AND version_id=? AND number=2", project, shared); err != nil {
		t.Fatal(err)
	}
	if err := validateActiveQueueProjectionSnapshot(ctx, tx, project, newest, false); err == nil {
		t.Fatal("omitted membership accepted")
	}
	if _, err := tx.Exec("ROLLBACK TO integrity_probe"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE review_active_queue_positions SET number=1 WHERE project_id=? AND version_id=? AND number=2", project, shared); err != nil {
		t.Fatal(err)
	}
	if err := validateActiveQueueProjectionSnapshot(ctx, tx, project, newest, false); err == nil {
		t.Fatal("forged equal-cardinality membership accepted")
	}
	if _, err := tx.Exec("ROLLBACK TO integrity_probe"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("RELEASE integrity_probe"); err != nil {
		t.Fatal(err)
	}

	planRows, err := tx.Query("EXPLAIN QUERY PLAN "+activeQueueProjectionRead, project, link(old), -1, 2)
	if err != nil {
		t.Fatal(err)
	}
	seek := false
	for planRows.Next() {
		var id, parent, unused int
		var detail string
		if err := planRows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "SEARCH review_active_queue_positions USING PRIMARY KEY") &&
			strings.Contains(detail, "project_id=? AND version_id=? AND position>?") {
			seek = true
		}
	}
	if err := planRows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := planRows.Close(); err != nil {
		t.Fatal(err)
	}
	if !seek {
		t.Fatal("active queue did not seek by project, pinned eligibility version and retained position")
	}

	// A pinned shared version survives deletion of one snapshot link.
	if _, err := tx.Exec("DELETE FROM review_snapshots WHERE project_id=? AND snapshot_id=?", project, checkpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(activeQueueProjectionGC, project, shared); err != nil {
		t.Fatal(err)
	}
	measure(2, 4, 3)
	if err := validateProjectionBoth(t, ctx, tx, false); err != nil {
		t.Fatal(err)
	}
	assert(page(newest, -1, 3), []int64{2, 3})

	// A wrong candidate, including a retired pull, cannot satisfy fact proof.
	var got int64
	rows, err := tx.Query(activeQueueProjectionFact, project, 1, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Fatal("retired pull accepted as active projection member", got)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	// Exercise the keyed last-link cleanup independently of authoritative
	// snapshot GC, without removing any authoritative retained evidence.
	if _, err := tx.Exec("DELETE FROM review_active_queue_snapshots WHERE project_id=? AND snapshot_id IN (?,?)", project, newest, factOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(activeQueueProjectionGC, project, shared); err != nil {
		t.Fatal(err)
	}
	measure(1, 2, 1)
	assert(page(old, 0, 2), []int64{3})

	// Archived source anchors can remain physically retained after their
	// signed cursor becomes non-pageable. A projection is not required for
	// those anchors, but dropping the link must release its version.
	if _, err := tx.Exec("SAVEPOINT history_floor"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO metadata(key,value) VALUES(?, '2')", core.ReviewHistoryFloorPrefix+project); err != nil {
		t.Fatal(err)
	}
	if _, found, err := selectSnapshot(ctx, tx, project, old); err != nil || found {
		t.Fatalf("pruned cursor was still pageable: %v %v", found, err)
	}
	if _, err := tx.Exec("DELETE FROM review_active_queue_snapshots WHERE project_id=? AND snapshot_id=?", project, old); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(activeQueueProjectionGC, project, linkForOld); err != nil {
		t.Fatal(err)
	}
	// The test previously removed the current links to exercise GC; add
	// them again so the visible inventory is complete at the new floor.
	stage(newest)
	stage(factOnly)
	if err := validateProjectionBoth(t, ctx, tx, false); err != nil {
		t.Fatal("valid archived source anchor was rejected", err)
	}
	if _, err := tx.Exec("ROLLBACK TO history_floor"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("RELEASE history_floor"); err != nil {
		t.Fatal(err)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var leaked int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='review_active_queue_positions'").Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("projection DDL survived rollback: count=%d err=%v", leaked, err)
	}
}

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
	canonical, err := activeQueueProjectionCanonical(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateProjectionBoth(t, ctx, db, canonical); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO metadata VALUES (?,?)", core.ReviewHistoryFloorPrefix+f.project, "2"); err != nil {
		t.Fatal(err)
	}
	if w := f.call("GET", continuation, f.readToken, "", nil); w.Code != 404 {
		t.Fatal(w.Code, w.Body.String())
	}
	// Below-floor projections remain inert until bounded cleanup gets to them.
	if err := validateProjectionBoth(t, ctx, db, canonical); err != nil {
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
	if err := validateProjectionBoth(t, ctx, tx, canonical); err != nil {
		t.Fatal(err)
	}
	for _, step := range []int{1, 1, 1, 0} {
		if writes, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 2, 1); writes != step || err != nil {
			t.Fatal(writes, step, err)
		}
		if err := validateProjectionBoth(t, ctx, tx, canonical); err != nil {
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
	if err := validateProjectionBoth(t, ctx, tx, false); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	update(2, "open", "projection-reactivation-resume")
	if version() != before {
		t.Fatal("identical sparse order did not reactivate its exact identity")
	}
	if err := validateProjectionBoth(t, ctx, db, false); err != nil {
		t.Fatal(err)
	}
}

func TestActiveQueueProjectionCanonicalMembership(t *testing.T) {
	f := newAPIFixture(t)
	if _, err := f.store.DB().Exec(`CREATE TABLE review_execution_config(project_id TEXT NOT NULL,
 revision INTEGER NOT NULL,body_json TEXT NOT NULL, PRIMARY KEY(project_id,revision))`); err != nil {
		t.Fatal(err)
	}
	exerciseActiveQueueProjectionMigration(t, f, func() {
		if err := MigrateQueueMembership(t.Context(), f.store); err != nil {
			t.Fatal(err)
		}
	})
}

// validateProjectionBoth checks that the bounded backup validation agrees with
// the full image validation on these small fixtures (all inside its window).
func validateProjectionBoth(t *testing.T, ctx context.Context, q HistoryQuery, canonical bool) error {
	t.Helper()
	full := ValidateActiveQueueProjectionImage(ctx, q, canonical)
	bounded := ValidateActiveQueueProjectionBackup(ctx, q, canonical)
	if (full == nil) != (bounded == nil) {
		t.Fatalf("bounded backup validation disagrees with full validation: full=%v bounded=%v", full, bounded)
	}
	return full
}
