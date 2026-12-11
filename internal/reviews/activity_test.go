package reviews

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

func activityHTTP(t *testing.T, f *apiFixture, query string) ActivityResponse {
	t.Helper()
	w := f.call(http.MethodGet, importBase(f)+"/activity"+query, f.readToken, "", nil)
	var result ActivityResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("activity: %d %s", w.Code, w.Body.String())
	}
	return result
}
func activityTestRun(id, channel, at string) RunInput {
	return RunInput{SourceRunID: id, Channel: channel, Scope: "Original retained comparison", Outcome: "completed", Complete: true, Attributable: true, StartedAt: at, FinishedAt: at, Findings: []Finding{}, CoverageLimits: []string{}}
}
func activityTestAttempt(id, state, reason, at string) Attempt {
	return Attempt{SourceAttemptID: id, Channel: "cli", State: state, Reason: reason, StartedAt: at, FinishedAt: at}
}

func TestActivityEmptyDefaultsAndStrictWindow(t *testing.T) {
	f := newAPIFixture(t)
	before := historyMigrationDatabaseDigest(t, f)
	empty := activityHTTP(t, f, "")
	asOf, err := time.Parse(time.RFC3339Nano, empty.AsOf)
	if err != nil {
		t.Fatal(err)
	}
	since, _ := time.Parse(time.RFC3339Nano, empty.Since)
	until, _ := time.Parse(time.RFC3339Nano, empty.Until)
	if empty.ProjectID != f.project || empty.Timezone != "UTC" || !until.Equal(asOf) || until.Sub(since) != 24*time.Hour || empty.Totals != (ActivityCounts{}) || empty.Diagnostics != (ActivityDiagnostics{}) || empty.Coverage.Basis != "current_retained_results" || empty.Buckets == nil || len(empty.Coverage.Limits) == 0 {
		t.Fatal(empty)
	}
	for _, bucket := range empty.Buckets {
		if bucket.Hosted != 0 || bucket.CLI != 0 {
			t.Fatal(bucket)
		}
	}
	for _, query := range []string{"?since=0000-01-01T00:00:00%2B01:00&until=0000-01-01T01:00:00%2B01:00", "?hours=0", "?hours=169", "?hours=01", "?hours=1&hours=2", "?since=2025-01-01T00:00:00Z", "?until=2025-01-01T00:00:00Z", "?since=x&until=x", "?since=2025-01-01T00:00:00Z&until=2025-01-09T00:00:00Z", "?since=2025-01-02T00:00:00Z&until=2025-01-01T00:00:00Z", "?since=2099-01-01T00:00:00Z&until=2099-01-02T00:00:00Z", "?hours=1&since=2025-01-01T00:00:00Z&until=2025-01-02T00:00:00Z", "?timezone=Local", "?timezone=not_a_zone", "?timezone=", "?pull_number=0", "?pull_number=2147483648", "?private=true"} {
		if w := f.call(http.MethodGet, importBase(f)+"/activity"+query, f.readToken, "", nil); w.Code != 400 {
			t.Fatalf("query=%s status=%d", query, w.Code)
		}
	}
	if w := f.call(http.MethodGet, importBase(f)+"/activity", "", "", nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("activity read changed retained data")
	}
}

func TestActivityAcceptsIANAZonesAndLinks(t *testing.T) {
	f := newAPIFixture(t)
	for _, tt := range []struct{ query, name string }{
		{"UTC", "UTC"},
		{"America/New_York", "America/New_York"},
		{"US/Eastern", "US/Eastern"},
		{"NZ", "NZ"},
		{"Etc/GMT%2B5", "Etc/GMT+5"},
		{"Etc/GMT-3", "Etc/GMT-3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := activityHTTP(t, f, "?hours=1&timezone="+tt.query)
			if got.Timezone != tt.name {
				t.Fatalf("timezone = %q; want %q", got.Timezone, tt.name)
			}
		})
	}
}

