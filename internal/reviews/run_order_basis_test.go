package reviews

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRunOrderBasisRetainsPhysicalPinAndPureSuffix(t *testing.T) {
	f := historyObservationFixture(t)

	const pull int64 = 7
	if err := putRunOrderBasis(t.Context(), f.store.DB(), f.project, pull, 20, 3); err != nil {
		t.Fatal(err)
	}
	if err := putRunOrderBasis(t.Context(), f.store.DB(), f.project, pull, 24, 4); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		revision, applied int64
		want              []string
	}{
		{19, 0, []string{"older-suffix", "worker", "delivery-tie", "delivery-new", "unknown"}},
		{22, 20, []string{"older-suffix", "delivery-new", "delivery-tie", "worker", "unknown"}},
		{24, 24, []string{"delivery-new", "delivery-tie", "worker", "older-suffix", "unknown"}},
	} {
		b, err := readRunOrderBasis(t.Context(), f.store.DB(), f.project, pull, c.revision)
		if err != nil || b.revision != c.applied {
			t.Fatalf("basis at %d: %v %v", c.revision, b, err)
		}
		keys := []runOrderKey{
			b.key("unknown", 0, true, "", ""),
			b.key("delivery-new", 1, false, "2026-12-02T02:00:00.000000002Z", ""),
			b.key("delivery-tie", 2, false, "2026-12-02T02:00:00.000000001Z", ""),
			b.key("worker", 3, true, "2026-12-02T03:00:00.000000001+01:00", ""),
			b.key("older-suffix", 4, true, "2026-12-02T01:00:00Z", ""),
		}
		slices.SortFunc(keys, func(a, b runOrderKey) int {
			if a.newestBefore(b) {
				return -1
			}
			if b.newestBefore(a) {
				return 1
			}
			return 0
		})
		got := make([]string, len(keys))
		for i, k := range keys {
			got[i] = k.id
		}
		if !slices.Equal(got, c.want) {
			t.Fatalf("order at %d: got %v, want %v", c.revision, got, c.want)
		}
	}
}

