package reviews

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// This compatibility oracle uses the real complete-observation and native
// writers. A future materialized front may change its storage/indexes, but it
// must still match the full pinned response and its exact chronology ties.
func TestCurrentRunFrontOrderingAcrossAttemptOnlyPublications(t *testing.T) {
	f, token, path := subagentFixture(t)
	ctx := t.Context()
	if err := f.store.EnsureSchema(ctx, RunOrderBasisDomain, RunOrderBasisSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	first := subagentInput()
	first.FinishedAt = "2026-01-01T02:00:00.000000001Z"
	second := first
	second.StartedAt = "2026-01-01T02:00:00+01:00"
	second.FinishedAt = "2026-01-01T03:00:00.000000001+01:00"
	olderWorker := subagentRecord(t, f, token, path, "front-oracle-worker-first", first)
	newerWorker := subagentRecord(t, f, token, path, "front-oracle-worker-second", second)

	const pullRoute = "/pulls/7"
	const runsRoute = pullRoute + "/runs"
	var pinned RunsResponse
	nativeRead(t, f, runsRoute+"?limit=1", &pinned)
	if len(pinned.Items) != 1 || pinned.Items[0].ID != newerWorker.ID || !pinned.HasMore || pinned.Cursor == "" {
		t.Fatalf("ordinary V1 first page: %+v", pinned)
	}
	legacyBasis, err := effectiveRunOrderBasis(ctx, f.store.DB(), f.project, 7, pinned.Revision)
	if err != nil || legacyBasis.revision != 0 {
		t.Fatalf("expected a physical V1 cursor, got basis=%+v err=%v", legacyBasis, err)
	}
	var pinnedTail RunsResponse
	pinnedRoute := runsRoute + "?limit=1&cursor=" + url.QueryEscape(pinned.Cursor)
	priorTail := nativeRead(t, f, pinnedRoute, &pinnedTail)
	if len(pinnedTail.Items) != 1 || pinnedTail.Items[0].ID != olderWorker.ID || pinnedTail.HasMore {
		t.Fatalf("ordinary V1 continuation: %+v", pinnedTail)
	}

	pull := nativePull(7)
	run := func(id, time string) RunInput {
		return RunInput{SourceRunID: id, Channel: "manual", Scope: "ordinary front fixture",
			Outcome: "completed", Attributable: true, Complete: true,
			StartedAt: "2026-01-01T00:00:00Z", FinishedAt: time,
			Findings: []Finding{}, CoverageLimits: []string{}}
	}
	incoming := []RunInput{
		run("front-oracle-tie-first", "2026-01-01T02:00:00.000000001Z"),
		run("front-oracle-tie-second", "2026-01-01T03:00:00.000000001+01:00"),
		run("front-oracle-nano-newer", "2026-01-01T02:00:00.000000002Z"),
	}
	pull.Runs = incoming
	req := reviewRequest(pinned.Revision, []PullInput{pull})
	observed := historyObservationPost(t, f, req, "front-oracle-chronological-prefix")
	chronological, err := effectiveRunOrderBasis(ctx, f.store.DB(), f.project, 7, observed.Revision)
	if err != nil || chronological.revision != observed.Revision || chronological.prefixEndOrder < 0 {
		t.Fatalf("expected a nonempty chronological prefix, got basis=%+v err=%v", chronological, err)
	}
	orders := []string{
		runOpaqueID(f.project, req.Source, incoming[2].SourceRunID),
		runOpaqueID(f.project, req.Source, incoming[1].SourceRunID),
		runOpaqueID(f.project, req.Source, incoming[0].SourceRunID),
		newerWorker.ID, olderWorker.ID,
	}

	// Model an offline predecessor/reset in the disposable fixture only:
	// remove the entire optional projection, not its canonical inputs.
	beforeReset := currentNonworkerFrontRows(t, f, 7)
	if len(beforeReset) != len(incoming) {
		t.Fatalf("before reset: got %d derived members, want %d", len(beforeReset), len(incoming))
	}
	dropCurrentNonworkerFrontForFixture(t, f)
	checkPreSchema := func() {
		t.Helper()
		var complete RunsResponse
		nativeRead(t, f, runsRoute+"?limit=20", &complete)
		legacy, err := currentRunFront(ctx, f.store.DB(), f.project, 7, chronological, nil)
		if err != nil || len(legacy) != 3 {
			t.Fatalf("legacy computation without derived rows: got %+v err=%v", legacy, err)
		}
		for i := range legacy {
			if !reflect.DeepEqual(legacy[i].summary, complete.Items[i]) {
				t.Fatalf("legacy recomputation changed winner %d: %v vs %v", i, legacy[i].summary, complete.Items[i])
			}
		}
		var tail RunsResponse
		if next := nativeRead(t, f, pinnedRoute, &tail); string(next) != string(priorTail) {
			t.Fatal("pre-schema physical V1 continuation moved")
		}
	}
	checkPreSchema()
	if err := EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if rows := currentNonworkerFrontRows(t, f, 7); len(rows) != 0 {
		t.Fatalf("schema reinstallation unexpectedly swept historical pulls: %v", rows)
	}
	checkPreSchema()

	// Each publication builds on the preceding suffix count. Keep the
	// sequence together so a filtered subtest cannot skip that setup.
	for suffix := 0; suffix <= 3; suffix++ {
		t.Logf("checking %d suffix survivors", suffix)
		if suffix > 0 {
			id := fmt.Sprintf("front-oracle-native-%d", suffix)
			added := nativeRun(id) // Older event time than every prefix run.
			mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Run: &added})
			orders = append([]string{runOpaqueID(f.project, nativeSource, id)}, orders...)
		}
		// The potential hot path: an attempt-only update recomputes the
		// compact front without changing the run membership or fence.
		before := time.Now()
		attempt := nativeAttempt(fmt.Sprintf("front-oracle-attempt-%d", suffix), "active")
		publication := mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Attempt: &attempt})
		t.Logf("attempt-only publication with %d suffix survivors: %s", suffix, time.Since(before))
		if suffix == 0 {
			after := currentNonworkerFrontRows(t, f, 7)
			if !reflect.DeepEqual(beforeReset, after) {
				t.Fatalf("one ordinary write did not rebuild identical projection: before=%v after=%v", beforeReset, after)
			}
			if err := ValidateCurrentNonworkerFront(ctx, f.store.DB()); err != nil {
				t.Fatal(err)
			}
		}
		basis, err := effectiveRunOrderBasis(ctx, f.store.DB(), f.project, 7, publication.Revision)
		if err != nil || basis != chronological {
			t.Fatalf("attempt-only recomputation changed basis: %+v err=%v", basis, err)
		}

		var complete RunsResponse
		nativeRead(t, f, runsRoute+"?limit=20", &complete)
		got := make([]string, 0, len(complete.Items))
		for _, item := range complete.Items {
			got = append(got, item.ID)
		}
		if !slices.Equal(got, orders) || complete.SnapshotID != publication.ID || complete.HasMore {
			t.Fatalf("archive ordering: got %v want %v, snapshot=%s", got, orders, complete.SnapshotID)
		}
		var current PullResponse
		nativeRead(t, f, pullRoute, &current)
		if current.SnapshotID != publication.ID || current.Pull.RunCount != int64(len(orders)) ||
			!reflect.DeepEqual(current.Pull.RecentRuns, complete.Items[:3]) {
			t.Fatalf("compact front %v does not match first archive winners %v", current.Pull.RecentRuns, complete.Items[:3])
		}
		var tail RunsResponse
		if next := nativeRead(t, f, pinnedRoute, &tail); string(next) != string(priorTail) {
			t.Fatalf("physical V1 continuation moved: before=%s after=%s", priorTail, next)
		}
	}
}