func TestActivityWindowAcceptsOrdinaryRFC3339Offsets(t *testing.T) {
	f := newAPIFixture(t)
	got := activityHTTP(t, f, "?since=2025-01-01T13:00:00%2B01:00&until=2025-01-01T09:00:00-04:00")
	if got.Since != "2025-01-01T12:00:00Z" || got.Until != "2025-01-01T13:00:00Z" {
		t.Fatalf("UTC bounds = %q and %q", got.Since, got.Until)
	}
}

func TestActivityWindowPreservesExactFractionalBounds(t *testing.T) {
	f := newAPIFixture(t)
	for _, padding := range []string{"", strings.Repeat("0", 48)} {
		got := activityHTTP(t, f, "?since=2025-01-01T13:00:00.123456789"+padding+"%2B01:00&until=2025-01-01T09:00:00.0"+padding+"-04:00")
		if got.Since != "2025-01-01T12:00:00.123456789Z" || got.Until != "2025-01-01T13:00:00Z" {
			t.Fatalf("UTC bounds with %d padding digits = %q and %q", len(padding), got.Since, got.Until)
		}
	}
}

func TestActivityExplicitBoundsKeepValidUTCInstants(t *testing.T) {
	asOf := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		query        string
		since, until string
	}{
		{"since=0001-01-01T00:00:00Z&until=0001-01-01T01:00:00Z", "0001-01-01T00:00:00Z", "0001-01-01T01:00:00Z"},
		{"since=2025-01-01T13:00:00.123456789000%2B01:00&until=2025-01-01T09:00:00.987654321-04:00", "2025-01-01T12:00:00.123456789Z", "2025-01-01T13:00:00.987654321Z"},
	} {
		w, err := activityQuery(httptest.NewRequest(http.MethodGet, "/activity?"+tc.query, nil), asOf)
		if err != nil {
			t.Fatal(err)
		}
		got := newActivity("project", asOf, w)
		if got.Since != tc.since || got.Until != tc.until || len(got.Buckets) == 0 ||
			got.Buckets[0].Since != tc.since || got.Buckets[len(got.Buckets)-1].Until != tc.until {
			t.Fatalf("activity lost its exact UTC bounds: %+v", got)
		}
	}
}

func TestActivityHistoricalLocalLabelKeepsNegativeSubminuteOffset(t *testing.T) {
	start := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	w := activityWindow{since: start, until: end, location: time.FixedZone("negative-seconds", -52)}
	got := newActivity("project", end, w)
	if len(got.Buckets) != 1 || got.Buckets[0].Label != "1899-12-31T23:59:08-00:00:52" ||
		got.Buckets[0].Since != "1900-01-01T00:00:00Z" || got.Buckets[0].Until != "1900-01-01T01:00:00Z" {
		t.Fatalf("activity lost exact local sign or UTC bounds: %+v", got.Buckets)
	}
}

