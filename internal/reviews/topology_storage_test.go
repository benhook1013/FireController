package reviews

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

func topologyRetainedV16(t *testing.T) *apiFixture {
	t.Helper()
	// Run the actual v16 migration sequence and the ordinary journal writer
	// against it. Never manufacture an older image by rewinding a version.
	return newAPIFixtureWithSchema(t, func(ctx context.Context, store *core.Store) error {
		migrations := append(reviewMigrationsThroughV15(), ReviewSizeCompletionSchemaSQL())
		return store.EnsureSchemaWithCompatibility(ctx, "reviews", migrations, reconcileReviewSchemaLineage, func(ctx context.Context, conn *sql.Conn) error {
			if err := ensureCurrentReviewIndexes(ctx, conn); err != nil {
				return err
			}
			return backfillReviewSizeCompletion(ctx, conn)
		})
	})
}

func topologyOrdinaryTimeline(t *testing.T, f *apiFixture, patch bool) {
	t.Helper()
	numbers := []int64{7, 14, reviewTopologyMaxPull, 17}
	var queue []PullInput
	for _, number := range numbers {
		p := nativePull(number)
		p.State = "open"
		queue = append(queue, p)
	}
	f.observe(t, reviewRequest(0, queue), "topology-storage-initial")
	parent := sourcePull(numbers[0], "Observed parent")
	parent.Branches = &PullBranches{701, "feature", "develop"}
	competitor := sourcePull(numbers[1], "Observed competitor")
	competitor.State = "unknown"
	competitor.Branches = &PullBranches{701, "alternative", "develop"}
	fork := sourcePull(numbers[2], "Observed different repository")
	fork.Branches = &PullBranches{702, "feature", "feature"}
	publish := func(want int64, values ...PullInput) {
		t.Helper()
		numbers := make([]int64, 0, len(values))
		for _, v := range values {
			numbers = append(numbers, v.Number)
		}
		result, err := sourcePublish(f, sourcePins(t, f, numbers...), values...)
		if err != nil || result.Revision != want {
			t.Fatalf("publish revision %d: %+v %v", want, result, err)
		}
	}
	publish(2, parent, competitor, fork)
	parent.Title = "Metadata-only edit"
	publish(3, parent)
	competitor.Branches = &PullBranches{701, "feature", "develop"}
	publish(4, competitor)
	competitor.State = "closed"
	publish(5, competitor)

	// Isolate the journal retirement edge. The pull body and membership
	// remain untouched, exercising the independent retirement predicate.
	retirement := func(rev int64, put, commit bool) {
		t.Helper()
		tx := historyWriterTx(t, f)
		id := historyWriterSnapshot(t, tx, f.project, rev)
		write := newHistorySnapshotWrite(f.project, rev)
		if put {
			historyWriterStage(t, tx, write, parent.Number, 0, "superseded")
		} else if err := write.remove(t.Context(), tx, historyRetiredRecord, []any{parent.Number}); err != nil {
			t.Fatal(err)
		}
		if err := write.applyCurrent(t.Context(), tx, id, rev-1); err != nil {
			t.Fatal(err)
		}
		if patch {
			var found bool
			if err := tx.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM review_topology_claims WHERE project_id=? AND kind='head' AND repository_id=701 AND ref='feature' AND end_revision IS NULL)`, f.project).Scan(&found); err != nil || found == put {
				t.Fatal("retirement-only write did not update its open head claim in the same transaction", found, err)
			}
		}
		if commit {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		} else if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	if patch {
		retirement(6, true, false)
		var rev int64
		if err := f.store.DB().QueryRowContext(t.Context(), `SELECT revision FROM review_workspace WHERE project_id=?`, f.project).Scan(&rev); err != nil || rev != 5 {
			t.Fatalf("rollback moved workspace: %d %v", rev, err)
		}
		key := reviewTopologyKey{"head", 701, "feature"}
		if at := topologyClaimsAt(t, f, 5)[key]; at != (reviewTopologyCounts{1, 7}) {
			t.Fatal("rollback changed committed head evidence", at)
		}
	}
	retirement(6, true, true)
	retirement(7, false, true)
}

func topologyClaimsAt(t *testing.T, f *apiFixture, revision int64) map[reviewTopologyKey]reviewTopologyCounts {
	t.Helper()
	rows, err := f.store.DB().QueryContext(t.Context(), `SELECT kind,repository_id,ref,claims,sum_open_pull_numbers FROM review_topology_claims
 WHERE project_id=? AND start_revision<=? AND (end_revision IS NULL OR end_revision>?)`, f.project, revision, revision)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[reviewTopologyKey]reviewTopologyCounts{}
	for rows.Next() {
		var k reviewTopologyKey
		var c reviewTopologyCounts
		if err := rows.Scan(&k.kind, &k.repo, &k.ref, &c.claims, &c.sum); err != nil {
			t.Fatal(err)
		}
		if _, duplicate := got[k]; duplicate {
			t.Fatal("overlapping intervals", k)
		}
		got[k] = c
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

func topologyCompareLegacy(t *testing.T, f *apiFixture, first, last int64) {
	t.Helper()
	for revision := first; revision <= last; revision++ {
		var snapshot string
		if err := f.store.DB().QueryRowContext(t.Context(), `SELECT snapshot_id FROM review_snapshots WHERE project_id=? AND revision=?`, f.project, revision).Scan(&snapshot); err != nil {
			t.Fatal(err)
		}
		tx := historyWriterTx(t, f)
		nodes, _, err := readQueueNodes(t.Context(), tx, f.project, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		want := map[reviewTopologyKey]reviewTopologyCounts{}
		for _, n := range nodes {
			if n.metadata.Branches == nil {
				continue
			}
			branches := n.metadata.Branches
			all := reviewTopologyKey{"all_head", branches.HeadRepositoryID, branches.HeadRef}
			want[all] = want[all].plus(reviewTopologyCounts{1, n.number})
			if n.state != "open" && n.state != "unknown" {
				continue
			}
			d := reviewTopologyKey{"delivery", 0, branches.DeliveryRef}
			count := want[d]
			count.claims++
			want[d] = count
			h := reviewTopologyKey{"head", branches.HeadRepositoryID, branches.HeadRef}
			count = want[h]
			count.claims++
			if n.state == "open" {
				count.sum += n.number
			}
			want[h] = count
		}
		if got := topologyClaimsAt(t, f, revision); !reflect.DeepEqual(got, want) {
			t.Fatalf("revision %d topology does not match old snapshot search: got %+v want %+v", revision, got, want)
		}
	}
}

func TestReviewTopologyJournalTracksExactClaimsAndRetirement(t *testing.T) {
	f := newAPIFixture(t)
	topologyOrdinaryTimeline(t, f, true)
	topologyCompareLegacy(t, f, 1, 7)
	key := reviewTopologyKey{"head", 701, "feature"}
	for rev, want := range map[int64]reviewTopologyCounts{
		1: {}, 2: {1, 7}, 3: {1, 7}, 4: {2, 7}, 5: {1, 7}, 6: {}, 7: {1, 7},
	} {
		if got := topologyClaimsAt(t, f, rev)[key]; got != want {
			t.Fatalf("revision %d = %+v, want %+v", rev, got, want)
		}
	}
	var starts string
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT group_concat(start_revision,',') FROM (
 SELECT start_revision FROM review_topology_claims WHERE project_id=? AND kind='head' AND repository_id=701 AND ref='feature' ORDER BY start_revision
 )`, f.project).Scan(&starts); err != nil || starts != "2,4,5,7" {
		t.Fatal("unrelated revision split an immutable claim interval", starts, err)
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("current exact layout does not reopen", err)
	}
}