// A test-only view of the same connection and same rows represents an
// unenrolled pull. Only the enrollment selection changes.
type legacyNonworkerFrontRead struct{ *sql.Conn }

func (q legacyNonworkerFrontRead) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if strings.Contains(query, "FROM review_nonworker_front_pulls") {
		return q.Conn.QueryRowContext(ctx, "SELECT 0")
	}
	return q.Conn.QueryRowContext(ctx, query, args...)
}

func TestCurrentNonworkerFrontRealSQLiteWork(t *testing.T) {
	for _, size := range []int{16, 96} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			f, token, path := subagentFixture(t)
			ctx := t.Context()
			worker := subagentRecord(t, f, token, path, "front-work-worker", subagentInput())
			pull := nativePull(7)
			for i := 0; i < size; i++ {
				pull.Runs = append(pull.Runs, RunInput{
					SourceRunID: fmt.Sprintf("front-work-%d", i),
					Channel:     "manual", Scope: "ordinary sampled review history", Outcome: "completed",
					Complete: true, Attributable: true, StartedAt: "2026-01-01T00:00:00Z",
					FinishedAt:     time.Date(2026, 1, 1, 2, 0, 0, i, time.UTC).Format(time.RFC3339Nano),
					CoverageLimits: []string{}, Findings: []Finding{},
				})
			}
			receipt := historyObservationPost(t, f, reviewRequest(worker.Revision, []PullInput{pull}), "front-work-observation")
			if err := ValidateCurrentNonworkerFront(ctx, f.store.DB()); err != nil {
				t.Fatal(err)
			}
			conn, err := f.store.DB().Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if ready, err := currentNonworkerFrontReady(ctx, conn, f.project, 7); err != nil || !ready {
				t.Fatalf("ordinary pull was not enrolled: ready=%v err=%v", ready, err)
			}
			basis, err := effectiveRunOrderBasis(ctx, conn, f.project, 7, receipt.Revision)
			if err != nil || basis.revision != receipt.Revision {
				t.Fatalf("expected indexed prefix: %+v %v", basis, err)
			}
			cache := func(reset bool) int {
				t.Helper()
				total := 0
				err := conn.Raw(func(driver any) error {
					status, ok := driver.(sqlite.DBStatus)
					if !ok {
						return fmt.Errorf("pinned SQLite driver has no cache counters")
					}
					for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
						n, _, err := status.Status(op, reset)
						if err != nil {
							return err
						}
						total += n
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return total
			}
			measure := func(q HistoryQuery) ([]orderedCurrentRun, int) {
				t.Helper()
				if _, err := currentRunFront(ctx, q, f.project, 7, basis, nil); err != nil {
					t.Fatal(err)
				}
				cache(true)
				front, err := currentRunFront(ctx, q, f.project, 7, basis, nil)
				if err != nil {
					t.Fatal(err)
				}
				return front, cache(false)
			}
			old, oldPages := measure(legacyNonworkerFrontRead{conn})
			indexed, indexedPages := measure(conn)
			if !reflect.DeepEqual(old, indexed) || len(indexed) != 3 {
				t.Fatalf("indexed current winners changed: %+v vs %+v", indexed, old)
			}
			t.Logf("current front SQLite cache page accesses (%d ordinary nonworkers): legacy=%d indexed=%d", size, oldPages, indexedPages)
			if indexedPages == 0 || (size == 96 && indexedPages*2 >= oldPages) {
				t.Fatalf("indexed front did not reduce actual SQLite work: legacy=%d indexed=%d", oldPages, indexedPages)
			}
		})
	}
}