func TestActivityOriginalFinishOffsetsDSTAndSeparateDiagnostics(t *testing.T) {
	f := newAPIFixture(t)
	merged, closed, retired := nativePull(1), nativePull(2), nativePull(3)
	merged.State, closed.State, retired.State = "merged", "closed", "open"
	merged.Runs = []RunInput{activityTestRun("hosted-offset", "hosted", "2025-11-02T17:30:00+13:00"), activityTestRun("cli-before-fold", "cli", "2025-11-02T05:00:00.000000001Z")}
	merged.Runs[0].Finalized = false
	closed.Runs = []RunInput{activityTestRun("cli-after-fold", "cli", "2025-11-02T01:00:00-05:00"), activityTestRun("exact-exclusive-until", "cli", "2025-11-02T07:15:00Z"), activityTestRun("before-inclusive-since", "hosted", "2025-11-02T04:14:59.999999999Z")}
	retired.Runs = []RunInput{activityTestRun("just-before-until", "hosted", "2025-11-02T07:14:59.999999999Z"), activityTestRun("incomplete", "cli", "2025-11-02T06:30:00Z"), activityTestRun("failed-capture", "cli", "2025-11-02T06:30:00Z"), {SourceRunID: "undated-source", Channel: "hosted", Scope: "Incomplete original", Outcome: "unknown"}}
	retired.Runs[1].Complete = false
	retired.Runs[2].Outcome = "failed"
	retired.Runs[2].Complete = false
	retired.Attempts = []Attempt{activityTestAttempt("failed", "failed", "", "2025-11-02T06:30:00Z"), activityTestAttempt("held", "held", "source_unavailable", "2025-11-02T06:30:00Z"), activityTestAttempt("cooldown", "rate_limited", "hosted_allowance_cooldown", "2025-11-02T06:30:00Z"), activityTestAttempt("interrupted", "failed", "execution_interrupted", "2025-11-02T06:30:00Z"), activityTestAttempt("uncertain", "uncertain", "publication_not_proven", "2025-11-02T06:30:00Z"), activityTestAttempt("cancelled", "cancelled", "", "2025-11-02T06:30:00Z"), activityTestAttempt("active", "active", "", "2025-11-02T06:30:00Z"), activityTestAttempt("completed-attempt", "completed", "", "2025-11-02T06:30:00Z"), {SourceAttemptID: "undated-attempt", Channel: "cli", State: "held"}}
	first := historyObservationPost(t, f, reviewRequest(0, []PullInput{merged, closed, retired}), "activity-original")
	edit := queueEditHTTP(f, queueEditRequest(first.Revision, nil, []RetiredPull{{Number: 3, Reason: "defunct"}}), "retire-queue")
	if edit.Code != 201 {
		t.Fatal(edit.Code, edit.Body.String())
	}
	query := "?since=2025-11-02T04:15:00Z&until=2025-11-02T07:15:00Z&timezone=America%2FNew_York"
	before := historyMigrationDatabaseDigest(t, f)
	var result ActivityResponse
	raw := nativeRead(t, f, "/activity"+query, &result)
	if result.Totals != (ActivityCounts{Hosted: 2, CLI: 2}) || result.AveragesPerHour != (ActivityAverages{Hosted: 2.0 / 3, CLI: 2.0 / 3}) || result.Diagnostics != (ActivityDiagnostics{Failed: 1, Held: 2, Interrupted: 1, Unproven: 2}) || result.Coverage.ExcludedIncompleteResults != 1 || result.Coverage.UndatedResults != 1 || result.Coverage.UndatedAttempts != 1 {
		t.Fatal(result)
	}
	labels := []string{}
	for _, bucket := range result.Buckets {
		labels = append(labels, bucket.Label)
	}
	if !reflect.DeepEqual(labels, []string{"2025-11-02T00:00:00-04:00", "2025-11-02T01:00:00-04:00", "2025-11-02T01:00:00-05:00", "2025-11-02T02:00:00-05:00"}) || !result.Buckets[0].Partial || result.Buckets[1].Partial || result.Buckets[2].Partial || !result.Buckets[3].Partial {
		t.Fatal("DST/partial hours", result.Buckets)
	}
	if result.Buckets[0].Hosted != 1 || result.Buckets[1].CLI != 1 || result.Buckets[2].CLI != 1 || result.Buckets[3].Hosted != 1 {
		t.Fatal(result.Buckets)
	}
	selected := activityHTTP(t, f, query+"&pull_number=3")
	if selected.PullNumber != 3 || selected.Totals != (ActivityCounts{Hosted: 1}) {
		t.Fatal("retired PR excluded", selected)
	}
	if bytes.Contains(raw, []byte("Original retained")) || bytes.Contains(raw, []byte("failed-capture")) {
		t.Fatal("activity exposed source text")
	}
	if before != historyMigrationDatabaseDigest(t, f) {
		t.Fatal("activity mutated history")
	}
	// The snapshot is recorded now; its records' original finish dates stay in 2025.
	if now := activityHTTP(t, f, "?hours=1"); now.Totals != (ActivityCounts{}) {
		t.Fatal("snapshot time substituted for original finish", now)
	}
}