func TestReviewTopologyUpgradePreservesReadableV16WindowAndStartupFence(t *testing.T) {
	f := topologyRetainedV16(t)
	topologyOrdinaryTimeline(t, f, false)
	if err := ReviewTopologyLayout(t.Context(), f.store.DB(), false); err != nil {
		t.Fatal("v16 unexpectedly has the new layout", err)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO metadata(key,value) VALUES(?,'3')`, core.ReviewHistoryFloorPrefix+f.project); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("authentic v16 shape did not upgrade", err)
	}
	if err := ReviewTopologyLayout(t.Context(), f.store.DB(), true); err != nil {
		t.Fatal(err)
	}
	topologyCompareLegacy(t, f, 3, 7)
	var first int64
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT min(start_revision) FROM review_topology_claims WHERE project_id=?`, f.project).Scan(&first); err != nil || first != 3 {
		t.Fatal("migration did not clip crossing proof to the readable floor", first, err)
	}
	// The exact earlier migration sequence fails before any compatibility
	// callback or E/S work can run. This is a startup, not a live-process fence.
	migrations := append(reviewMigrationsThroughV15(), ReviewSizeCompletionSchemaSQL())
	if err := f.store.EnsureSchemaWithCompatibility(t.Context(), "reviews", migrations, func(context.Context, *sql.Conn, int) error {
		t.Fatal("older writer reached compatibility after the newer stamp")
		return nil
	}, nil); !strings.Contains(fmt.Sprint(err), "newer than this service") {
		t.Fatalf("old writer did not refuse the newer database: %v", err)
	}
	if err := ValidateReviewSizeCompletion(t.Context(), f.store.DB()); err != nil {
		t.Fatal("v16 proof was changed by the topology migration", err)
	}
}

