package reviews

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func publishStatus(t *testing.T, f *apiFixture, pins map[int64]SourceMetadataPin, p PullInput, ci, merge string, mergeState ...string) (SourcePublication, error) {
	t.Helper()
	state := ""
	if len(mergeState) != 0 {
		state = mergeState[0]
	}
	var receipt SourcePublication
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		receipt, err = PublishSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "service-lifecycle-sync"}, 701, pins, []SourceStatus{{Pull: p, CIState: ci, Mergeability: merge, MergeStateStatus: state}})
		return err
	})
	return receipt, err
}

func TestSourceStatusCASPreservesHistoryConcurrentEvidenceAndOrder(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	p.State = "open"
	p.Runs = []RunInput{nativeRun("retained")}
	old := f.observe(t, reviewRequest(0, []PullInput{p, nativePull(2)}), "start")["id"].(string)
	oldBytes := nativeSnapshotBytes(t, f, old)
	pins := sourcePins(t, f, 1)
	a := nativeAttempt("later", "prepared")
	metadata := p
	metadata.Runs = nil
	mustNativePublish(t, f, NativePublication{Pull: metadata, Attempt: &a})
	before := metadataRead(t, f, 1, "").Pull
	order := queueEditRequest(2, nil, nil)
	order.Order = []int64{2, 1}
	if w := queueEditHTTP(f, order, "concurrent-order"); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	pull := sourcePull(1, p.Title)
	if _, err := publishStatus(t, f, pins, pull, "pending", "conflicting"); err != nil {
		t.Fatal(err)
	}
	got := metadataRead(t, f, 1, "").Pull
	if got.CIState != "pending" || got.Mergeability != "conflicting" || got.RunCount != before.RunCount || got.AttemptCount != before.AttemptCount || !reflect.DeepEqual(got.RecentRuns, before.RecentRuns) {
		t.Fatal(got)
	}
	if nativeSnapshotBytes(t, f, old) != oldBytes {
		t.Fatal("old history changed")
	}
	var position int
	if err := f.store.DB().QueryRow(`SELECT q.key FROM review_workspace w
 JOIN review_queue_snapshots qs ON qs.project_id=w.project_id AND qs.snapshot_id=w.snapshot_id
 JOIN review_queue_versions qv ON qv.project_id=qs.project_id AND qv.id=qs.queue_version
 CROSS JOIN json_each(qv.queue_json) q WHERE w.project_id=? AND q.value=1`, f.project).Scan(&position); err != nil || position != 1 {
		t.Fatal("concurrent order changed", position, err)
	}
	counts := historyTableCounts(t, f)
	if r, err := publishStatus(t, f, sourcePins(t, f, 1), pull, "pending", "conflicting"); err != nil || r.ID != "" {
		t.Fatal(r, err)
	}
	if !reflect.DeepEqual(counts, historyTableCounts(t, f)) {
		t.Fatal("no-op created history")
	}
	if _, err := publishStatus(t, f, pins, sourcePull(1, "stale"), "success", "mergeable"); err != nil {
		t.Fatal(err)
	}
	if metadataRead(t, f, 1, "").Pull.Title != p.Title {
		t.Fatal("stale status pin overwrote concurrent display")
	}
}

func TestSourceStatusChangedComparisonClearsCreditAndOrdinaryPathRefusesStatus(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	p.State = "open"
	p.Complete = true
	f.observe(t, reviewRequest(0, []PullInput{p}), "start")
	changed := sourcePull(1, p.Title)
	changed.HeadSHA = strings.Repeat("c", 40)
	if _, err := publishStatus(t, f, sourcePins(t, f, 1), changed, "", "unknown"); err != nil {
		t.Fatal(err)
	}
	got := metadataRead(t, f, 1, "").Pull
	if got.CIState != "unknown" || got.Mergeability != "unknown" || got.Complete {
		t.Fatal("inherited credit", got)
	}
	changed.CIState = "success"
	if _, err := sourcePublish(f, sourcePins(t, f, 1), changed); err == nil {
		t.Fatal("ordinary metadata path accepted CI")
	}
	changed.CIState = ""
	if _, err := publishStatus(t, f, sourcePins(t, f, 1), changed, "optional", "mergeable"); err == nil {
		t.Fatal("invented passing CI state")
	}
}

func TestSourceStatusAutoMergeKeepsEnabledTimeAndClears(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	p.State = "open"
	f.observe(t, reviewRequest(0, []PullInput{p}), "start")
	publish := func(auto *PullAutoMerge) {
		t.Helper()
		pins := sourcePins(t, f, 1)
		err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := PublishSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "service-lifecycle-sync"}, 701, pins, []SourceStatus{{Pull: sourcePull(1, p.Title), MergeStateStatus: "BLOCKED", AutoMerge: auto, AutoMergeObserved: true}})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() *PullAutoMerge {
		t.Helper()
		var got PullResponse
		nativeRead(t, f, "/pulls/1?include_merge_status=true", &got)
		return got.Pull.MergeStatus.AutoMerge
	}
	graphQL := PullAutoMerge{Method: "squash", EnabledBy: "octo-cat", EnabledAt: "2026-12-11T08:00:00Z"}
	publish(&graphQL)
	if got := read(); got == nil || *got != graphQL {
		t.Fatal("GraphQL auto-merge not shown", got)
	}
	// A REST read has no enabled time; the earlier one stays for the same request.
	publish(&PullAutoMerge{Method: "squash", EnabledBy: "octo-cat"})
	if got := read(); got == nil || *got != graphQL {
		t.Fatal("REST read dropped the enabled time", got)
	}
	ordinary := sourcePull(1, "Renamed")
	if _, err := sourcePublish(f, sourcePins(t, f, 1), ordinary); err != nil {
		t.Fatal(err)
	}
	if got := read(); got == nil || *got != graphQL {
		t.Fatal("a publication without provider status cleared auto-merge", got)
	}
	// Selection publishes status without reading auto-merge; it must not clear it.
	pins := sourcePins(t, f, 1)
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := PublishSourceStatus(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "service-lifecycle-sync"}, 701, pins, []SourceStatus{{Pull: sourcePull(1, p.Title)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got == nil || *got != graphQL {
		t.Fatal("a status publication that did not read auto-merge cleared it", got)
	}
	publish(nil)
	if got := read(); got != nil {
		t.Fatal("disabled auto-merge still shown", got)
	}
}
