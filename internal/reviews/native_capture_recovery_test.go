package reviews

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func captureFallback() RunInput {
	r := nativeUndecidedRun("review_evidence_fallback", 0)
	r.Outcome = "uncertain"
	r.Complete = false
	r.Attributable = false
	return r
}
func applyCaptureRecovery(f *apiFixture, b, a RunInput) (Receipt, error) {
	var r Receipt
	err := f.store.BackgroundWrite(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		var e error
		r, e = RecoverNativeCLIProjection(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "recovery-test"}, 1, b, a)
		return e
	})
	return r, err
}
func TestNativeCLIProjectionRecoveryPreservesHistory(t *testing.T) {
	f := newAPIFixture(t)
	before := captureFallback()
	old := mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &before})
	oldBytes := nativeSnapshotBytes(t, f, old.ID)
	after := nativeUndecidedRun(before.SourceRunID, 2)
	after.Findings[0].Title = strings.Repeat("界", 1000)
	got, err := applyCaptureRecovery(f, before, after)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != old.Revision+1 {
		t.Fatal(got)
	}
	if oldBytes != nativeSnapshotBytes(t, f, old.ID) {
		t.Fatal("old snapshot mutated")
	}
	var detail RunDetailResponse
	nativeRead(t, f, "/runs/"+runOpaqueID(f.project, nativeSource, before.SourceRunID), &detail)
	if !detail.Run.Complete || len(detail.Findings) != 2 || detail.Findings[0].Title != after.Findings[0].Title {
		t.Fatal("recovery lost findings", detail)
	}
	if _, err = applyCaptureRecovery(f, before, after); err == nil {
		t.Fatal("stale repeat allowed")
	}
}
func TestNativeCLIProjectionRecoveryRefusesChangedSource(t *testing.T) {
	for _, kind := range []string{"head", "time", "reviewer", "scope", "decided", "title-bound", "before-count", "before-limits"} {
		t.Run(kind, func(t *testing.T) {
			f := newAPIFixture(t)
			b := captureFallback()
			mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &b})
			a := nativeUndecidedRun(b.SourceRunID, 1)
			switch kind {
			case "head":
				a.HeadSHA = strings.Repeat("f", 40)
			case "time":
				a.FinishedAt = "2026-01-01T00:02:00Z"
			case "reviewer":
				a.Reviewer = "other"
			case "scope":
				a.Scope = "other"
			case "decided":
				a.Findings[0].Disposition = "accepted"
			case "title-bound":
				a.Findings[0].Title = strings.Repeat("x", 4097)
			case "before-count":
				b.Found = 1
			case "before-limits":
				b.CoverageLimits = []string{"other"}
			}
			counts := nativeProjectionCounts(t, f)
			if _, e := applyCaptureRecovery(f, b, a); e == nil {
				t.Fatal("accepted", kind)
			}
			for table, n := range counts {
				if countRows(t, f.store, table) != n {
					t.Fatal("mutation on failure", table)
				}
			}
		})
	}
}

func TestNativeCLIProjectionRecoveryAbsentCurrentTargetConflicts(t *testing.T) {
	for _, tc := range []string{"pull", "run"} {
		t.Run(tc, func(t *testing.T) {
			f := newAPIFixture(t)
			if tc == "run" {
				other := captureFallback()
				other.SourceRunID = "other-capture"
				mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &other})
			}
			before := captureFallback()
			recovered := nativeUndecidedRun(before.SourceRunID, 1)
			counts := nativeProjectionCounts(t, f)
			_, err := applyCaptureRecovery(f, before, recovered)
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "observation_conflict" || failure.Status != 409 {
				t.Fatal("missing current target is not an observation conflict", err)
			}
			for table, n := range counts {
				if countRows(t, f.store, table) != n {
					t.Fatal("missing target changed", table)
				}
			}
		})
	}
}

func TestNativeCLIProjectionRecoveryRetainsCurrentRunTotals(t *testing.T) {
	f := newAPIFixture(t)
	fallback := captureFallback()
	complete := nativeRun("unrelated-complete")
	mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &fallback})
	mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &complete})
	check := func(runs, incomplete int64, expected map[string]bool) []string {
		t.Helper()
		var detail PullResponse
		nativeRead(t, f, "/pulls/1", &detail)
		if detail.Pull.RunCount != runs || len(detail.Pull.RecentRuns) != len(expected) {
			t.Fatalf("current summary has incorrect run count: %+v", detail.Pull)
		}
		order := make([]string, 0, len(detail.Pull.RecentRuns))
		for _, run := range detail.Pull.RecentRuns {
			order = append(order, run.SourceRunID)
			want, exists := expected[run.SourceRunID]
			if !exists || run.Complete != want {
				t.Fatalf("unexpected current run: %+v", run)
			}
			delete(expected, run.SourceRunID)
		}
		var recordedRuns, recordedIncomplete int64
		err := f.store.DB().QueryRow(`SELECT run_count,incomplete_run_count FROM review_current_totals WHERE project_id=? AND pull_number=1`, f.project).Scan(&recordedRuns, &recordedIncomplete)
		if err != nil || recordedRuns != runs || recordedIncomplete != incomplete {
			t.Fatalf("stored totals runs=%d incomplete=%d, want %d/%d (%v)", recordedRuns, recordedIncomplete, runs, incomplete, err)
		}
		return order
	}
	before := check(2, 1, map[string]bool{fallback.SourceRunID: false, complete.SourceRunID: true})
	recovered := nativeUndecidedRun(fallback.SourceRunID, 1)
	if _, err := applyCaptureRecovery(f, fallback, recovered); err != nil {
		t.Fatal(err)
	}
	after := check(2, 0, map[string]bool{fallback.SourceRunID: true, complete.SourceRunID: true})
	if strings.Join(before, "|") != strings.Join(after, "|") {
		t.Fatalf("recovery moved an existing run: before=%v after=%v", before, after)
	}
	added := nativeRun("distinct-append")
	mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &added})
	check(3, 0, map[string]bool{fallback.SourceRunID: true, complete.SourceRunID: true, added.SourceRunID: true})
}