func TestReviewTopologyMigrationAndJournalSeekAcrossPages(t *testing.T) {
	f := topologyRetainedV16(t)
	count := reviewTopologyPage/2 + 3
	pulls := make([]PullInput, 0, count)
	numbers := make([]int64, 0, count)
	facts := make([]PullInput, 0, count)
	for i := int64(1); i <= int64(count); i++ {
		p := nativePull(i)
		p.State = "open"
		pulls = append(pulls, p)
		numbers = append(numbers, i)
		src := sourcePull(i, p.Title)
		src.Branches = &PullBranches{701, fmt.Sprintf("stack/pr-%03d", i), "develop"}
		facts = append(facts, src)
	}
	f.observe(t, reviewRequest(0, pulls), "topology-storage-page-fixture")
	if receipt, err := sourcePublish(f, sourcePins(t, f, numbers...), facts...); err != nil || receipt.Revision != 2 {
		t.Fatal("ordinary provider-fact publication failed", receipt, err)
	}
	for i := range facts {
		facts[i].Branches = &PullBranches{701, fmt.Sprintf("restack/pr-%03d", facts[i].Number), "develop"}
	}
	if receipt, err := sourcePublish(f, sourcePins(t, f, numbers...), facts...); err != nil || receipt.Revision != 3 {
		t.Fatal("ordinary branch refresh failed", receipt, err)
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("topology migration exceeded a keyset page", err)
	}
	topologyCompareLegacy(t, f, 1, 3)
	claims := topologyClaimsAt(t, f, 3)
	if len(claims) != 2*count+1 || claims[reviewTopologyKey{"delivery", 0, "develop"}] != (reviewTopologyCounts{int64(count), 0}) {
		t.Fatal("grouped delivery claim or a late-page head was lost", len(claims))
	}

	rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+reviewTopologyVisiblePull, f.project, int64(count), int64(2))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, membership := range []string{"review_pull_memberships", "review_retired_memberships"} {
		if !strings.Contains(plan.String(), "SEARCH "+membership+" USING INDEX ") ||
			strings.Contains(plan.String(), "SCAN "+membership) || strings.Contains(plan.String(), "USE TEMP B-TREE") {
			t.Fatalf("topology writer no longer seeks the bounded predecessor of %s:\n%s", membership, plan.String())
		}
	}
}

// Use ordinary native observations and provider refreshes to time the full
// exact-current startup check, not just its query dispatch. Both current and
// retired topology edges remain present when the store reopens.
func TestReviewTopologyCurrentStartupWithRetainedHistory(t *testing.T) {
	f := newAPIFixture(t)
	const pullCount = maxQueuePulls
	pulls := make([]PullInput, 0, pullCount)
	numbers := make([]int64, 0, pullCount)
	facts := make([]PullInput, 0, pullCount)
	for i := int64(1); i <= pullCount; i++ {
		p := nativePull(i)
		p.State = "open"
		pulls = append(pulls, p)
		numbers = append(numbers, i)
		src := sourcePull(i, p.Title)
		src.Branches = &PullBranches{701, "", "develop"}
		facts = append(facts, src)
	}
	f.observe(t, reviewRequest(0, pulls), "topology-current-witness-budget")
	// Keep each setup write small on race runners without reducing retained
	// history or changing the production writer and startup budgets.
	const generations, publishBatchSize = 14, 20
	revision := int64(1)
	for generation := 0; generation < generations; generation++ {
		for i := range facts {
			facts[i].Branches.HeadRef = fmt.Sprintf("stack/generation-%d/pr-%d", generation, facts[i].Number)
		}
		for lo := 0; lo < len(facts); lo += publishBatchSize {
			hi := min(lo+publishBatchSize, len(facts))
			revision++
			if got, err := sourcePublish(f, sourcePins(t, f, numbers[lo:hi]...), facts[lo:hi]...); err != nil || got.Revision != revision {
				t.Fatalf("publish ordinary revision %d: %+v %v", revision, got, err)
			}
		}
	}
	// The first generation adds delivery claims in batches; later
	// generations replace head refs without changing the delivery count.
	expectedDeliveryIntervals := (pullCount + publishBatchSize - 1) / publishBatchSize
	var claims int
	if err := f.store.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM review_topology_claims").Scan(&claims); err != nil || claims != expectedDeliveryIntervals+2*generations*pullCount {
		t.Fatalf("expected a retained topology history, got %d: %v", claims, err)
	}
	before := topologyClaimsAt(t, f, revision)
	start := time.Now()
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatalf("current startup refused %d valid retained claims: %v", claims, err)
	}
	t.Logf("exact current startup over %d topology intervals: %s", claims, time.Since(start))
	if after := topologyClaimsAt(t, f, revision); !reflect.DeepEqual(before, after) {
		t.Fatal("read-only startup check altered topology claims")
	}
}