func TestActivityCurrentIdentitySurvivesAdjudicationVersionsAndIsolation(t *testing.T) {
	f := newAPIFixture(t)
	run := nativeUndecidedRun("same-provider-result", 1)
	first := mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &run})
	original := nativeSnapshotBytes(t, f, first.ID)
	input := nativeAdjudicationInput(run)
	decideNativeFinding(&input.Findings[0], "accepted")
	if _, changed, err := applyNativeAdjudication(f, input); err != nil || !changed {
		t.Fatal(changed, err)
	}
	input.Finalized = true
	input.FrozenCounts = &NativeCounts{Found: 1, Accepted: 1}
	if _, changed, err := applyNativeAdjudication(f, input); err != nil || !changed {
		t.Fatal(changed, err)
	}
	result := activityHTTP(t, f, "?since=2026-01-01T00:00:00Z&until=2026-01-01T01:00:00Z")
	if result.Totals.CLI != 1 || nativeSnapshotBytes(t, f, first.ID) != original {
		t.Fatal("versions counted twice or original bytes changed", result)
	}
	if _, err := f.store.DB().Exec(`INSERT INTO projects VALUES('activity-other','Other',702,'owner/other')`); err != nil {
		t.Fatal(err)
	}
	if w := f.call(http.MethodGet, "/api/v1/projects/activity-other/reviews/activity", f.readToken, "", nil); w.Code != 403 {
		t.Fatal("cross-project activity disclosed", w.Code)
	}
}