func TestDeliveryWorkerFrontHasCounterAndBoundedIndexSeek(t *testing.T) {
	f := historyObservationFixture(t)
	db := f.store.DB()
	ctx := t.Context()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 0; i < 2000; i++ {
		if err := installDeliveryWorker(ctx, tx, f.project, fmt.Sprint(i), 7, 1, int64(i), time.Unix(10, int64(i)).UTC().Format(time.RFC3339Nano), ""); err != nil {
			t.Fatal(err)
		}
	}
	n, got, err := seekDeliveryWorkers(ctx, tx, f.project, 7)
	if err != nil || n != 2000 || len(got) != 3 || got[0].id != "1999" || got[2].id != "1997" {
		t.Fatal(n, got, err)
	}
	n, got, err = seekDeliveryWorkers(ctx, tx, f.project, 8)
	if err != nil || n != 0 || len(got) != 0 {
		t.Fatal(n, got, err)
	}
	res, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+deliveryWorkerFrontSQL, f.project, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	var plan []string
	for res.Next() {
		var a, b, c int
		var detail string
		if err := res.Scan(&a, &b, &c, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	if p := strings.Join(plan, ";"); !strings.Contains(p, "SEARCH review_worker_run_front USING INDEX review_worker_run_chronological (project_id=? AND pull_number=?)") || strings.Contains(p, "TEMP B-TREE") {
		t.Fatal(p)
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 2000; i++ {
		if err := removeDeliveryWorker(ctx, tx, f.project, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	n, got, err = seekDeliveryWorkers(ctx, tx, f.project, 7)
	if err != nil || n != 1 || len(got) != 1 || got[0].id != "0" {
		t.Fatal(n, got, err)
	}
	if err := removeDeliveryWorker(ctx, tx, f.project, "0"); err != nil {
		t.Fatal(err)
	}
	n, got, err = seekDeliveryWorkers(ctx, tx, f.project, 7)
	if err != nil || n != 0 || len(got) != 0 {
		t.Fatal(n, got, err)
	}
}

func TestRunOrderBasisWriterProjectsCurrentWorkerPointer(t *testing.T) {
	f, token, path := subagentFixture(t)
	if err := f.store.EnsureSchema(t.Context(), RunOrderBasisDomain, RunOrderBasisSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	report := subagentRecord(t, f, token, path, "front-projection-current", subagentInput())
	n, front, err := seekDeliveryWorkers(t.Context(), f.store.DB(), f.project, 7)
	if err != nil || n != 1 || len(front) != 1 || front[0].id != report.ID {
		t.Fatal(n, front, err)
	}
	if front[0].revision != report.Revision {
		t.Fatal(front, report)
	}
}

func TestDeliveryRunBasisReplacementLeavesWorkerMembershipsAndEarlierCursor(t *testing.T) {
	f, token, path := subagentFixture(t)
	ctx := t.Context()
	if err := f.store.EnsureSchema(ctx, RunOrderBasisDomain, RunOrderBasisSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		subagentRecord(t, f, token, path, fmt.Sprintf("basis-worker-%d", i), subagentInput())
	}
	var before RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=2", &before)
	if before.Cursor == "" {
		t.Fatal(before)
	}
	oldContinuation := "/pulls/7/runs?limit=2&cursor=" + url.QueryEscape(before.Cursor)
	var originalNext RunsResponse
	nativeRead(t, f, oldContinuation, &originalNext)
	if originalNext.SnapshotID != before.SnapshotID || len(originalNext.Items) != 2 {
		t.Fatal(originalNext)
	}
	for _, item := range originalNext.Items {
		if slices.ContainsFunc(before.Items, func(prior RunSummary) bool { return prior.ID == item.ID }) {
			t.Fatal("old continuation repeated the first page", item.ID)
		}
	}

	if _, err := f.store.DB().ExecContext(ctx, `CREATE TRIGGER test_no_worker_replacement BEFORE UPDATE ON review_run_memberships
 WHEN EXISTS (SELECT 1 FROM review_worker_run_front w WHERE (w.project_id,w.id)=(OLD.project_id,OLD.id)) BEGIN
 SELECT RAISE(ABORT,'worker placement moved'); END;`); err != nil {
		t.Fatal(err)
	}
	var pullBefore PullResponse
	nativeRead(t, f, "/pulls/7", &pullBefore)
	pull := nativePull(7)
	run := nativeRun("basis-delivery-new")
	run.StartedAt = "2026-01-01T00:00:00Z"
	run.FinishedAt = "2026-01-01T13:00:00Z"
	pull.Runs = []RunInput{run}
	req := reviewRequest(pullBefore.Revision, []PullInput{pull})
	receipt := historyObservationPost(t, f, req, "basis-first-replacement")
	var result RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=2", &result)
	if len(result.Items) != 2 || result.Items[0].ID != runOpaqueID(f.project, req.Source, run.SourceRunID) || result.Cursor == "" {
		t.Fatal(result)
	}
	var next, oldNext RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=2&cursor="+url.QueryEscape(result.Cursor), &next)
	nativeRead(t, f, oldContinuation, &oldNext)
	if next.SnapshotID != receipt.ID || oldNext.SnapshotID != before.SnapshotID || len(next.Items) != 2 || len(oldNext.Items) != 2 ||
		next.Items[0].ID != before.Items[1].ID ||
		!slices.EqualFunc(oldNext.Items, originalNext.Items, func(got, want RunSummary) bool { return got.ID == want.ID }) {
		t.Fatal(next, oldNext)
	}
	var resultPull PullResponse
	nativeRead(t, f, "/pulls/7", &resultPull)
	if resultPull.Pull.RunCount != 51 || len(resultPull.Pull.RecentRuns) != 3 || resultPull.Pull.RecentRuns[0].ID != result.Items[0].ID {
		t.Fatal(resultPull)
	}
	// A fresh worker report over mixed history folds the suffix back to
	// chronology while validating the previous compact front at its own pin.
	mixedWorker := subagentInput()
	mixedWorker.StartedAt = "2026-01-01T14:00:00Z"
	mixedWorker.FinishedAt = "2026-01-01T14:01:00Z"
	mixed := subagentRecord(t, f, token, path, "basis-mixed-worker", mixedWorker)
	var active PullResponse
	nativeRead(t, f, "/pulls/7", &active)
	if active.Pull.RecentRuns[0].ID != mixed.ID || active.Pull.RunCount != 52 {
		t.Fatal(active)
	}
	older := nativeRun("basis-native-suffix")
	older.StartedAt = "2026-01-01T00:00:00Z"
	older.FinishedAt = "2026-01-01T00:01:00Z"
	mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Run: &older})
	var appended PullResponse
	nativeRead(t, f, "/pulls/7", &appended)
	if appended.Pull.RecentRuns[0].ID != runOpaqueID(f.project, nativeSource, older.SourceRunID) || appended.Pull.RunCount != 53 {
		t.Fatal(appended)
	}
	// Empty Delivery replacement has explicit retirement; the catalog keeps
	// workers in the chronological prefix but refuses new activity until reactivation.
	emptyRequest := reviewRequest(appended.Revision, []PullInput{})
	emptyRequest.Retired = []RetiredPull{{Number: 7, Reason: "superseded"}}
	empty := historyObservationPost(t, f, emptyRequest, "basis-worker-only")
	var preserved PullResponse
	nativeRead(t, f, "/pulls/7", &preserved)
	if preserved.SnapshotID != empty.ID || preserved.Pull.RecentRuns[0].ID != mixed.ID || preserved.Pull.RunCount != 51 {
		t.Fatal(preserved)
	}
	var timeline RunsResponse
	nativeRead(t, f, "/pulls/7/runs?view=timeline&limit=1", &timeline)
	if timeline.Items[0].ID != mixed.ID || timeline.Cursor == "" {
		t.Fatal(timeline)
	}
	var timelineNext RunsResponse
	nativeRead(t, f, "/pulls/7/runs?view=timeline&limit=2&cursor="+url.QueryEscape(timeline.Cursor), &timelineNext)
	if len(timelineNext.Items) != 2 || timelineNext.Items[0].ID == timeline.Items[0].ID || timelineNext.SnapshotID != timeline.SnapshotID {
		t.Fatal(timelineNext)
	}

}

func TestRunOrderBasisCursorContinuesFromFullSuffixPageIntoChronologicalPrefix(t *testing.T) {
	f, token, path := subagentFixture(t)
	if err := f.store.EnsureSchema(t.Context(), RunOrderBasisDomain, RunOrderBasisSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	subagentRecord(t, f, token, path, "suffix-page-worker", subagentInput())
	var pullBefore PullResponse
	nativeRead(t, f, "/pulls/7", &pullBefore)
	pull := nativePull(7)
	pull.Runs = []RunInput{nativeRun("suffix-page-delivery")}
	historyObservationPost(t, f, reviewRequest(pullBefore.Revision, []PullInput{pull}), "suffix-page-basis")
	var prefix RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=2", &prefix)
	if len(prefix.Items) != 2 || prefix.HasMore {
		t.Fatalf("expected two chronological-prefix rows: %+v", prefix)
	}

	older := nativeRun("suffix-page-first")
	newer := nativeRun("suffix-page-second")
	mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Run: &older})
	mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Run: &newer})

	var page RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=2", &page)
	if len(page.Items) != 2 || page.Items[0].SourceRunID != newer.SourceRunID ||
		page.Items[1].SourceRunID != older.SourceRunID || !page.HasMore || page.Cursor == "" {
		t.Fatalf("expected exactly two suffix rows and a continuation: %+v", page)
	}
	var continued RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=2&cursor="+url.QueryEscape(page.Cursor), &continued)
	if continued.SnapshotID != page.SnapshotID || len(continued.Items) != len(prefix.Items) ||
		continued.HasMore || continued.Cursor != "" ||
		!slices.EqualFunc(continued.Items, prefix.Items, func(got, want RunSummary) bool { return got.ID == want.ID }) {
		t.Fatalf("suffix continuation did not return the chronological prefix: %+v", continued)
	}
}

func TestRunOrderBasisPhysicalSuffixPageFiltersChannel(t *testing.T) {
	f, token, path := subagentFixture(t)
	if err := f.store.EnsureSchema(t.Context(), RunOrderBasisDomain, RunOrderBasisSchemaSQL()); err != nil {
		t.Fatal(err)
	}
	subagentRecord(t, f, token, path, "filtered-suffix-worker", subagentInput())
	var before PullResponse
	nativeRead(t, f, "/pulls/7", &before)
	pull := nativePull(7)
	pull.Runs = []RunInput{nativeRun("filtered-prefix")}
	historyObservationPost(t, f, reviewRequest(before.Revision, []PullInput{pull}), "filtered-suffix-basis")

	for _, id := range []string{"cli-older", "cli-middle", "cli-newer"} {
		run := nativeRun(id)
		mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Run: &run})
	}
	other := hostedReconciliationRun("hosted-newest")
	mustNativePublish(t, f, NativePublication{Pull: nativePull(7), Run: &other})
	var all, first, next RunsResponse
	nativeRead(t, f, "/pulls/7/runs?limit=1", &all)
	if len(all.Items) != 1 || all.Items[0].SourceRunID != other.SourceRunID {
		t.Fatalf("fixture did not put Hosted before CLI in the physical suffix: %+v", all)
	}
	nativeRead(t, f, "/pulls/7/runs?channel=cli&limit=2", &first)
	if len(first.Items) != 2 || !first.HasMore || first.Cursor == "" ||
		first.Items[0].Channel != "cli" || first.Items[0].SourceRunID != "cli-newer" ||
		first.Items[1].Channel != "cli" || first.Items[1].SourceRunID != "cli-middle" {
		t.Fatalf("filtered physical suffix page: %+v", first)
	}
	nativeRead(t, f, "/pulls/7/runs?channel=cli&limit=2&cursor="+url.QueryEscape(first.Cursor), &next)
	if next.SnapshotID != first.SnapshotID || len(next.Items) != 2 ||
		next.Items[0].SourceRunID != "cli-older" || next.Items[1].SourceRunID != "filtered-prefix" ||
		next.Items[0].Channel != "cli" || next.Items[1].Channel != "cli" || next.HasMore || next.Cursor != "" {
		t.Fatalf("filtered continuation into chronological prefix: %+v", next)
	}
}

