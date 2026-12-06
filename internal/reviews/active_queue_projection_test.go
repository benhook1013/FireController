package reviews

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewqueueprojection"
	"modernc.org/sqlite"
)

func TestActiveQueueProjectionTitleEditSkipsEligibilityRebuild(t *testing.T) {
	ctx := t.Context()
	f := newAPIFixture(t)
	a, b := samplePull(1, "old title"), samplePull(2, "other active pull")
	a.State, b.State = "open", "open"
	f.observe(t, reviewRequest(0, []PullInput{a, b}), "projection-title-initial")
	if err := EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	conn, err := f.store.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	type prepares struct{ queueReads, pairReads, versionInserts int }
	var seen prepares
	// Monitor only the writer connection. The eligibility-changing edit below
	// proves the observer actually sees the rebuild, independently of timing.
	set := func(fn sqlite.AuthorizerFn) {
		t.Helper()
		if err := conn.Raw(func(raw any) error {
			if a, ok := raw.(sqlite.AuthorizerRegisterer); ok {
				return a.RegisterAuthorizer(fn)
			}
			return historyInconsistent()
		}); err != nil {
			t.Fatal(err)
		}
	}
	set(func(action sqlite.AuthorizerActionCode, table, _, _, view string) sqlite.AuthorizerReturnCode {
		switch {
		case action == sqlite.AuthRead && (table == "review_pulls" || view == "review_pulls"):
			seen.queueReads++
		case action == sqlite.AuthRead && table == "review_active_queue_positions":
			seen.pairReads++
		case action == sqlite.AuthInsert && table == "review_active_queue_versions":
			seen.versionInserts++
		}
		return sqlite.AuthorizerOK
	})
	defer set(nil)
	read := func(revision int64) (version, title string) {
		t.Helper()
		if err := conn.QueryRowContext(ctx, `SELECT a.version_id,p.title FROM review_active_queue_snapshots a
		 JOIN review_pulls p USING(project_id,snapshot_id)
		 WHERE a.project_id=? AND a.snapshot_revision=? AND p.number=1`, f.project, revision).Scan(&version, &title); err != nil {
			t.Fatal(err)
		}
		return version, title
	}
	scope := transferTestScope(t, f)
	write := func(revision int64, pull QueuePullInput) prepares {
		t.Helper()
		req := queueEditRequest(revision, []QueuePullInput{pull}, nil)
		if err := validateQueueEdit(&req); err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		seen = prepares{}
		if out, err := publishQueueEdit(ctx, tx, scope, req, body); err != nil || out.Revision != revision+1 {
			t.Fatalf("queue edit failed: %+v, %v", out, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return seen
	}
	before, oldTitle := read(1)
	edit := QueuePullInput{Number: a.Number, Title: "new title", State: a.State, HeadSHA: a.HeadSHA,
		BaseRef: a.BaseRef, BaseSHA: a.BaseSHA, CIState: a.CIState, Mergeability: a.Mergeability}
	if got := write(1, edit); got != (prepares{}) {
		t.Fatalf("title edit rebuilt eligibility: %+v", got)
	}
	if version, title := read(2); version != before || title != edit.Title {
		t.Fatalf("title edit lost version reuse or current title: %s, %q", version, title)
	}
	if version, title := read(1); version != before || title != oldTitle || title != a.Title {
		t.Fatalf("title edit changed pinned facts: %s, %q", version, title)
	}
	edit.State = "closed"
	control := write(2, edit)
	if version, _ := read(3); control.queueReads == 0 || control.versionInserts == 0 || version == before {
		t.Fatalf("eligibility change did not exercise the rebuild observer: %+v", control)
	}
}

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
	for _, ddl := range append(append([]string(nil), activeQueueProjectionDDL...), activeQueueProjectionRevisionMigration()...) {
		if _, err = tx.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO metadata(key,value) VALUES('schema:review_active_queue_projection','2')`); err != nil {
		t.Fatal(err)
	}
	planRows2, err := tx.Query("EXPLAIN QUERY PLAN "+reviewqueueprojection.DetachPageSQL, project, 10, 2)
	if err != nil {
		t.Fatal(err)
	}
	var detachPlan []string
	for planRows2.Next() {
		var a, b, c int
		var detail string
		if err := planRows2.Scan(&a, &b, &c, &detail); err != nil {
			planRows2.Close()
			t.Fatal(err)
		}
		detachPlan = append(detachPlan, detail)
	}
	if err := planRows2.Err(); err != nil {
		planRows2.Close()
		t.Fatal(err)
	}
	planRows2.Close()
	plan := strings.Join(detachPlan, " ")
	if !strings.Contains(plan, "review_active_queue_snapshot_revision (project_id=? AND snapshot_revision<?)") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("detachment does not seek linked revisions in floor order: %s", plan)
	}
	ctx := t.Context()
	if err := ValidateActiveQueueProjectionLayout(ctx, tx, true); err != nil {
		t.Fatal(err)
	}
	if err := ValidateActiveQueueProjectionLayout(ctx, tx, false); err == nil {
		t.Fatal("predecessor layout accepted hidden projection")
	}
	if err := ValidateActiveQueueProjectionImage(ctx, tx, false); err == nil {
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
	if err := ValidateActiveQueueProjectionImage(ctx, tx, false); err != nil {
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
	if err := ValidateActiveQueueProjectionImage(ctx, tx, false); err != nil {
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
	if err := rows.Err(); err != nil {
		t.Fatal("retired-pull probe failed", err)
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
	if err := ValidateActiveQueueProjectionImage(ctx, tx, false); err != nil {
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
	post := read(base + "?limit=1")
	if post.SnapshotID == first.SnapshotID || len(post.Items) != 1 || post.Items[0].Number != 2 || !post.HasMore || post.Cursor == "" {
		t.Fatalf("new projection did not provide verified lookahead: %+v", post)
	}
	next := read(base + "?limit=1&cursor=" + url.QueryEscape(post.Cursor))
	if next.SnapshotID != post.SnapshotID || len(next.Items) != 1 || next.Items[0].Number != 3 || next.HasMore || next.Cursor != "" {
		t.Fatalf("continuation did not keep the projected snapshot: %+v", next)
	}
	corrupt := base + "?limit=1&cursor=" + url.QueryEscape(post.Cursor)
	if _, err := f.store.DB().Exec(`DELETE FROM review_active_queue_positions WHERE project_id=? AND number=3 AND version_id=(SELECT version_id FROM review_active_queue_snapshots WHERE project_id=? AND snapshot_id=?)`, f.project, f.project, post.SnapshotID); err != nil {
		t.Fatal(err)
	}
	missing := f.call("GET", corrupt, f.readToken, "", nil)
	if missing.Code < 500 {
		t.Fatalf("missing projected suffix became a complete page: %d %s", missing.Code, missing.Body.String())
	}

}

func TestActiveQueueProjectionReactivatesPartiallyCollectedVersion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		inertNumber int64
	}{
		{name: "matching survivor", inertNumber: 2},
		{name: "shape-valid mismatched survivor", inertNumber: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testActiveQueueProjectionReactivation(t, tc.inertNumber)
		})
	}
}

func testActiveQueueProjectionReactivation(t *testing.T, inertNumber int64) {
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
	if n, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 2, 1); n != 0 || err != nil {
		t.Fatalf("one-write budget is collection-only: %d %v", n, err)
	}
	var retainedLink bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM review_active_queue_snapshots
		WHERE project_id=? AND version_id=? AND snapshot_revision=1)`, f.project, before).Scan(&retainedLink); err != nil || !retainedLink {
		t.Fatalf("no progress must not imply detachment: retained=%v err=%v", retainedLink, err)
	}
	if n, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 2, 3); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	var gc, remain int
	if err := tx.QueryRow(`SELECT gc_pending,(SELECT count(*) FROM review_active_queue_positions WHERE project_id=?1 AND version_id=?2) FROM review_active_queue_versions WHERE project_id=?1 AND id=?2`, f.project, before).Scan(&gc, &remain); err != nil || gc != 1 || remain != 1 {
		t.Fatal(gc, remain, err)
	}
	// A pending, unlinked version preserves no authoritative facts.
	// Its shape alone is readable in retained backup inventory.
	if _, err := tx.Exec(`UPDATE review_active_queue_positions SET number=?
        WHERE project_id=? AND version_id=?`, inertNumber, f.project, before); err != nil {
		t.Fatal(err)
	}
	if err := ValidateActiveQueueProjectionImage(ctx, tx, false); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	update(2, "open", "projection-reactivation-resume")
	if version() != before {
		t.Fatal("identical sparse order did not reactivate its exact identity")
	}
	if err := ValidateActiveQueueProjectionImage(ctx, db, false); err != nil {
		t.Fatal(err)
	}
}