func dropCurrentNonworkerFrontForFixture(t *testing.T, f *apiFixture) {
	t.Helper()
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		"DROP TABLE review_nonworker_run_front",
		"DROP TABLE review_nonworker_front_pulls",
		"DELETE FROM metadata WHERE key='schema:'||'" + CurrentNonworkerFrontDomain + "'",
	} {
		if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func currentNonworkerFrontRows(t *testing.T, f *apiFixture, pull int64) [][6]any {
	t.Helper()
	rows, err := f.store.DB().QueryContext(t.Context(), `SELECT id,start_revision,physical_order,event_known,event_seconds,event_nanos
 FROM review_nonworker_run_front WHERE project_id=? AND pull_number=? ORDER BY id`, f.project, pull)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out [][6]any
	for rows.Next() {
		var row [6]any
		if err := rows.Scan(&row[0], &row[1], &row[2], &row[3], &row[4], &row[5]); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCurrentNonworkerFrontRetainedOversizedFallback(t *testing.T) {
	f, token, path := subagentFixture(t)
	ctx := t.Context()
	dropCurrentNonworkerFrontForFixture(t, f)
	worker := subagentRecord(t, f, token, path, "front-oversized-worker", subagentInput())
	pull := nativePull(7)
	for i := range maxPullRuns {
		run := nativeRun(fmt.Sprintf("front-oversized-prefix-%d", i))
		if i == 0 {
			run.FinishedAt = "2026-01-01T00:01:30Z"
		}
		pull.Runs = append(pull.Runs, run)
	}
	historyObservationPost(t, f, reviewRequest(worker.Revision, []PullInput{pull}), "front-oversized-observation")
	// Grow one otherwise ordinary legacy pull through legal incremental
	// updates; each request retains its normal production limit.
	for i := maxPullRuns + 1; i <= currentNonworkerFrontEnrollLimit; i++ {
		run := nativeRun(fmt.Sprintf("front-oversized-accumulated-%d", i))
		mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Run: &run})
	}
	const route = "/pulls/7/runs"
	var first RunsResponse
	nativeRead(t, f, route+"?limit=3", &first)
	if len(first.Items) != 3 || !first.HasMore || first.Cursor == "" {
		t.Fatalf("oversized predecessor did not retain the ordinary archive: %+v", first)
	}
	var tail RunsResponse
	pinnedRoute := route + "?limit=3&cursor=" + url.QueryEscape(first.Cursor)
	beforeTail := nativeRead(t, f, pinnedRoute, &tail)
	if err := EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	// An ordinary worker publication folds the accumulated rows into the prefix.
	subagentRecord(t, f, token, path, "front-oversized-fold", subagentInput())
	for i := range 2 {
		attempt := nativeAttempt(fmt.Sprintf("front-oversized-attempt-%d", i), "active")
		mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Attempt: &attempt})
		var mode, n int
		if err := f.store.DB().QueryRowContext(ctx, `SELECT indexed FROM review_nonworker_front_pulls WHERE project_id=? AND pull_number=7`, f.project).Scan(&mode); err != nil || mode != 0 {
			t.Fatalf("oversized predecessor did not stay in exact fallback: mode=%d err=%v", mode, err)
		}
		if err := f.store.DB().QueryRowContext(ctx, `SELECT count(*) FROM review_nonworker_run_front WHERE project_id=? AND pull_number=7`, f.project).Scan(&n); err != nil || n != 0 {
			t.Fatalf("oversized predecessor projected partial members: count=%d err=%v", n, err)
		}
		var current PullResponse
		nativeRead(t, f, "/pulls/7", &current)
		var currentPage RunsResponse
		nativeRead(t, f, route+"?limit=3", &currentPage)
		if !slices.ContainsFunc(currentPage.Items, func(run RunSummary) bool { return run.SourceRunID == "front-oversized-prefix-0" }) {
			t.Fatal("recent archive dropped the early chronological winner")
		}
		if current.Pull.RunCount != currentNonworkerFrontEnrollLimit+2 || !reflect.DeepEqual(current.Pull.RecentRuns, currentPage.Items) {
			t.Fatalf("legacy front changed: count=%d front=%+v vs %+v", current.Pull.RunCount, current.Pull.RecentRuns, currentPage.Items)
		}
		if after := nativeRead(t, f, pinnedRoute, &tail); string(after) != string(beforeTail) {
			t.Fatal("oversized pinned archive continuation moved")
		}
	}
	if err := ValidateCurrentNonworkerFront(ctx, f.store.DB()); err != nil {
		t.Fatal(err)
	}
}