func TestRunOrderBasisPrunesOnlyAnIndexedPageBehindEarliestPin(t *testing.T) {
	f := historyObservationFixture(t)
	tx := historyWriterTx(t, f)
	defer tx.Rollback()
	const pull int64 = 7
	ctx := t.Context()
	// Markers may predate snapshots; retain the predecessor selected by
	// an old snapshot and remove at most four unreachable markers.
	_ = historyWriterSnapshot(t, tx, f.project, 10)
	for i := 1; i <= 12; i++ {
		if err := writeRunOrderTransition(ctx, tx, f.project, pull, int64(i), 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := trimUnreachableRunOrderBases(ctx, tx, f.project, pull); err != nil {
		t.Fatal(err)
	}
	var count, min int
	if err := tx.QueryRowContext(ctx, `SELECT count(*),min(effective_revision) FROM review_run_order_bases WHERE project_id=? AND pull_number=?`, f.project, pull).Scan(&count, &min); err != nil || count != 8 || min != 5 {
		t.Fatal(count, min, err)
	}
	if err := trimUnreachableRunOrderBases(ctx, tx, f.project, pull); err != nil {
		t.Fatal(err)
	}
	if err := trimUnreachableRunOrderBases(ctx, tx, f.project, pull); err != nil {
		t.Fatal(err)
	}
	b, err := readRunOrderBasis(ctx, tx, f.project, pull, 10)
	if err != nil || b.revision != 10 {
		t.Fatal(b, err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*),min(effective_revision) FROM review_run_order_bases WHERE project_id=? AND pull_number=?`, f.project, pull).Scan(&count, &min); err != nil || count != 3 || min != 10 {
		t.Fatal(count, min, err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*),min(effective_revision) FROM review_run_order_transitions WHERE project_id=? AND pull_number=?`, f.project, pull).Scan(&count, &min); err != nil || count != 3 || min != 10 {
		t.Fatal(count, min, err)
	}
}