func TestActivityCandidateLimitRefusesWithoutPartialTotals(t *testing.T) {
	f := newAPIFixture(t)
	runs, attempts := nativePull(1), nativePull(2)
	const finished = "2025-01-02T00:29:00+23:59"
	runs.Runs = []RunInput{activityTestRun("cap-run", "cli", finished)}
	attempts.Attempts = []Attempt{activityTestAttempt("cap-attempt", "failed", "", finished)}
	observation := reviewRequest(0, []PullInput{runs, attempts})
	historyObservationPost(t, f, observation, "activity-capacity")

	// The ordinary observation creates the workspace and one authoritative
	// projection per read path. Expand those projected rows for the reader limit.
	tx := historyWriterTx(t, f)
	finishSeconds := time.Date(2025, 1, 1, 0, 30, 0, 0, time.UTC).Unix()
	result, err := tx.ExecContext(t.Context(), `WITH RECURSIVE
 copies(n) AS (VALUES (1) UNION ALL SELECT n+1 FROM copies WHERE n<?),
 anchors AS MATERIALIZED (
  SELECT * FROM review_activity_current
  WHERE project_id=? AND channel='cli' AND finish_seconds=? AND finish_nanos=0
  AND ((kind='run' AND pull_number=? AND source='' AND identity=? AND classification='complete')
    OR (kind='attempt' AND pull_number=? AND source=? AND identity=? AND classification='failed'))
 )
 INSERT INTO review_activity_current(project_id,kind,source,identity,pull_number,finish_seconds,finish_nanos,channel,classification)
 SELECT project_id,kind,source,identity||'-cap-'||n,pull_number,finish_seconds,finish_nanos,channel,classification
 FROM anchors CROSS JOIN copies`, activityRowLimit, f.project, finishSeconds,
		runs.Number, runOpaqueID(f.project, observation.Source, runs.Runs[0].SourceRunID),
		attempts.Number, observation.Source, attempts.Attempts[0].SourceAttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if copied, err := result.RowsAffected(); err != nil || copied != 2*activityRowLimit {
		t.Fatalf("expected %d copies per projected anchor, inserted %d total: %v", activityRowLimit, copied, err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	query := "?since=2025-01-01T00:00:00Z&until=2025-01-01T01:00:00Z"
	for i, aggregate := range []func(context.Context, *sql.Tx, string, activityWindow, *ActivityResponse) error{activityRuns, activityAttempts} {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		req := httptest.NewRequest(http.MethodGet, "/activity"+query+"&pull_number="+strconv.Itoa(i+1), nil)
		asOf := time.Now().UTC()
		window, err := activityQuery(req, asOf)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		tx, err := f.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		response := newActivity(f.project, asOf, window)
		var failure *core.Error
		err = aggregate(ctx, tx, f.project, window, &response)
		tx.Rollback()
		cancel()
		if !errors.As(err, &failure) || failure.Code != "review_activity_limit" {
			t.Fatalf("aggregate %d missed its candidate limit: %v", i, err)
		}
	}
	// The direct aggregates prove the limit code. Mounted requests may
	// hit their own deadline first; neither refusal may return partial totals.
	for _, pull := range []string{"1", "2"} {
		w := f.call(http.MethodGet, importBase(f)+"/activity"+query+"&pull_number="+pull, f.readToken, "", nil)
		var body struct {
			Error  struct{ Code, Message string }
			Totals any
		}
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Totals != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		var envelope map[string]json.RawMessage
		if json.Unmarshal(w.Body.Bytes(), &envelope) != nil || len(envelope) != 2 || envelope["error"] == nil || envelope["request_id"] == nil {
			t.Fatal("capacity/deadline refusal returned partial activity", w.Body.String())
		}
		if w.Code == 409 {
			if body.Error.Code != "review_activity_limit" || !strings.Contains(body.Error.Message, "Narrow") {
				t.Fatal(w.Body.String())
			}
		} else if w.Code != 503 || body.Error.Code != "overloaded" {
			t.Fatal(w.Code, w.Body.String())
		}
		t.Logf("PR %s: fail-closed activity refusal HTTP %d / %s", pull, w.Code, body.Error.Code)
	}
}

func TestActivityOrdinaryCountsUnderCandidateLimit(t *testing.T) {
	control := newAPIFixture(t)
	controlPull := nativePull(1)
	controlPull.Runs = []RunInput{activityTestRun("ordinary-window", "cli", "2025-01-01T00:29:00Z")}
	controlPull.Attempts = []Attempt{activityTestAttempt("ordinary-window", "failed", "", "2025-01-01T00:29:00Z")}
	historyObservationPost(t, control, reviewRequest(0, []PullInput{controlPull}), "activity-ordinary-window")
	inWindow := activityHTTP(t, control, "?since=2025-01-01T00:00:00Z&until=2025-01-01T01:00:00Z")
	if inWindow.Totals.CLI != 1 || inWindow.Diagnostics.Failed != 1 {
		t.Fatalf("ordinary window lost its CLI run or failed attempt: %+v", inWindow)
	}
	empty := activityHTTP(t, control, "?since=2025-02-02T00:00:00Z&until=2025-02-02T01:00:00Z")
	if empty.Totals != (ActivityCounts{}) || empty.Diagnostics != (ActivityDiagnostics{}) {
		t.Fatal(empty)
	}
}

func TestActivitySupportedOriginalOffsets(t *testing.T) {
	f := newAPIFixture(t)
	pull := nativePull(1)
	instant := time.Date(2025, 1, 1, 12, 34, 0, 0, time.UTC)
	for index, offset := range []int{14 * 3600, 23*3600 + 59*60, -23*3600 - 59*60, 24 * 3600, -24 * 3600} {
		at := instant.In(time.FixedZone("original", offset)).Format(time.RFC3339Nano)
		pull.Runs = append(pull.Runs, activityTestRun(fmt.Sprintf("offset-%d", index), "cli", at))
		pull.Attempts = append(pull.Attempts, activityTestAttempt(fmt.Sprintf("offset-attempt-%d", index), "held", "source_unavailable", at))
	}
	historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "original-offsets")
	result := activityHTTP(t, f, "?since=2025-01-01T12:00:00Z&until=2025-01-01T13:00:00Z")
	if result.Totals.CLI != 5 || result.Diagnostics.Held != 5 {
		t.Fatal("supported original offsets were silently omitted", result.Totals)
	}
}

func TestActivityUsesProvenNativeObserverReconciliationNotGuessedImportAliases(t *testing.T) {
	f := newAPIFixture(t)
	external, prior := hostedReconciliationExternal(t, f, 1)
	query := "?since=2026-10-20T00:00:00Z&until=2026-10-20T01:00:00Z"
	if got := activityHTTP(t, f, query); got.Totals.Hosted != 1 {
		t.Fatal(got)
	}
	original := nativeSnapshotBytes(t, f, prior.ID)
	replacement := activityTestRun("canonical-native", "hosted", external.FinishedAt)
	replacement.HeadSHA = external.HeadSHA
	native := mustNativePublish(t, f, NativePublication{Pull: nativePull(1), Run: &replacement, ExternalHostedSourceID: external.SourceRunID})
	if got := activityHTTP(t, f, query); got.Totals.Hosted != 1 || nativeSnapshotBytes(t, f, prior.ID) != original {
		t.Fatal("proven observer alias counted twice or historical source changed", got)
	}
	imported := nativePull(1)
	imported.Runs = []RunInput{activityTestRun(external.SourceRunID, "hosted", external.FinishedAt)}
	transferApplyFor(t, f, transferRequest(native.Revision, TransferGroup{Source: "separate-imported-producer", Pulls: []PullInput{imported}}), "separate-producer")
	if got := activityHTTP(t, f, query); got.Totals.Hosted != 2 {
		t.Fatal("distinct imported provenance was guessed away", got)
	}
}

func TestActivityIndexMigrationAndScopedSeeks(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(7)
	p.Runs = []RunInput{
		activityTestRun("dated", "hosted", "2025-11-02T04:15:00.000000001Z"),
		{SourceRunID: "undated", Channel: "cli", Scope: "Missing provider date", Outcome: "unknown"},
	}
	p.Attempts = []Attempt{
		activityTestAttempt("dated", "held", "source_unavailable", "2025-11-02T04:16:00.000000001Z"),
		{SourceAttemptID: "undated", Channel: "cli", State: "held"},
	}
	historyObservationPost(t, f, reviewRequest(0, []PullInput{p}), "activity-index-predecessor")
	// Only the derived schema is absent on a canonical predecessor.
	if _, err := f.store.DB().Exec(`DROP TABLE review_activity_current; DROP TABLE review_activity_undated;
 DELETE FROM metadata WHERE key='schema:review_activity_index'`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if err := checkActivityIndexTestSnapshot(t, f.store.DB(), nil); err != nil {
		t.Fatal(err)
	}
	for _, pull := range []int64{0, 7} {
		suffix := ""
		if pull != 0 {
			suffix = "&pull_number=7"
		}
		got := activityHTTP(t, f, "?since=2025-11-02T04:15:00.000000001Z&until=2025-11-02T04:17:00Z"+suffix)
		if got.Totals.Hosted != 1 || got.Diagnostics.Held != 1 || got.Coverage.UndatedResults != 1 || got.Coverage.UndatedAttempts != 1 {
			t.Fatal(got)
		}
		expected := "review_activity_project_time"
		if pull != 0 {
			expected = "review_activity_pull_time"
		}
		query, args := activityRange(f.project, "attempt", activityWindow{since: time.Unix(0, 0), until: time.Unix(60, 1), pull: pull})
		var id, parent, unused int
		var detail string
		err := f.store.DB().QueryRow(`EXPLAIN QUERY PLAN SELECT classification`+query, args...).Scan(&id, &parent, &unused, &detail)
		if err != nil || !strings.Contains(detail, "SEARCH") || !strings.Contains(detail, expected) || !strings.Contains(detail, "finish_seconds") {
			t.Fatal(detail, err)
		}
	}
	// Compare from retained authority, not just the cache's aggregate agreement.
	if _, err := f.store.DB().Exec(`UPDATE review_activity_current SET finish_nanos=0 WHERE kind='run' AND classification='complete'`); err != nil {
		t.Fatal(err)
	}
	if err := checkActivityIndexTestSnapshot(t, f.store.DB(), nil); err == nil {
		t.Fatal("projection accepted an altered original finish")
	}
	if err := EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("startup accepted an altered projection")
	}
}

type activityIndexQueryCounter struct {
	HistoryQuery
	pointReads int
}

func (c *activityIndexQueryCounter) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.pointReads++
	return c.HistoryQuery.QueryRowContext(ctx, query, args...)
}

func checkActivityIndexTestSnapshot(t *testing.T, db *sql.DB, count *int) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if count == nil {
		return ValidateActivityIndex(ctx, tx)
	}
	q := &activityIndexQueryCounter{HistoryQuery: tx}
	err = validateActivityIndex(ctx, q)
	*count = q.pointReads
	return err
}

