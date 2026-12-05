package retention

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviews"
	"modernc.org/sqlite"
)

func TestScheduledRetentionSnapshotFailureDiagnostics(t *testing.T) {
	const marker = "private-fixture-marker"
	name := "test_retention_wait_" + strings.ReplaceAll(core.NewID("fixture"), "-", "_")
	if err := sqlite.RegisterScalarFunction(name, 0, func(_ *sqlite.FunctionContext, _ []driver.Value) (driver.Value, error) {
		time.Sleep(2250 * time.Millisecond)
		return int64(0), nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, expr, class       string
		failRecord, failArchive bool
	}{
		{"storage", "RAISE(ABORT,'" + marker + "')", "storage", false, false},
		{"storage_and_report", "RAISE(ABORT,'" + marker + "')", "storage", true, false},
		{"storage_and_archive", "RAISE(ABORT,'" + marker + "')", "storage", false, true},
		{"deadline", name + "()", "deadline_or_busy", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lease := filepath.Join(dir, "phase.lock")
			if err := os.WriteFile(lease, nil, 0600); err != nil {
				t.Fatal(err)
			}
			db, err := core.Open(t.Context(), filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, ensure := range []func(context.Context, *core.Store) error{reviews.EnsureSchema, jobs.EnsureSchema} {
				if err = ensure(t.Context(), db); err != nil {
					t.Fatal(err)
				}
			}
			a, b, c := core.NewID("review_snapshot"), core.NewID("review_snapshot"), core.NewID("review_snapshot")
			old := stamp(time.Now().Add(-31 * 24 * time.Hour))
			now := stamp(time.Now())
			put := func(q string, args ...any) {
				t.Helper()
				if _, err := db.DB().ExecContext(t.Context(), q, args...); err != nil {
					t.Fatal(err)
				}
			}
			put("INSERT INTO projects(id,name,github_repository_id,repository) VALUES('p-ret','Fixture',1,'test/retention')")
			put("INSERT INTO review_snapshots VALUES('p-ret',?,1,1,'fixture',?,?,printf('%064d',1)),('p-ret',?,2,1,'fixture',?,?,printf('%064d',2)),('p-ret',?,3,1,'fixture',?,?,printf('%064d',3))", a, old, old, b, old, old, c, now, now)
			put("INSERT INTO review_workspace VALUES('p-ret',3,?)", c)
			put("INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at) VALUES('p-ret','review.observed',?,1,'fixture','{}',?)", a, old)
			if tc.failRecord {
				put(reviewexec.ReviewObservedEventIndexSQL)
			}
			put("CREATE TRIGGER test_snapshot_failure AFTER DELETE ON review_snapshots WHEN OLD.project_id='p-ret' AND OLD.revision=1 BEGIN SELECT " + tc.expr + "; END")
			put("INSERT INTO projects(id,name,github_repository_id,repository) VALUES('p-z','Healthy',2,'test/healthy')")
			healthyOld, healthyFloor, healthyCurrent := core.NewID("review_snapshot"), core.NewID("review_snapshot"), core.NewID("review_snapshot")
			put("INSERT INTO review_snapshots VALUES('p-z',?,1,1,'fixture',?,?,printf('%064d',1)),('p-z',?,2,1,'fixture',?,?,printf('%064d',2)),('p-z',?,3,1,'fixture',?,?,printf('%064d',3))", healthyOld, old, old, healthyFloor, old, old, healthyCurrent, now, now)
			put("INSERT INTO review_workspace VALUES('p-z',3,?)", healthyCurrent)
			put("CREATE TABLE IF NOT EXISTS review_selection_decision_history(sequence INTEGER PRIMARY KEY,last_seen_at TEXT NOT NULL)")
			put("INSERT INTO review_selection_decision_history(sequence,last_seen_at) VALUES(99,?)", old)
			if tc.failArchive {
				put("DROP TABLE job_progress_history")
			}
			const priorReport = `{"previous":true}`
			if tc.failRecord {
				put("INSERT INTO metadata(key,value) VALUES(?,?)", LastPassKey, priorReport)
				put("CREATE TRIGGER fail_pass_report BEFORE UPDATE ON metadata WHEN OLD.key='retention:last_pass' BEGIN SELECT RAISE(ABORT,'private-report-failure'); END")
			}
			cfg := Config{Interval: 10 * time.Millisecond, ReviewHistory: DefaultHistory, JobHistory: DefaultHistory, Receipts: DefaultHistory, Diagnostics: DefaultDiagnostics, PhaseLease: lease}
			ctx, cancel := context.WithCancel(t.Context())
			reports := make(chan Report, 1)
			failures := make(chan error, 1)
			done := Run(ctx, db, cfg, func(r Report) {
				if !tc.failRecord {
					cancel() // Do not allow another pass.
				}
				select {
				case reports <- r:
				default:
				}
			}, func(err error) {
				cancel()
				select {
				case failures <- err:
				default:
				}
			})
			defer func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("retention worker did not stop")
				}
			}()
			var report Report
			select {
			case report = <-reports:
			case <-time.After(9 * time.Second):
				t.Fatal("no scheduled report")
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("retention worker did not stop")
			}
			if report.Error != "review_history_failed" || report.HistoryFailurePhase != "snapshot_batch" || report.HistoryFailureClass != tc.class {
				t.Fatalf("unexpected report: %+v", report)
			}
			wantFailure := ""
			if tc.failRecord {
				wantFailure = "pass_record_failed"
			} else if tc.failArchive {
				wantFailure = "job_history_failed"
			}
			select {
			case err := <-failures:
				if err.Error() != wantFailure {
					t.Fatalf("unexpected failure: %v, wanted %q", err, wantFailure)
				}
			default:
				if wantFailure != "" {
					t.Fatalf("secondary phase failure %q was not reported", wantFailure)
				}
			}
			var count int
			for _, check := range []struct{ query, value string }{
				{"SELECT count(*) FROM review_snapshots WHERE snapshot_id=?", healthyOld},
				{"SELECT count(*) FROM review_selection_decision_history WHERE sequence=?", "99"},
			} {
				if err := db.DB().QueryRow(check.query, check.value).Scan(&count); err != nil || count != 0 {
					t.Fatalf("unrelated retention did not progress: %s, count=%d err=%v", check.query, count, err)
				}
			}
			var fence, raw string
			if err = db.DB().QueryRow("SELECT value FROM metadata WHERE key=?", core.ReviewHistoryFloorPrefix+"p-ret").Scan(&fence); err != nil || fence != "2" {
				t.Fatalf("floor=%q err=%v", fence, err)
			}
			if err = db.DB().QueryRow("SELECT value FROM metadata WHERE key=?", LastPassKey).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			expected, err := json.Marshal(report)
			var fields map[string]json.RawMessage
			if tc.failRecord {
				if raw != priorReport {
					t.Fatalf("failed report write changed existing report: %s", raw)
				}
			} else if err != nil || raw != string(expected) || json.Unmarshal([]byte(raw), &fields) != nil || !slices.Equal(slices.Sorted(maps.Keys(fields)), []string{"deleted", "dry_run", "error", "finished_at", "started_at"}) || strings.Contains(raw, marker) {
				t.Fatalf("durable report changed: %s", raw)
			}
			for _, q := range []string{"SELECT count(*) FROM review_snapshots WHERE snapshot_id=?", "SELECT count(*) FROM events WHERE resource_id=? AND event_type='review.observed'"} {
				var present int
				if err = db.DB().QueryRow(q, a).Scan(&present); err != nil || present != 1 {
					t.Fatalf("snapshot/event rollback not intact: %d, %v", present, err)
				}
			}
		})
	}
}