func TestActiveQueueProjectionV1UpgradeRetainsExactLinks(t *testing.T) {
	f := newAPIFixture(t)
	p := samplePull(1, "one")
	p.State = "open"
	q := samplePull(2, "two")
	q.State = "open"
	f.observe(t, reviewRequest(0, []PullInput{p, q}), "projection-v1-authority")
	base := importBase(f) + "/queue/active"
	first := f.call("GET", base+"?limit=1", f.readToken, "", nil)
	var before ActiveQueueResponse
	if first.Code != 200 || json.Unmarshal(first.Body.Bytes(), &before) != nil || before.Cursor == "" || len(before.Items) != 1 || before.Items[0].Number != 1 {
		t.Fatalf("old-layout page: %d %s", first.Code, first.Body)
	}
	ctx := t.Context()
	if err := f.store.EnsureSchema(ctx, ActiveQueueProjectionDomain, activeQueueProjectionDDL); err != nil {
		t.Fatal(err)
	}
	var snapshot string
	if err := f.store.DB().QueryRow(`SELECT snapshot_id FROM review_workspace WHERE project_id=?`, f.project).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal([]activeQueuePair{{Position: 0, Number: 1}, {Position: 1, Number: 2}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(wire)
	version := hex.EncodeToString(sum[:])
	for _, row := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO review_active_queue_versions(project_id,id,member_count) VALUES(?,?,2)`, []any{f.project, version}},
		{`INSERT INTO review_active_queue_positions VALUES(?,?,0,1),(?,?,1,2)`, []any{f.project, version, f.project, version}},
		{`INSERT INTO review_active_queue_snapshots VALUES(?,?,?)`, []any{f.project, snapshot, version}},
	} {
		if _, err := f.store.DB().Exec(row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := f.store.DB().Exec(`CREATE INDEX unexpected_v1_projection_index ON review_active_queue_versions(member_count)`); err != nil {
		t.Fatal(err)
	}
	if err := MigrateInstalledActiveQueueProjectionSchema(ctx, f.store); err == nil {
		t.Fatal("accepted unexpected v1 projection schema object")
	}
	if _, err := f.store.DB().Exec(`DROP INDEX unexpected_v1_projection_index; UPDATE review_active_queue_versions SET member_count=3`); err != nil {
		t.Fatal(err)
	}
	if err := MigrateInstalledActiveQueueProjectionSchema(ctx, f.store); err == nil {
		t.Fatal("accepted invalid retained v1 facts")
	}
	var stamp string
	var columns int
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:review_active_queue_projection'`).Scan(&stamp); err != nil || stamp != "1" {
		t.Fatal("failed upgrade altered predecessor stamp", stamp, err)
	}
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM pragma_table_info('review_active_queue_snapshots') WHERE name='snapshot_revision'`).Scan(&columns); err != nil || columns != 0 {
		t.Fatal("failed upgrade retained pending DDL", columns, err)
	}
	if _, err := f.store.DB().Exec(`UPDATE review_active_queue_versions SET member_count=2`); err != nil {
		t.Fatal(err)
	}
	if err := MigrateInstalledActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if err := MigrateInstalledActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal("v2 restart", err)
	}
	next := f.call("GET", base+"?limit=1&cursor="+url.QueryEscape(before.Cursor), f.readToken, "", nil)
	var continuation ActiveQueueResponse
	if next.Code != 200 || json.Unmarshal(next.Body.Bytes(), &continuation) != nil ||
		continuation.SnapshotID != snapshot || len(continuation.Items) != 1 || continuation.Items[0].Number != 2 || continuation.HasMore {
		t.Fatalf("valid old-snapshot signed continuation failed: %d %s", next.Code, next.Body)
	}
	var linked string
	var revision int
	if err := f.store.DB().QueryRow(`SELECT version_id,snapshot_revision FROM review_active_queue_snapshots WHERE project_id=? AND snapshot_id=?`, f.project, snapshot).Scan(&linked, &revision); err != nil || linked != version || revision != 1 {
		t.Fatal(linked, revision, err)
	}
	if _, err := f.store.DB().Exec(`UPDATE review_active_queue_snapshots SET snapshot_revision=2 WHERE project_id=? AND snapshot_id=?`, f.project, snapshot); err != nil {
		t.Fatal(err)
	}
	if err := ValidateActiveQueueProjectionImage(ctx, f.store.DB(), false); err == nil {
		t.Fatal("signed projection image accepted a copied revision not bound to its source")
	}
}

func TestReviewSizeCompletionPruneUsesSharedCommittedFloorBudget(t *testing.T) {
	f := newAPIFixture(t)
	ctx := t.Context()
	if err := EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	one, two, three := samplePull(1, "one"), samplePull(2, "two"), samplePull(3, "three")
	one.State, two.State, three.State = "open", "open", "open"
	runs := completedChannelPull().Runs
	one.Runs, two.Runs = []RunInput{runs[0]}, []RunInput{runs[1]}
	two.Runs[0].Attributable = false
	publish := func(n int) {
		t.Helper()
		f.observe(t, reviewRequest(int64(n-1), []PullInput{one, two, three}), fmt.Sprintf("completion-floor-%d", n))
	}
	publish(1)
	one.Runs[0].Attributable = false
	publish(2)
	one.Runs[0].Attributable = true
	publish(3)
	two.Runs[0].Attributable = true
	publish(4)
	one.Runs[0].Attributable = false
	publish(5)

	db := f.store.DB()
	if err := ValidateReviewSizeCompletion(ctx, db); err != nil {
		t.Fatal("ordinary publication did not produce a canonical witness", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO metadata VALUES(?, '3')`, core.ReviewHistoryFloorPrefix+f.project); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	closed := func() []int64 {
		t.Helper()
		rows, err := tx.QueryContext(ctx, `SELECT end_revision FROM review_size_completions
 WHERE project_id=? AND end_revision IS NOT NULL ORDER BY end_revision`, f.project)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var end int64
			if err := rows.Scan(&end); err != nil {
				t.Fatal(err)
			}
			out = append(out, end)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	prune := reviewqueueprojection.PruneReviewSizeCompletionsBelowFloor
	if n, err := prune(ctx, tx, f.project, 4, 2); err == nil || n != 0 {
		t.Fatal("future requested floor authorized deletion", n, err)
	}
	if n, err := prune(ctx, tx, f.project, 3, 0); err != nil || n != 0 || !slices.Equal(closed(), []int64{2, 3, 4, 5}) {
		t.Fatal("zero shared budget changed existing witness", n, err)
	}
	const sharedBudget = 2
	active, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, 3, sharedBudget)
	if err != nil || active != 1 {
		t.Fatal("existing projection must spend precisely one write in this fixture", active, err)
	}
	completion, err := prune(ctx, tx, f.project, 3, sharedBudget-active)
	if err != nil || completion != 1 || active+completion != sharedBudget || !slices.Equal(closed(), []int64{3, 4, 5}) {
		t.Fatal("first page overspent budget or was not oldest by end revision", active, completion, err, closed())
	}
	if n, err := prune(ctx, tx, f.project, 3, 1); err != nil || n != 1 || !slices.Equal(closed(), []int64{4, 5}) {
		t.Fatal("ending exactly at floor must be collectable", n, err, closed())
	}
	if n, err := prune(ctx, tx, f.project, 3, 500); err != nil || n != 0 {
		t.Fatal("unexpected obsolete completion interval", n, err)
	}
	if err := ValidateReviewSizeCompletion(ctx, tx); err != nil {
		t.Fatal("prune did not preserve exact completion history at and above floor", err)
	}
	for _, tc := range []struct{ pull, revision, start, count int64 }{
		{1, 3, 3, 1}, {1, 4, 3, 1}, {1, 5, 5, 0},
		{2, 3, 1, 0}, {2, 4, 4, 1},
		{3, 3, 1, 0}, {3, 5, 1, 0},
	} {
		w, err := readReviewSizeCompletion(ctx, tx, f.project, tc.pull, tc.revision)
		if err != nil || w.start != tc.start || w.count != tc.count {
			t.Fatalf("prune changed crossing/open or above-floor witness: %+v (%v), want %+v", w, err, tc)
		}
	}
	var fks, snapshotFKs int
	if err := tx.QueryRowContext(ctx, `SELECT count(*),sum("table"='review_snapshots')
 FROM pragma_foreign_key_list('review_size_completions')`).Scan(&fks, &snapshotFKs); err != nil || fks != 1 || snapshotFKs != 0 {
		t.Fatal("sparse completion rows pin old snapshot anchors", fks, snapshotFKs, err)
	}
	plan, err := tx.QueryContext(ctx, `EXPLAIN QUERY PLAN `+reviewqueueprojection.PruneReviewSizeCompletionPageSQL, f.project, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	var seekEnd, seekRow, sortNeeded bool
	for plan.Next() {
		var id, parent, unused int
		var detail string
		if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		seekEnd = seekEnd || strings.Contains(detail, "SEARCH review_size_completions USING COVERING INDEX review_size_completions_ended") &&
			strings.Contains(detail, "project_id=?") && strings.Contains(detail, "end_revision<")
		seekRow = seekRow || strings.Contains(detail, "SEARCH review_size_completions USING INTEGER PRIMARY KEY (rowid=?)")
		sortNeeded = sortNeeded || strings.Contains(detail, "TEMP B-TREE")
	}
	if err := plan.Err(); err != nil || !seekEnd || !seekRow || sortNeeded {
		t.Fatal("prune is not a covering end-index range plus bounded point deletes", seekEnd, seekRow, sortNeeded, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestReviewTopologyPruneUsesSharedExactCommittedFloorBudget(t *testing.T) {
	f := newAPIFixture(t)
	ctx := t.Context()
	if err := EnsureActiveQueueProjectionSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	one, two, three := nativePull(1), nativePull(2), nativePull(3)
	one.State, two.State, three.State = "open", "open", "open"
	one.Runs = []RunInput{nativeRun("topology-retained-proof")}
	f.observe(t, reviewRequest(0, []PullInput{one, two, three}), "topology-retention-initial")
	branch := func(n int64, title, head, delivery string) PullInput {
		p := sourcePull(n, title)
		p.Branches = &PullBranches{HeadRepositoryID: 701, HeadRef: head, DeliveryRef: delivery}
		return p
	}
	publish := func(revision int64, pulls ...PullInput) string {
		t.Helper()
		numbers := make([]int64, 0, len(pulls))
		for _, p := range pulls {
			numbers = append(numbers, p.Number)
		}
		receipt, err := sourcePublish(f, sourcePins(t, f, numbers...), pulls...)
		if err != nil || receipt.ID == "" || receipt.Revision != revision || len(receipt.InvalidPulls) != 0 {
			t.Fatalf("typed metadata publication at revision %d: %+v (%v)", revision, receipt, err)
		}
		return receipt.ID
	}
	publish(2, branch(1, "one", "old-head", "develop"), branch(2, "two", "other-old", "develop"), branch(3, "three", "stable-head", "develop"))
	publish(3, branch(1, "one", "middle-head", "develop"))
	floorSnapshot := publish(4, branch(1, "one", "current-head", "develop"))
	latestSnapshot := publish(5, branch(2, "two", "other-new", "testing"))
	floorBefore, latestBefore := nativeSnapshotBytes(t, f, floorSnapshot), nativeSnapshotBytes(t, f, latestSnapshot)
	pinsBefore := sourcePins(t, f, 1, 2, 3)

	const floor = int64(4)
	db := f.store.DB()
	prune := reviewqueueprojection.PruneReviewTopologyBelowFloor
	unpublished, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unpublished.Rollback()
	if writes, err := prune(ctx, unpublished, f.project, floor, 2); err == nil || writes != 0 {
		t.Fatal("a retained snapshot alone authorized pruning without a committed floor", writes, err)
	}
	if err := unpublished.Rollback(); err != nil {
		t.Fatal(err)
	}
	// This slice deliberately does not own the later production floor publisher.
	// Commit the existing retention fence before beginning the prune transaction.
	if _, err := db.ExecContext(ctx, `INSERT INTO metadata VALUES(?, '4')`, core.ReviewHistoryFloorPrefix+f.project); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	closed := func() []int64 {
		t.Helper()
		rows, err := tx.QueryContext(ctx, `SELECT end_revision FROM review_topology_claims
 WHERE project_id=? AND end_revision IS NOT NULL ORDER BY end_revision`, f.project)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var end int64
			if err := rows.Scan(&end); err != nil {
				t.Fatal(err)
			}
			out = append(out, end)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, wrongFloor := range []int64{floor - 1, floor + 1} {
		if writes, err := prune(ctx, tx, f.project, wrongFloor, 2); err == nil || writes != 0 {
			t.Fatalf("nonmatching requested floor %d authorized pruning: %d (%v)", wrongFloor, writes, err)
		}
	}
	if n, err := prune(ctx, tx, f.project, floor, 0); err != nil || n != 0 || !slices.Equal(closed(), []int64{3, 3, 4, 4, 5, 5, 5}) {
		t.Fatal("zero remaining budget or rejected floor changed topology", n, err, closed())
	}
	const sharedBudget = 2
	active, err := reviewqueueprojection.PruneActiveQueueProjectionBelowFloor(ctx, tx, f.project, floor, sharedBudget)
	if err != nil || active != 1 {
		t.Fatal("fixture should spend one write on earlier active-queue work", active, err)
	}
	topology, err := prune(ctx, tx, f.project, floor, sharedBudget-active)
	if err != nil || topology != 1 || active+topology != sharedBudget || !slices.Equal(closed(), []int64{3, 4, 4, 5, 5, 5}) {
		t.Fatal("topology overspent remaining budget or skipped the oldest end", active, topology, err, closed())
	}
	if n, err := prune(ctx, tx, f.project, floor, 1); err != nil || n != 1 || !slices.Equal(closed(), []int64{4, 4, 5, 5, 5}) {
		t.Fatal("second witness shares and respects the remaining budget", n, err, closed())
	}
	if n, err := prune(ctx, tx, f.project, floor, 2); err != nil || n != 2 || !slices.Equal(closed(), []int64{5, 5, 5}) {
		t.Fatal("closed interval ending exactly at floor must be collectable", n, err, closed())
	}
	if n, err := prune(ctx, tx, f.project, floor, 500); err != nil || n != 0 {
		t.Fatal("prune deleted crossing or open history", n, err)
	}
	for _, tc := range []struct {
		kind, ref string
		repo      int64
		start     int64
		end       int64
		claims    int64
		sum       int64
	}{
		{"head", "stable-head", 701, 2, 0, 1, 3},
		{"head", "other-old", 701, 2, 5, 1, 2},
		{"head", "current-head", 701, 4, 0, 1, 1},
		{"head", "other-new", 701, 5, 0, 1, 2},
		{"delivery", "develop", 0, 2, 5, 3, 0},
		{"delivery", "develop", 0, 5, 0, 2, 0},
		{"delivery", "testing", 0, 5, 0, 1, 0},
	} {
		var end, claims, sum int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(end_revision,0),claims,sum_open_pull_numbers FROM review_topology_claims
 WHERE project_id=? AND kind=? AND repository_id=? AND ref=? AND start_revision=?`, f.project, tc.kind, tc.repo, tc.ref, tc.start).Scan(&end, &claims, &sum)
		if err != nil || end != tc.end || claims != tc.claims || sum != tc.sum {
			t.Fatalf("retained topology %+v became end=%d claims=%d sum=%d (%v)", tc, end, claims, sum, err)
		}
	}
	plan, err := tx.QueryContext(ctx, `EXPLAIN QUERY PLAN `+reviewqueueprojection.PruneReviewTopologyPageSQL, f.project, floor, 1)
	if err != nil {
		t.Fatal(err)
	}
	var seekEnd, seekRow, sortNeeded bool
	for plan.Next() {
		var id, parent, unused int
		var detail string
		if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
			plan.Close()
			t.Fatal(err)
		}
		seekEnd = seekEnd || strings.Contains(detail, "SEARCH review_topology_claims USING COVERING INDEX review_topology_claims_ended") &&
			strings.Contains(detail, "project_id=?") && strings.Contains(detail, "end_revision<")
		seekRow = seekRow || strings.Contains(detail, "SEARCH review_topology_claims USING INTEGER PRIMARY KEY (rowid=?)")
		sortNeeded = sortNeeded || strings.Contains(detail, "TEMP B-TREE")
	}
	plan.Close()
	if err := plan.Err(); err != nil || !seekEnd || !seekRow || sortNeeded {
		t.Fatal("prune needs one covering end-index range and bounded point deletions", seekEnd, seekRow, sortNeeded, err)
	}
	if err := ValidateHistoryReferences(ctx, tx); err != nil {
		t.Fatal("retention changed the intact published history bound", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if nativeSnapshotBytes(t, f, floorSnapshot) != floorBefore || nativeSnapshotBytes(t, f, latestSnapshot) != latestBefore ||
		!reflect.DeepEqual(sourcePins(t, f, 1, 2, 3), pinsBefore) {
		t.Fatal("pruning mutated exact readable coverage, retained source pins, or snapshot bytes")
	}
}
