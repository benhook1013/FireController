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
	// Seed the actual narrow copied-history predecessor and migrate only
	// through v9. Restamping a widened pull table would not exercise v9.
	f := newLegacyAPIFixture(t)
	const snapshot, source = "external-old-nine", "transfer-publisher"
	pull := mixedChannelPull()
	tx := historyWriterTx(t, f)
	historyMigrationSnapshot(t, tx, f.project, snapshot, 1)
	historyMigrationPull(t, tx, f.project, snapshot, 1, int(pull.Number), 0, source, false, false)
	recent := make([]RunSummary, 0, 3)
	for i, run := range pull.Runs {
		run.CoverageLimits = []string{}
		if i%8 < 4 {
			run.Outcome, run.Complete = "completed", true
			run.Attributable, run.Finalized = true, true
			run.HeadSHA, run.Reviewer = pull.HeadSHA, "Legacy reviewer"
			run.StartedAt, run.FinishedAt = "2026-10-01T00:00:00Z", "2026-10-01T00:01:00Z"
		}
		summary := summarizeRun(f.project, source, pull.Number, run)
		historyMigrationExec(t, tx, `INSERT INTO review_runs(project_id,snapshot_id,pull_number,run_order,id,source,source_run_id,channel,head_sha,reviewer,scope,outcome,attributable,complete,started_at,finished_at,found,accepted,routed,finalized,fixed,coverage_limits_json,snapshot_revision)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1)`, f.project, snapshot, pull.Number, i, summary.ID, source, run.SourceRunID,
			run.Channel, run.HeadSHA, run.Reviewer, run.Scope, run.Outcome, run.Attributable, run.Complete, run.StartedAt, run.FinishedAt,
			run.Found, run.Accepted, run.Routed, run.Finalized, summary.Fixed, mustJSON(run.CoverageLimits))
		if i >= len(pull.Runs)-3 {
			recent = append([]RunSummary{summary}, recent...)
		}
	}
	historyMigrationExec(t, tx, `UPDATE review_pulls SET run_count=?,recent_runs_json=? WHERE project_id=? AND snapshot_id=? AND number=?`, len(pull.Runs), mustJSON(recent), f.project, snapshot, pull.Number)
	historyMigrationExec(t, tx, `INSERT INTO review_workspace VALUES(?,1,?)`, f.project, snapshot)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	nine := reviewMigrationsThroughV15()[:9]
	if err := f.store.EnsureSchemaWithBackfill(t.Context(), "reviews", nine, backfillCurrentReviewIndexes); err != nil {
		t.Fatal(err)
	}
	var version, pullDDL, pullView string
	var laterObjects int
	if err := f.store.DB().QueryRow(`SELECT value,
		(SELECT sql FROM sqlite_schema WHERE name='review_pull_versions'),
		(SELECT sql FROM sqlite_schema WHERE name='review_pulls'),
		(SELECT count(*) FROM sqlite_schema WHERE name IN ('review_hosted_discovery_state','review_run_versions_external_source'))
		FROM metadata WHERE key='schema:reviews'`).Scan(&version, &pullDDL, &pullView, &laterObjects); err != nil ||
		version != "9" || reviewSchemaDefinition(pullDDL) != reviewSchemaDefinition(HistorySchemaSQLV10()[0]) ||
		reviewSchemaDefinition(pullView) != reviewSchemaDefinition(HistoryReadViewSQLV10()["review_pulls"]) || laterObjects != 0 {
		t.Fatal("fixture did not produce the genuine retained v9 layout", version, laterObjects, err)
	}
	type retained struct {
		revision, runs   int64
		snapshot, recent string
	}
	readRetained := func() retained {
		t.Helper()
		var got retained
		if err := f.store.DB().QueryRow(`SELECT w.revision,w.snapshot_id,p.run_count,p.recent_runs_json
			FROM review_workspace w JOIN review_pulls p USING(project_id,snapshot_id)
			WHERE w.project_id=? AND p.number=?`, f.project, pull.Number).Scan(&got.revision, &got.snapshot, &got.runs, &got.recent); err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := readRetained()
	if before.revision != 1 || before.snapshot != snapshot || before.runs != int64(len(pull.Runs)) || before.recent != mustJSON(recent) {
		t.Fatal("fixture did not retain the mixed-channel observation", before)
	}
	beforeTotals, err := readSummaryTotals(t.Context(), f.store.DB(), f.project, pull.Number)
	if err != nil || beforeTotals.runs != before.runs || beforeTotals.channels != (ChannelRunCounts{Hosted: 6, CLI: 6, Subagent: 6, Manual: 6}) {
		t.Fatal("fixture did not establish v9 channel totals", beforeTotals, err)
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if got := readRetained(); got != before {
		t.Fatal("v9 migration altered current snapshot", before, got)
	}
	// The v12 migration deliberately changes the cache to completed-only
	// counts; the authoritative retained run count still includes every run.
	wantCompleted := ChannelRunCounts{Hosted: 3, CLI: 3, Subagent: 3, Manual: 3}
	if got := channelCountsPull(t, f, ""); got.Pull.RunCount != before.runs || got.Pull.RunCounts != wantCompleted {
		t.Fatal("v9 migration altered retained channel totals", got)
	}
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:reviews'`).Scan(&version); err != nil || version != fmt.Sprint(ReviewTopologySchemaVersion) {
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
	for _, finding := range run.Findings {
		t.Run("retained route excluded "+finding.SourceFindingID, func(t *testing.T) {
			tx := historyWriterTx(t, f)
			defer tx.Rollback()
			route := FindingRoute{ID: "review_route_00000000000000000000000000000001", TargetPullNumber: 2, Revision: 1, State: "active", Disposition: "unadjudicated"}
			result, err := tx.ExecContext(t.Context(), `UPDATE review_finding_versions SET route_json=?
 WHERE project_id=? AND run_id=? AND source_finding_id=?
 AND run_version_revision=(SELECT max(version_revision) FROM review_run_versions WHERE project_id=? AND id=?)`, mustJSON(route), f.project, id, finding.SourceFindingID, f.project, id)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatal("expected exactly one retained finding", n, err)
			}
			_, err = ExternalHostedFinalizedRunAccepted(t.Context(), tx, f.project, 1, id)
			nativeErrorCode(t, err, "storage_unavailable")
		})
	}
	t.Run("already finalized settlement remains immutable", func(t *testing.T) {
		before := historyMigrationDatabaseDigest(t, f)
		replacement := append([]NativeFindingUpdate(nil), updates...)
		replacement[1].ProofNote = "Different valid proof note"
		err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			return FinalizeExternalHostedRun(ctx, tx, scope, NativeAdjudication{SourceRunID: run.SourceRunID,
				Findings: replacement, Finalized: true, FrozenCounts: &NativeCounts{Found: run.Found, Accepted: 2}})
		})
		nativeErrorCode(t, err, "not_found")
		if historyMigrationDatabaseDigest(t, f) != before {
			t.Fatal("already finalized settlement changed retained state")
		}
	})
	t.Run("commit proof requires a retained resolution time", func(t *testing.T) {
		tx := historyWriterTx(t, f)
		defer tx.Rollback()
		result, err := tx.ExecContext(t.Context(), `UPDATE review_finding_versions SET resolved_at=?
 WHERE project_id=? AND run_id=? AND source_finding_id='commit-proof' AND fix_sha!=''
 AND run_version_revision=(SELECT max(version_revision) FROM review_run_versions WHERE project_id=? AND id=?)`, "unknown", f.project, id, f.project, id)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatal("expected exactly one retained commit proof", n, err)
		}
		_, err = ExternalHostedFinalizedRunAccepted(t.Context(), tx, f.project, 1, id)
		nativeErrorCode(t, err, "storage_unavailable")
	})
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