type historyDiagnosticTestError int

func (e historyDiagnosticTestError) Error() string { return "private diagnostic" }
func (e historyDiagnosticTestError) Code() int     { return int(e) }

func TestHistoryFailureDiagnosticsStayOutOfDurableReport(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "deadline"},
		{context.Canceled, "cancelled"},
		{core.Fail("overloaded", "private context", 503), "deadline_or_busy"},
		{core.Fail("storage_unavailable", "private context", 500), "storage"},
		{historyDiagnosticTestError(787), "constraint"},
		{historyDiagnosticTestError(5), "busy"},
		{historyDiagnosticTestError(9), "interrupted"},
		{errors.New("private context"), "other"},
	} {
		err := historyFailure("snapshot_batch", tc.err)
		var phase *historyPhaseError
		if !errors.As(err, &phase) || !errors.Is(err, tc.err) || strings.Contains(err.Error(), "private") ||
			historyErrorClass(err) != tc.want {
			t.Fatalf("classification mismatch for %s", tc.want)
		}
	}
	r := Report{Deleted: map[string]int64{}, Error: "review_history_failed", HistoryFailurePhase: "snapshot_batch", HistoryFailureClass: "deadline_or_busy"}
	raw, err := json.Marshal(r)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 5 ||
		string(fields["error"]) != "\"review_history_failed\"" {
		t.Fatal("durable retention report format changed")
	}
	if historyFailure("snapshot_batch", nil) != nil {
		t.Fatal("successful history phase reported a failure")
	}
}