func TestActivityIndexChecksBoundedBatchesAndFinalPartialBatch(t *testing.T) {
	f := newAPIFixture(t)
	p := nativePull(7)
	for i := 0; i < 64; i++ {
		p.Runs = append(p.Runs, activityTestRun(fmt.Sprintf("batch-%03d", i), "hosted", "2025-11-02T04:15:00.000000001Z"))
	}
	// The source reader visits all runs before attempts; the only attempt
	// therefore makes up the final partial batch on its own.
	const finalAttempt = "final-attempt"
	p.Attempts = []Attempt{activityTestAttempt(finalAttempt, "failed", "", "2025-11-02T04:15:00.000000001Z")}
	historyObservationPost(t, f, reviewRequest(0, []PullInput{p}), "activity-index-batches")
	f.store.DB().SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := ValidateActivityIndex(ctx, f.store.DB()); err != nil {
		t.Fatal("single-slot pooled validation failed:", err)
	}
	var pointReads int
	if err := checkActivityIndexTestSnapshot(t, f.store.DB(), &pointReads); err != nil {
		t.Fatal(err)
	}
	if pointReads != 3 {
		t.Fatalf("expected two exact batches and one total count; got %d point queries", pointReads)
	}
	result, err := f.store.DB().Exec(`UPDATE review_activity_current SET finish_nanos=0
 WHERE project_id=? AND kind='attempt' AND identity=? AND finish_nanos=1`, f.project, finalAttempt)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatal("expected to alter only the dated final attempt", n, err)
	}
	if err := checkActivityIndexTestSnapshot(t, f.store.DB(), &pointReads); err == nil || pointReads != 2 {
		t.Fatal("expected the second exact batch to reject the altered attempt", pointReads, err)
	}
}