func externalHostedRequestTimeFixture(t *testing.T) (*apiFixture, time.Time, func(string) error) {
	t.Helper()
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
	finish, err := time.Parse(time.RFC3339Nano, run.FinishedAt)
	if err != nil {
		t.Fatal(err)
	}
	return f, finish.Add(-time.Second), record
}

func TestExternalHostedRequestTimeRejectsZeroWithoutAnnotation(t *testing.T) {
	f, first, record := externalHostedRequestTimeFixture(t)
	err := record("0001-01-01T00:00:00Z")
	nativeErrorCode(t, err, "observation_conflict")
	var count int
	if err := f.store.DB().QueryRow("SELECT count(*) FROM review_hosted_request_times").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if err := record(first.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := record(first.Add(-time.Second).Format(time.RFC3339Nano)); err == nil {
		t.Fatal("unequal instant lost original binding")
	}
}

func TestExternalHostedRequestTimeCanonicalizesFirstOffsetAndReplaysUTC(t *testing.T) {
	f, first, record := externalHostedRequestTimeFixture(t)
	want := first.UTC().Format(time.RFC3339Nano)
	offset := first.In(time.FixedZone("-0400", -4*60*60)).Format(time.RFC3339Nano)
	if err := record(offset); err != nil {
		t.Fatal(err)
	}
	assertStored := func() {
		t.Helper()
		var raw string
		if err := f.store.DB().QueryRow(`SELECT requested_at FROM review_hosted_request_times`).Scan(&raw); err != nil || raw != want {
			t.Fatalf("retained request time = %q, want %q: %v", raw, want, err)
		}
	}
	assertStored()
	if err := record(want); err != nil {
		t.Fatal("UTC replay of retained instant failed", err)
	}
	assertStored()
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
	for _, kind := range []string{"qualified", "retained clock rollback", "ordinary clock rollback", "malformed retained time", "empty retained time", "ordinary", "missing", "other failure", "cancelled", "cli", "changed head", "changed trigger", "existing different evidence"} {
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
			var failedID, before string
			if kind != "missing" {
				failed := mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Attempt: &a})
				failedID = failed.ID
				before = nativeSnapshotBytes(t, f, failedID)
			}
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
			var retainedObserved string
			switch kind {
			case "retained clock rollback", "ordinary clock rollback":
				// Simulate a valid durable observation from before the wall clock moved back.
				retainedObserved = time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
			case "malformed retained time":
				retainedObserved = "not-an-observation-time"
			}
			if retainedObserved != "" || kind == "empty retained time" {
				if _, err := f.store.DB().ExecContext(t.Context(), `UPDATE review_snapshots SET observed_at=? WHERE project_id=? AND snapshot_id=(SELECT snapshot_id FROM review_workspace WHERE project_id=?)`, retainedObserved, f.project, f.project); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "retained clock rollback" {
				fresh := reviewRequest(0, []PullInput{nativePull(1)})
				fresh.ObservedAt = retainedObserved
				nativeErrorCode(t, validateObservation(&fresh), "validation_failed")
			}
			beforeRecovery := historyMigrationDatabaseDigest(t, f)
			err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				p := NativePublication{Pull: requestedPull, Attempt: &a}
				scope := core.Scope{ProjectID: f.project, PrincipalID: "synthetic-native-publisher"}
				if kind == "ordinary" || kind == "ordinary clock rollback" {
					_, err := PublishNative(ctx, tx, scope, p)
					return err
				}
				_, err := PublishRecoveredHostedAttempt(ctx, tx, scope, p)
				return err
			})
			if kind == "qualified" || kind == "retained clock rollback" {
				if err != nil {
					t.Fatal(err)
				}
				var current AttemptsResponse
				nativeRead(t, f, "/pulls/1/attempts", &current)
				if len(current.Items) != 1 || current.Items[0].SourceAttemptID != a.SourceAttemptID ||
					current.Items[0].State != "completed" || current.Items[0].SourceRunID != run.SourceRunID {
					t.Fatalf("recovery did not publish the completed original attempt: %+v", current.Items)
				}
				if retainedObserved != "" {
					var got string
					if err := f.store.DB().QueryRowContext(t.Context(), `SELECT s.observed_at FROM review_workspace w JOIN review_snapshots s ON (s.project_id,s.snapshot_id)=(w.project_id,w.snapshot_id) WHERE w.project_id=?`, f.project).Scan(&got); err != nil || got != retainedObserved {
						t.Fatalf("recovery changed the retained timestamp: %q %v", got, err)
					}
				}
			} else {
				if err == nil {
					t.Fatal("unqualified terminal history reopened")
				}
				if historyMigrationDatabaseDigest(t, f) != beforeRecovery {
					t.Fatal("unqualified recovery changed retained state")
				}
			}
			if kind == "malformed retained time" || kind == "empty retained time" || kind == "ordinary clock rollback" {
				nativeErrorCode(t, err, "validation_failed")
			}
			if kind == "changed head" || kind == "missing" {
				nativeErrorCode(t, err, "observation_conflict")
			}
			if failedID != "" && nativeSnapshotBytes(t, f, failedID) != before {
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

func TestPreparedObserverTransferComparesWithoutAuthoringOperationalProof(t *testing.T) {
	f := newAPIFixture(t)
	pull := nativePull(1)
	historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "retained-proof-existing-pull")
	externalInit(t, f)
	run := externalRun(1)
	original := externalMustPublish(t, f, run)
	scope := core.Scope{ProjectID: f.project, PrincipalID: "fixture"}
	proofFor := func(note string) *OperationalProof {
		return &OperationalProof{Note: note, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(note))), ActorID: scope.PrincipalID, RecordedAt: run.FinishedAt}
	}
	proof := proofFor("Verified by the authorized fixture operator")
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return FinalizeExternalHostedRun(ctx, tx, scope, NativeAdjudication{SourceRunID: run.SourceRunID,
			Finalized: true, FrozenCounts: &NativeCounts{Found: 1, Accepted: 1}, Findings: []NativeFindingUpdate{{
				SourceFindingID: run.Findings[0].SourceFindingID, Disposition: "accepted", DecisionReason: "Verified",
				Actor: scope.PrincipalID, DecidedAt: run.FinishedAt, OperationalProof: proof,
			}}})
	}); err != nil {
		t.Fatal(err)
	}
	id := ExternalHostedRunID(f.project, run.SourceRunID)
	var before RunDetailResponse
	nativeRead(t, f, "/runs/"+id, &before)
	if len(before.Findings) != 1 || !reflect.DeepEqual(before.Findings[0].OperationalProof, proof) {
		t.Fatal("fixture failed to retain operational proof")
	}
	var revision, version int64
	if err := f.store.DB().QueryRow(`SELECT w.revision,r.version_revision FROM review_workspace w
JOIN review_runs r ON r.project_id=w.project_id AND r.snapshot_id=w.snapshot_id WHERE w.project_id=? AND r.id=?`, f.project, id).Scan(&revision, &version); err != nil {
		t.Fatal(err)
	}
	retained := nativeSnapshotBytes(t, f, original.ID)
	run.Findings, run.Finalized, run.Accepted = []Finding{before.Findings[0].Finding}, true, 1
	pull.Runs = []RunInput{run}
	baseline := historyMigrationDatabaseDigest(t, f)
	previewURL := importBase(f) + "/transfer/preview"
	for _, test := range []struct {
		name, group, code string
		status            int
		mutate            func(*RunInput)
	}{
		{"altered", externalHostedSource, "observation_conflict", 409, func(r *RunInput) { r.Findings[0].OperationalProof = proofFor("Different observer proof") }},
		{"absent", externalHostedSource, "observation_conflict", 409, func(r *RunInput) { r.Findings[0].OperationalProof = nil }},
		{"unknown run", externalHostedSource, "observation_conflict", 409, func(r *RunInput) { r.SourceRunID = externalRun(2).SourceRunID }},
		{"ordinary producer", "ordinary-transfer-fixture", "validation_failed", 400, func(*RunInput) {}},
		{"wrong channel", externalHostedSource, "validation_failed", 400, func(r *RunInput) { r.Channel = "cli" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := pull
			candidate.Runs = append([]RunInput(nil), pull.Runs...)
			candidate.Runs[0].Findings = append([]Finding(nil), run.Findings...)
			test.mutate(&candidate.Runs[0])
			req := transferRequest(revision, TransferGroup{Source: test.group, Pulls: []PullInput{candidate}})
			requireImportResponse(t, importHTTP(f, previewURL, f.admin, "", "", importJSON(t, req)), test.status, test.code)
			if historyMigrationDatabaseDigest(t, f) != baseline {
				t.Fatal("refused comparison altered retained history")
			}
		})
	}
	req := transferRequest(revision, TransferGroup{Source: externalHostedSource, Pulls: []PullInput{pull}})
	transferApplyFor(t, f, req, "compare-operational-proof-no-authorship")
	var after RunDetailResponse
	nativeRead(t, f, "/runs/"+id, &after)
	var currentVersion int64
	if err := f.store.DB().QueryRow(`SELECT r.version_revision FROM review_workspace w
JOIN review_runs r ON r.project_id=w.project_id AND r.snapshot_id=w.snapshot_id WHERE w.project_id=? AND r.id=?`, f.project, id).Scan(&currentVersion); err != nil ||
		currentVersion != version || !reflect.DeepEqual(before.Run, after.Run) || !reflect.DeepEqual(before.Findings, after.Findings) || nativeSnapshotBytes(t, f, original.ID) != retained {
		t.Fatal("exact observer comparison created or changed retained proof", currentVersion, version, err)
	}
}
