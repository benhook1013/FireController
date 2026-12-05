package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

func mixedChannelPull() PullInput {
	p := nativePull(1)
	for i := 0; i < 24; i++ {
		p.Runs = append(p.Runs, RunInput{SourceRunID: fmt.Sprintf("channel-%02d", i), Channel: []string{"hosted", "cli", "subagent", "manual"}[i%4], Scope: "retained mixed outcome", Outcome: []string{"unknown", "active", "failed", "cancelled"}[i%4]})
	}
	return p
}

func externalRun(n int) RunInput {
	return RunInput{SourceRunID: fmt.Sprintf("run:00000000-0000-0000-0000-%012x", n), Channel: "hosted", HeadSHA: strings.Repeat("d", 40), Reviewer: "Configured CodeRabbit", Scope: "Original provider comparison", Outcome: "completed", Attributable: true, Complete: true, StartedAt: "2026-10-20T00:00:00Z", FinishedAt: "2026-10-20T00:01:00Z", Found: 1, Findings: []Finding{{SourceFindingID: fmt.Sprintf("provider-comment-%d", n), Title: "Original provider finding", Detail: "Retained literal provider detail", Severity: "medium", Disposition: "unadjudicated"}}}
}
func externalInit(t *testing.T, f *apiFixture) string {
	t.Helper()
	var cutoff string
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		cutoff, err = InitializeExternalHostedFrontier(ctx, tx, f.project, 701, 1)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return cutoff
}
func externalPublish(f *apiFixture, runs ...RunInput) (Receipt, bool, error) {
	var receipt Receipt
	var changed bool
	err := f.store.BackgroundWrite(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		receipt, changed, err = PublishExternalHosted(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "synthetic-observer"}, 701, 1, runs)
		return err
	})
	return receipt, changed, err
}
func externalMustPublish(t *testing.T, f *apiFixture, runs ...RunInput) Receipt {
	t.Helper()
	receipt, changed, err := externalPublish(f, runs...)
	if err != nil || !changed {
		t.Fatal(receipt, changed, err)
	}
	return receipt
}
func TestExternalHostedAdditiveArchiveReplayAndCapturedSnapshot(t *testing.T) {
	f := newAPIFixture(t)
	pull := mixedChannelPull()
	first := historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "external-initial")
	initial := channelCountsPull(t, f, "")
	original := nativeSnapshotBytes(t, f, first.ID)
	if externalInit(t, f) != "" {
		t.Fatal("unfinished legacy runs should not create a finish frontier")
	}
	run := externalRun(1)
	second := externalMustPublish(t, f, run)
	got := channelCountsPull(t, f, "")
	if got.Pull.RunCounts != (ChannelRunCounts{Hosted: 1}) || got.Pull.AttemptCount != initial.Pull.AttemptCount || got.Pull.HeadSHA != initial.Pull.HeadSHA || got.Pull.Title != initial.Pull.Title || got.Pull.State != initial.Pull.State {
		t.Fatal(got)
	}
	if channelCountsPull(t, f, first.ID).Pull.RunCounts != initial.Pull.RunCounts || nativeSnapshotBytes(t, f, first.ID) != original {
		t.Fatal("old snapshot changed")
	}
	var archive RunsResponse
	nativeRead(t, f, "/pulls/1/runs?limit=100", &archive)
	var id string
	for _, r := range archive.Items {
		if r.SourceRunID == run.SourceRunID {
			id = r.ID
			if r.HeadSHA != run.HeadSHA || r.Finalized || r.Accepted != 0 {
				t.Fatal(r)
			}
		}
	}
	if id == "" {
		t.Fatal("external source missing")
	}
	var detail RunDetailResponse
	nativeRead(t, f, "/runs/"+id, &detail)
	if len(detail.Findings) != 1 || detail.Findings[0].Detail != run.Findings[0].Detail || detail.Findings[0].Disposition != "unadjudicated" {
		t.Fatal(detail)
	}
	before := historyMigrationDatabaseDigest(t, f)
	changedSource := run
	changedSource.Findings = append([]Finding(nil), run.Findings...)
	changedSource.Findings[0].Detail = "Edited provider text must not overwrite capture"
	for i := 0; i < 2; i++ {
		if r, changed, err := externalPublish(f, changedSource); err != nil || changed || r != second {
			t.Fatal(r, changed, err)
		}
		if externalInit(t, f) != "" {
			t.Fatal("frontier advanced on restart")
		}
		if err := EnsureSchema(t.Context(), f.store); err != nil {
			t.Fatal(err)
		}
	}
	if before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("replay or restart wrote records")
	}
	nativeRead(t, f, "/runs/"+id, &detail)
	if detail.Findings[0].Detail != run.Findings[0].Detail {
		t.Fatal(detail)
	}
	zero := externalRun(2)
	zero.SourceRunID = "publication:00000000-0000-0000-0000-000000000002"
	zero.Found = 0
	zero.Findings = nil
	externalMustPublish(t, f, zero)
	assertCurrentSummaryReduction(t, f, 1)
}
func TestExternalHostedImmutableFrontierUsesRetainedOriginalHistory(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	r := externalRun(9)
	r.SourceRunID = "imported-run"
	r.StartedAt = "2026-10-20T00:00:00Z"
	r.FinishedAt = "2026-10-20T13:01:00.000000002+13:00"
	p.Runs = []RunInput{r}
	historyObservationPost(t, f, reviewRequest(0, []PullInput{p}), "frontier-original")
	// Complete observation omits the old run, but retained source history remains.
	historyObservationPost(t, f, reviewRequest(1, []PullInput{nativePull(1)}), "frontier-omitted")
	want := "2026-10-20T00:01:00.000000002Z"
	if got := externalInit(t, f); got != want {
		t.Fatal(got)
	}
	older := externalRun(1)
	if _, changed, err := externalPublish(f, older); err != nil || changed {
		t.Fatal(changed, err)
	}
	newer := externalRun(2)
	newer.FinishedAt = "2026-10-20T00:01:00.000000003Z"
	externalMustPublish(t, f, newer)
	if got := externalInit(t, f); got != want {
		t.Fatal("moving frontier", got)
	}
	if err := ValidateExternalHostedFrontiers(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
}
func TestExternalHostedExactImportedIdentityAndRefusals(t *testing.T) {
	f := newAPIFixture(t)
	imported := externalRun(1)
	p := nativePull(1)
	p.Runs = []RunInput{imported}
	historyObservationPost(t, f, reviewRequest(0, []PullInput{p}), "external-imported")
	externalInit(t, f)
	// Advance the genuine finish only; exact imported identity must still dedup.
	imported.FinishedAt = "2026-10-21T00:00:00Z"
	before := historyMigrationDatabaseDigest(t, f)
	if _, changed, err := externalPublish(f, imported); err != nil || changed || before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal(changed, err)
	}
	imported.HeadSHA = strings.Repeat("e", 40)
	_, _, err := externalPublish(f, imported)
	nativeErrorCode(t, err, "observation_conflict")
	for _, mutate := range []func(*RunInput){func(r *RunInput) { r.Finalized = true }, func(r *RunInput) { r.Complete = false }, func(r *RunInput) { r.Outcome = "uncertain" }, func(r *RunInput) { r.Accepted = 1 }, func(r *RunInput) { r.SourceRunID = "unprefixed" }, func(r *RunInput) { r.Findings[0].Disposition = "rejected" }, func(r *RunInput) { r.FinishedAt = "0001-01-01T00:00:00Z"; r.StartedAt = "" }, func(r *RunInput) { r.Findings[0].Detail = strings.Repeat("x", (16<<10)+1) }} {
		r := externalRun(3)
		mutate(&r)
		_, _, err := externalPublish(f, r)
		if err == nil {
			t.Fatal("invalid external source accepted", r)
		}
	}
	if _, _, err := externalPublish(f, make([]RunInput, maxPullRuns+1)...); err == nil {
		t.Fatal("unbounded batch")
	}
	tx := historyWriterTx(t, f)
	if _, err := InitializeExternalHostedFrontier(t.Context(), tx, f.project, 999, 1); err == nil {
		t.Fatal("repository rebind accepted")
	}
	_ = tx.Rollback()
	if before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("refused observations wrote records")
	}
}
func TestExternalHostedRollbackMissingRetiredAndConcurrentNative(t *testing.T) {
	f := newAPIFixture(t)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{nativePull(1)}), "external-original")
	if _, _, err := externalPublish(f, externalRun(1)); err == nil {
		t.Fatal("publisher skipped durable initialization")
	}
	externalInit(t, f)
	before := historyMigrationDatabaseDigest(t, f)
	tx := historyWriterTx(t, f)
	if _, changed, err := PublishExternalHosted(t.Context(), tx, core.Scope{ProjectID: f.project, PrincipalID: "synthetic-observer"}, 701, 1, []RunInput{externalRun(1)}); err != nil || !changed {
		t.Fatal(changed, err)
	}
	_ = tx.Rollback()
	if before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("caller rollback leaked archive")
	}
	if _, err := f.store.DB().Exec(`CREATE TRIGGER reject_external_event BEFORE INSERT ON events WHEN NEW.event_type='review.observed' BEGIN SELECT RAISE(ABORT,'synthetic external failure'); END`); err != nil {
		t.Fatal(err)
	}
	before = historyMigrationDatabaseDigest(t, f)
	if _, _, err := externalPublish(f, externalRun(1)); err == nil || before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("failed event leaked partial archive", err)
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER reject_external_event`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); _, _, err := externalPublish(f, externalRun(1)); errs <- err }()
	go func() {
		defer wg.Done()
		r := nativeRun("native-alongside-external")
		_, err := nativePublish(f, NativePublication{Pull: nativePull(1), Run: &r})
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := channelCountsPull(t, f, "")
	if got.Pull.RunCounts != (ChannelRunCounts{Hosted: 1, CLI: 1}) || got.Pull.AttemptCount != 0 {
		t.Fatal(got)
	}
	assertCurrentSummaryReduction(t, f, 1)
	var retained RunDetailResponse
	nativeRead(t, f, "/runs/"+runOpaqueID(f.project, nativeSource, "native-alongside-external"), &retained)
	if len(retained.Findings) != 1 || retained.Findings[0].Disposition != "accepted" || retained.Findings[0].ProofNote != "RETAINED_NATIVE_FIX" {
		t.Fatal("external append changed native decisions", retained)
	}
	// Full replacement is safe once the captured result has been handled.
	r := externalRun(1)
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return FinalizeExternalHostedRun(ctx, tx, core.Scope{ProjectID: f.project, PrincipalID: "fixture"}, NativeAdjudication{
			SourceRunID: r.SourceRunID, Finalized: true, FrozenCounts: &NativeCounts{Found: 1},
			Findings: []NativeFindingUpdate{{SourceFindingID: r.Findings[0].SourceFindingID, Disposition: "rejected", DecisionReason: "Fixture settled", Actor: "fixture", DecidedAt: r.FinishedAt}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	var rev int64
	f.store.DB().QueryRow(`SELECT revision FROM review_workspace WHERE project_id=?`, f.project).Scan(&rev)
	req := reviewRequest(rev, nil)
	req.Retired = []RetiredPull{{Number: 1, Reason: "defunct"}}
	historyObservationPost(t, f, req, "external-retired")
	before = historyMigrationDatabaseDigest(t, f)
	if _, changed, err := externalPublish(f, externalRun(2)); err != nil || changed || before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("retired pull reactivated", changed, err)
	}
	if _, err := f.store.DB().Exec(`UPDATE review_hosted_discovery_state SET cutoff_at='not-a-time'`); err != nil {
		t.Fatal(err)
	}
	if err := ValidateExternalHostedFrontiers(t.Context(), f.store.DB()); err == nil {
		t.Fatal("corrupt frontier accepted")
	}
}
func TestExternalHostedSchemaNineMigrationAndIdentityIndex(t *testing.T) {
	f := newAPIFixture(t)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{mixedChannelPull()}), "external-old-nine")
	before := channelCountsPull(t, f, "")
	removeDeliverySelectionForLegacyFixture(t, f.store)
	if _, err := f.store.DB().Exec(`DROP INDEX review_run_versions_external_source; DROP TABLE review_hosted_discovery_state; UPDATE metadata SET value='9' WHERE key='schema:reviews'`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, channelCountsPull(t, f, "")) {
		t.Fatal("v9 migration altered current snapshot")
	}
	var version string
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version != "15" {
		t.Fatal(version, err)
	}
	externalInit(t, f)
	beforeDigest := historyMigrationDatabaseDigest(t, f)
	if err := EnsureSchema(t.Context(), f.store); err != nil || beforeDigest != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("startup advanced frontier", err)
	}
	rows, err := f.store.DB().Query(`EXPLAIN QUERY PLAN SELECT pull_number,channel,head_sha FROM review_run_versions INDEXED BY review_run_versions_external_source WHERE project_id=? AND source_run_id=? LIMIT 1`, f.project, "run:00000000-0000-0000-0000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var a, b, c int
		var detail string
		if err = rows.Scan(&a, &b, &c, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail
	}
	if rows.Err() != nil || !strings.Contains(plan, "SEARCH review_run_versions USING INDEX review_run_versions_external_source (project_id=? AND source_run_id=?)") {
		t.Fatal(plan, rows.Err())
	}
}

func TestExternalHostedConflictingRetainedIdentityAndEncodedBound(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(1)
	r := externalRun(1)
	p.Runs = []RunInput{r}
	historyObservationPost(t, f, reviewRequest(0, []PullInput{p}), "identity-original")
	p.Runs = append([]RunInput(nil), p.Runs...)
	p.Runs[0].HeadSHA = strings.Repeat("e", 40)
	otherSource := reviewRequest(1, []PullInput{p})
	otherSource.Source = "independent-original-import"
	historyObservationPost(t, f, otherSource, "identity-reused")
	externalInit(t, f)
	r.FinishedAt = "2026-10-21T00:00:00Z"
	before := historyMigrationDatabaseDigest(t, f)
	if _, _, err := externalPublish(f, r); err == nil {
		t.Fatal("ambiguous prior source ID accepted")
	}
	oversized := externalRun(2)
	oversized.Found = 100
	oversized.Findings = nil
	for i := 0; i < 100; i++ {
		oversized.Findings = append(oversized.Findings, Finding{SourceFindingID: fmt.Sprint(i), Title: "Valid finding", Detail: strings.Repeat("<", 16<<10), Severity: "low"})
	}
	if _, _, err := externalPublish(f, oversized); err == nil {
		t.Fatal("individually valid escaped findings bypassed trusted detail limit")
	}
	if before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("conflicting or oversized input changed retained history")
	}
}

func TestExternalHostedTrustedLargeInventoryRetainsExactText(t *testing.T) {
	f := newAPIFixture(t)
	initial := historyObservationPost(t, f, reviewRequest(0, []PullInput{nativePull(1)}), "large-external-initial")
	old := nativeSnapshotBytes(t, f, initial.ID)
	externalInit(t, f)
	run := externalRun(20)
	run.Found = 20
	run.Findings = []Finding{}
	for i := 0; i < 20; i++ {
		run.Findings = append(run.Findings, Finding{SourceFindingID: fmt.Sprintf("large-provider-%d", i), Title: "Original complete finding", Detail: fmt.Sprintf("Source %d: ", i) + strings.Repeat("x", 14<<10), Severity: "medium", Disposition: "unadjudicated"})
	}
	body, err := json.Marshal([]RunInput{run})
	if err != nil || len(body) <= maxObservationBytes || len(body) >= maxRunDetailBytes {
		t.Fatal("fixture must exceed import cap and fit trusted detail", len(body), err)
	}
	externalMustPublish(t, f, run)
	var detail RunDetailResponse
	nativeRead(t, f, "/runs/"+runOpaqueID(f.project, externalHostedSource, run.SourceRunID), &detail)
	if detail.Run.Found != 20 || detail.Run.Finalized || len(detail.Findings) != 20 {
		t.Fatal("large external source truncated", detail.Run, len(detail.Findings))
	}
	for i, finding := range detail.Findings {
		if finding.Detail != run.Findings[i].Detail || finding.SourceFindingID != run.Findings[i].SourceFindingID {
			t.Fatal("large source text changed", i)
		}
	}
	if old != nativeSnapshotBytes(t, f, initial.ID) {
		t.Fatal("large publication changed retained snapshot")
	}
	if counts := channelCountsPull(t, f, "").Pull.RunCounts; counts != (ChannelRunCounts{Hosted: 1}) {
		t.Fatal("large run not counted", counts)
	}
}

func externalNearDetailLimit(t *testing.T) RunInput {
	t.Helper()
	run := externalRun(30)
	run.Found = 100
	run.Findings = []Finding{}
	run.CoverageLimits = []string{}
	for i := 0; i < 100; i++ {
		run.Findings = append(run.Findings, Finding{SourceFindingID: fmt.Sprintf("bounded-source-%d", i), Title: "Original finding", Severity: "medium", Disposition: "unadjudicated"})
	}
	body, err := json.Marshal([]RunInput{run})
	if err != nil {
		t.Fatal(err)
	}
	per := (maxRunDetailBytes - 16 - len(body)) / 600
	for i := range run.Findings {
		run.Findings[i].Detail = strings.Repeat("<", per)
	}
	body, err = json.Marshal([]RunInput{run})
	if err != nil {
		t.Fatal(err)
	}
	run.Findings[0].Detail += strings.Repeat("x", maxRunDetailBytes-16-len(body))
	body, err = json.Marshal([]RunInput{run})
	if err != nil || len(body) != maxRunDetailBytes-16 {
		t.Fatal("fixture must pass initial trusted encoding guard", len(body), err)
	}
	return run
}
func TestExternalHostedAuthoritativeDetailCapacityRollsBack(t *testing.T) {
	f := newAPIFixture(t)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{nativePull(1)}), "external-detail-capacity")
	externalInit(t, f)
	before := historyMigrationDatabaseDigest(t, f)
	_, _, err := externalPublish(f, externalNearDetailLimit(t))
	nativeErrorCode(t, err, "workspace_capacity")
	if before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("detail capacity failure leaked snapshots/findings/events")
	}
	externalMustPublish(t, f, externalRun(31))
}

func TestExternalHostedCaptureCannotBeForgedOrOmittedByFullObservation(t *testing.T) {
	f := newAPIFixture(t)
	pull := nativePull(1)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "external-initial")
	tx := historyWriterTx(t, f)
	fake := reviewRequest(1, []PullInput{pull})
	fake.Source = externalHostedSource
	_, err := admitObservation(t.Context(), tx, f.project, fake)
	if err == nil {
		t.Fatal("observation impersonated the observer")
	}
	tx.Rollback()
	externalInit(t, f)
	run := externalRun(1)
	externalMustPublish(t, f, run)
	tx = historyWriterTx(t, f)
	defer tx.Rollback()
	_, err = admitObservation(t.Context(), tx, f.project, reviewRequest(2, []PullInput{pull}))
	nativeErrorCode(t, err, "external_hosted_pending")
}

func TestPendingExternalHostedRetainsOriginalCaptureAcrossSettlementHistory(t *testing.T) {
	f := newAPIFixture(t)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{nativePull(1)}), "external-settlement-initial")
	externalInit(t, f)
	run := externalRun(1)
	externalMustPublish(t, f, run)
	scope := core.Scope{ProjectID: f.project, PrincipalID: "fixture"}
	id := ExternalHostedRunID(f.project, run.SourceRunID)
	checkPending := func(want []string) {
		t.Helper()
		got, err := PendingExternalHosted(t.Context(), f.store.DB(), f.project, 701, 1, 10)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("pending original capture: got %v want %v, err=%v", got, want, err)
		}
	}
	if got, err := PendingExternalHosted(t.Context(), f.store.DB(), f.project, 701, 1, -1); got != nil || err == nil {
		t.Fatal("negative limit must fail before reading an unbounded result", got, err)
	}
	if got, err := PendingExternalHosted(t.Context(), f.store.DB(), f.project, 701, 1, 0); len(got) != 0 || err != nil {
		t.Fatal("zero limit must remain empty", got, err)
	}
	checkPending([]string{id})
	partial := NativeAdjudication{SourceRunID: run.SourceRunID, Findings: []NativeFindingUpdate{{
		SourceFindingID: run.Findings[0].SourceFindingID, Disposition: "rejected", DecisionReason: "Fixture settled", Actor: scope.PrincipalID, DecidedAt: run.FinishedAt,
	}}}
	before := historyMigrationDatabaseDigest(t, f)
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return FinalizeExternalHostedRun(ctx, tx, scope, partial)
	})
	if err == nil || before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("the finalization boundary accepted partial input or changed history", err)
	}
	// Model an already retained progress version produced before the finalizer
	// required explicit finalization. It is still the original observer capture.
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, changed, err := updateSourceAdjudication(ctx, tx, scope, externalHostedSource, partial)
		if err == nil && !changed {
			t.Error("legacy progress fixture did not create an adjudication version")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	checkPending([]string{id})
	partial.Finalized, partial.FrozenCounts = true, &NativeCounts{Found: 1}
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return FinalizeExternalHostedRun(ctx, tx, scope, partial)
	}); err != nil {
		t.Fatal(err)
	}
	checkPending([]string{})
}

func TestExternalHostedFinalizedRunAcceptedMixedProof(t *testing.T) {
	f := newAPIFixture(t)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{nativePull(1)}), "external-replay-initial")
	externalInit(t, f)
	run := externalRun(1)
	for _, id := range []string{"commit-proof", "rejected"} {
		finding := run.Findings[0]
		finding.SourceFindingID = id
		run.Findings = append(run.Findings, finding)
	}
	run.Found = int64(len(run.Findings))
	externalMustPublish(t, f, run)
	scope := core.Scope{ProjectID: f.project, PrincipalID: "fixture"}
	note := "Synthetic operator verified the external remediation"
	updates := make([]NativeFindingUpdate, 0, len(run.Findings))
	for _, finding := range run.Findings {
		updates = append(updates, NativeFindingUpdate{SourceFindingID: finding.SourceFindingID, Disposition: "accepted",
			DecisionReason: "Fixture settled", Actor: scope.PrincipalID, DecidedAt: run.FinishedAt})
	}
	updates[0].OperationalProof = &OperationalProof{Note: note, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(note))), ActorID: scope.PrincipalID, RecordedAt: run.FinishedAt}
	updates[1].FixSHA, updates[1].ProofNote, updates[1].ResolvedAt = strings.Repeat("a", 40), "Synthetic commit proof", run.FinishedAt
	updates[2].Disposition = "rejected"
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return FinalizeExternalHostedRun(ctx, tx, scope, NativeAdjudication{SourceRunID: run.SourceRunID,
			Findings: updates, Finalized: true, FrozenCounts: &NativeCounts{Found: run.Found, Accepted: 2}})
	}); err != nil {
		t.Fatal(err)
	}
	id := ExternalHostedRunID(f.project, run.SourceRunID)
	got, err := ExternalHostedFinalizedRunAccepted(t.Context(), f.store.DB(), f.project, 1, id)
	if err != nil || got != 2 {
		t.Fatalf("mixed settlement replay: accepted=%d, err=%v; want 2", got, err)
	}
	t.Run("newest version must qualify", func(t *testing.T) {
		tx := historyWriterTx(t, f)
		defer tx.Rollback()
		var next int64
		if err := tx.QueryRowContext(t.Context(), `SELECT max(revision)+1 FROM review_snapshots WHERE project_id=?`, f.project).Scan(&next); err != nil {
			t.Fatal(err)
		}
		historyWriterSnapshot(t, tx, f.project, next)
		// Keep the older valid finalized version but model an inconsistent new
		// version with the same immutable run identity. It must not fall back.
		result, err := tx.ExecContext(t.Context(), `INSERT INTO review_run_versions(
 project_id,id,version_revision,pull_number,source,source_run_id,channel,head_sha,reviewer,scope,outcome,attributable,complete,started_at,finished_at,found,accepted,routed,finalized,fixed,coverage_limits_json)
 SELECT project_id,id,?,pull_number,source,source_run_id,channel,head_sha,reviewer,scope,outcome,attributable,complete,started_at,finished_at,found,accepted,routed,0,fixed,coverage_limits_json
 FROM review_run_versions WHERE project_id=? AND id=? AND finalized=1 ORDER BY version_revision DESC LIMIT 1`, next, f.project, id)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatal("missing newer run version", n, err)
		}
		if got, err := ExternalHostedFinalizedRunAccepted(t.Context(), tx, f.project, 1, id); err == nil {
			t.Fatalf("maintenance replay fell back to older version: accepted=%d", got)
		}
	})
	if _, err := f.store.DB().Exec(`UPDATE review_finding_versions
		SET operational_proof_json=json_set(operational_proof_json,'$.digest','invalid digest')
		WHERE project_id=? AND run_id=? AND operational_proof_json!='null'`, f.project, id); err != nil {
		t.Fatal(err)
	}
	if _, err := ExternalHostedFinalizedRunAccepted(t.Context(), f.store.DB(), f.project, 1, id); err == nil {
		t.Fatal("maintenance replay accepted an invalid retained operational proof")
	}
}

func TestExternalHostedRequestTimeRejectsZeroWithoutAnnotation(t *testing.T) {
	f := newAPIFixture(t)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{nativePull(1)}), "external-request-time-initial")
	externalInit(t, f)
	run := externalRun(1)
	externalMustPublish(t, f, run)
	record := func(requested string) error {
		return f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := RecordExternalHostedRequestTime(ctx, tx, f.project, 701, 1, run.HeadSHA, run.SourceRunID, requested, run.FinishedAt)
			return err
		})
	}
	err := record("0001-01-01T00:00:00Z")
	nativeErrorCode(t, err, "observation_conflict")
	var count int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM review_hosted_request_times").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	finish, err := time.Parse(time.RFC3339Nano, run.FinishedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := record(finish.Add(-time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	first := finish.Add(-time.Second)
	if err := record(first.In(time.FixedZone("-0400", -4*60*60)).Format(time.RFC3339Nano)); err != nil {
		t.Fatal("equal instant used different retained text", err)
	}
	var raw string
	if err := f.store.DB().QueryRow(`SELECT requested_at FROM review_hosted_request_times`).Scan(&raw); err != nil || raw != first.UTC().Format(time.RFC3339Nano) {
		t.Fatal(raw, err)
	}
	if err := record(first.Add(-time.Second).Format(time.RFC3339Nano)); err == nil {
		t.Fatal("unequal instant lost original binding")
	}

}

func TestExternalHostedSettlementRejectsRouteBeforeWrites(t *testing.T) {
	f := newAPIFixture(t)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{nativePull(1)}), "route-refusal-initial")
	externalInit(t, f)
	run := externalRun(1)
	externalMustPublish(t, f, run)
	scope := core.Scope{ProjectID: f.project, PrincipalID: "fixture"}
	before := historyMigrationDatabaseDigest(t, f)
	update := NativeFindingUpdate{SourceFindingID: run.Findings[0].SourceFindingID,
		Disposition: "routed", DecisionReason: "Fixture settled", Actor: scope.PrincipalID, DecidedAt: run.FinishedAt,
		Route: &FindingRoute{ID: "review_route_00000000000000000000000000000001", TargetPullNumber: 2, Revision: 1, State: "active", Disposition: "unadjudicated"}}
	apply := func(update NativeFindingUpdate) error {
		return f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			return FinalizeExternalHostedRun(ctx, tx, scope, NativeAdjudication{SourceRunID: run.SourceRunID, Finalized: true,
				FrozenCounts: &NativeCounts{Found: 1}, Findings: []NativeFindingUpdate{update}})
		})
	}
	err := apply(update)
	nativeErrorCode(t, err, "validation_failed")
	if !strings.Contains(err.Error(), "External Hosted settlement does not support routed findings") {
		t.Fatal("valid capture did not get the specific route refusal", err)
	}
	if historyMigrationDatabaseDigest(t, f) != before {
		t.Fatal("route refusal wrote state")
	}
	update.Disposition, update.Route = "rejected", nil
	if err := apply(update); err != nil {
		t.Fatal("unrouted settlement of the same capture failed", err)
	}
}

func TestRetainedHostedRecoveryDoesNotRelaxOrdinaryPublication(t *testing.T) {
	for _, kind := range []string{"qualified", "ordinary", "other failure", "cancelled", "cli", "changed head", "changed trigger", "existing different evidence"} {
		t.Run(kind, func(t *testing.T) {
			f := newAPIFixture(t)
			a := nativeAttempt("original-hosted-attempt", "failed")
			a.Channel = "hosted"
			a.FinishedAt = "2026-01-01T00:02:00Z"
			a.Reason = "hosted_finished_incomplete"
			a.TriggerID = "101"
			switch kind {
			case "other failure":
				a.Reason = "other_failure"
			case "cancelled":
				a.State = "cancelled"
				a.Reason = ""
			case "cli":
				a.Channel = "cli"
			}
			if kind == "existing different evidence" {
				prior := nativeRun("prior-evidence")
				prior.Channel = "hosted"
				mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &prior})
				a.SourceRunID = prior.SourceRunID
			}
			failed := mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Attempt: &a})
			before := nativeSnapshotBytes(t, f, failed.ID)
			run := nativeRun("recovered-evidence")
			run.Channel = a.Channel
			requestedPull := nativePull(1)
			if kind == "changed head" {
				requestedPull.HeadSHA = strings.Repeat("f", 40)
				run.HeadSHA, a.HeadSHA = requestedPull.HeadSHA, requestedPull.HeadSHA
			}
			mustNativePublish(t, f, NativePublication{Pull: requestedPull, Run: &run})
			a.State = "completed"
			a.Reason = ""
			a.SourceRunID = run.SourceRunID
			a.FinishedAt = "2026-01-01T00:03:00Z"
			if kind == "changed trigger" {
				a.TriggerID = "202"
			}
			err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				p := NativePublication{Pull: requestedPull, Attempt: &a}
				scope := core.Scope{ProjectID: f.project, PrincipalID: "synthetic-native-publisher"}
				if kind == "ordinary" {
					_, err := PublishNative(ctx, tx, scope, p)
					return err
				}
				_, err := PublishRecoveredHostedAttempt(ctx, tx, scope, p)
				return err
			})
			if kind == "qualified" {
				if err != nil {
					t.Fatal(err)
				}
				var current AttemptsResponse
				nativeRead(t, f, "/pulls/1/attempts", &current)
				if len(current.Items) != 1 || current.Items[0].SourceAttemptID != a.SourceAttemptID ||
					current.Items[0].State != "completed" || current.Items[0].SourceRunID != run.SourceRunID {
					t.Fatalf("recovery did not publish the completed original attempt: %+v", current.Items)
				}
			} else if err == nil {
				t.Fatal("unqualified terminal history reopened")
			}
			if kind == "changed head" {
				nativeErrorCode(t, err, "observation_conflict")
			}
			if after := nativeSnapshotBytes(t, f, failed.ID); after != before {
				t.Fatal("prior failed snapshot rewritten")
			}
		})
	}
}
func TestRetainedHostedRecoveryTokenScope(t *testing.T) {
	a := Attempt{SourceAttemptID: "original", SourceRunID: "evidence", Channel: "hosted", State: "completed"}
	token := retainedHostedRecovery{project: "project", attempt: "original", evidence: "evidence"}
	ctx := context.WithValue(t.Context(), retainedHostedRecoveryKey{}, token)
	if !allowsRetainedHostedRecovery(ctx, "project", nativeSource, "failed", "hosted_finished_incomplete", "", a) {
		t.Fatal("matching recovery denied")
	}
	for _, change := range []string{"project", "attempt", "evidence", "source", "old run", "state", "reason", "channel", "new state"} {
		project, source, state, reason, run := "project", nativeSource, "failed", "hosted_finished_incomplete", ""
		copy := a
		switch change {
		case "project":
			project = "other"
		case "attempt":
			copy.SourceAttemptID = "other"
		case "evidence":
			copy.SourceRunID = "other"
		case "source":
			source = "imported"
		case "old run":
			run = "old"
		case "state":
			state = "cancelled"
		case "reason":
			reason = "other_failure"
		case "channel":
			copy.Channel = "cli"
		case "new state":
			copy.State = "active"
		}
		if allowsRetainedHostedRecovery(ctx, project, source, state, reason, run, copy) {
			t.Fatal("unscoped token", change)
		}
	}
	if allowsRetainedHostedRecovery(t.Context(), "project", nativeSource, "failed", "hosted_finished_incomplete", "", a) {
		t.Fatal("ordinary context allowed recovery")
	}
}

func TestPreparedTransferCanCompareAlreadyRetainedExternalHostedRun(t *testing.T) {
	f := newAPIFixture(t)
	pull := nativePull(1)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "hosted-transfer-existing-pull")
	externalInit(t, f)
	run := externalRun(1)
	receipt := externalMustPublish(t, f, run)
	raw := nativeSnapshotBytes(t, f, receipt.ID)
	id := ExternalHostedRunID(f.project, run.SourceRunID)
	var before RunDetailResponse
	nativeRead(t, f, "/runs/"+id, &before)
	pull.Runs = []RunInput{run}
	req := transferRequest(receipt.Revision, TransferGroup{Source: externalHostedSource, Pulls: []PullInput{pull}})
	transferApplyFor(t, f, req, "compare-retained-hosted")
	var after RunDetailResponse
	nativeRead(t, f, "/runs/"+id, &after)
	if !reflect.DeepEqual(before.Run, after.Run) || !reflect.DeepEqual(before.Findings, after.Findings) ||
		nativeSnapshotBytes(t, f, receipt.ID) != raw {
		t.Fatal("observer content or original snapshots changed")
	}
}