func TestActivityIndexMovesCurrentCountsWithoutRewritingHistory(t *testing.T) {
	f := newAPIFixture(t)
	pull := nativePull(8)
	pull.Runs = []RunInput{{SourceRunID: "later-finished", Channel: "cli", Scope: "Original retained comparison", Outcome: "unknown"}}
	pull.Attempts = []Attempt{{SourceAttemptID: "later-finished", Channel: "cli", State: "unknown"}}
	historyObservationPost(t, f, reviewRequest(0, []PullInput{pull}), "activity-index-before")
	const query = "?since=2025-11-02T04:15:00Z&until=2025-11-02T04:17:00Z"
	before := activityHTTP(t, f, query)
	if before.Coverage.UndatedResults != 1 || before.Coverage.UndatedAttempts != 1 {
		t.Fatal(before)
	}
	pull.Runs[0] = activityTestRun("later-finished", "cli", "2025-11-02T04:16:00Z")
	pull.Attempts[0] = activityTestAttempt("later-finished", "failed", "", "2025-11-02T04:16:00Z")
	historyObservationPost(t, f, reviewRequest(1, []PullInput{pull}), "activity-index-after")
	for _, suffix := range []string{"", "&pull_number=8"} {
		after := activityHTTP(t, f, query+suffix)
		if after.Coverage.UndatedResults != 0 || after.Coverage.UndatedAttempts != 0 || after.Totals.CLI != 1 || after.Diagnostics.Failed != 1 {
			t.Fatal(after)
		}
	}
	var originalRun, originalAttempt int
	err := f.store.DB().QueryRow(`SELECT
 (SELECT count(*) FROM review_run_versions WHERE version_revision=1 AND finished_at=''),
 (SELECT count(*) FROM review_attempt_versions WHERE version_revision=1 AND finished_at='')`).Scan(&originalRun, &originalAttempt)
	if err != nil || originalRun != 1 || originalAttempt != 1 {
		t.Fatal(originalRun, originalAttempt, err)
	}
	if err := checkActivityIndexTestSnapshot(t, f.store.DB(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestActivityHistoricalLocalLabelKeepsOffsetSeconds(t *testing.T) {
	f := newAPIFixture(t)
	got := activityHTTP(t, f, "?since=1900-01-01T00:00:00Z&until=1900-01-01T01:00:00Z&timezone=Europe%2FParis")
	if len(got.Buckets) != 1 {
		t.Fatal(got.Buckets)
	}
	b := got.Buckets[0]
	if b.Label != "1900-01-01T00:09:21+00:09:21" || b.Since != "1900-01-01T00:00:00Z" || b.Until != "1900-01-01T01:00:00Z" {
		t.Fatal("local label or UTC boundaries lost precision", b)
	}
}

func TestActivityUndatedPairedCountersRejectMissingAndInvalidBuckets(t *testing.T) {
	f := newAPIFixture(t)
	ctx := t.Context()
	tx := historyWriterTx(t, f)
	defer tx.Rollback()
	bump := func(pull int64, add bool) error {
		return activityIndexBump(ctx, tx, f.project, "run", pull, add)
	}
	count := func(pull int64, want int64) {
		t.Helper()
		var got int64
		err := tx.QueryRowContext(ctx, "SELECT count FROM review_activity_undated WHERE project_id=? AND kind='run' AND pull_number=?", f.project, pull).Scan(&got)
		if want == 0 && errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil || got != want {
			t.Fatalf("scope %d count %d wanted %d (%v)", pull, got, want, err)
		}
	}
	for _, pull := range []int64{8, 9} {
		if err := bump(pull, true); err != nil {
			t.Fatal(err)
		}
	}
	count(0, 2)
	count(8, 1)
	count(9, 1)
	if err := bump(8, false); err != nil {
		t.Fatal(err)
	}
	count(0, 1)
	count(8, 0)
	count(9, 1)
	for _, fixture := range []struct {
		sql string
		add bool
	}{
		{"DELETE FROM review_activity_undated WHERE project_id=? AND kind='run' AND pull_number=9", false},
		{"UPDATE review_activity_undated SET count=1.5 WHERE project_id=? AND kind='run' AND pull_number=9", true},
		{"UPDATE review_activity_undated SET count=9223372036854775807 WHERE project_id=? AND kind='run' AND pull_number=9", true},
	} {
		historyMigrationExec(t, tx, "SAVEPOINT test_undated")
		historyMigrationExec(t, tx, fixture.sql, f.project)
		var failure *core.Error
		if err := bump(9, fixture.add); !errors.As(err, &failure) || failure.Code != "storage_unavailable" {
			t.Fatalf("inconsistent pair must reject: %v", err)
		}
		historyMigrationExec(t, tx, "ROLLBACK TO test_undated")
		historyMigrationExec(t, tx, "RELEASE test_undated")
		count(0, 1)
		count(9, 1)
	}
	if err := bump(9, false); err != nil {
		t.Fatal(err)
	}
	count(0, 0)
	count(9, 0)
}
