package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func queuedCooldown(t *testing.T) (*attemptFixture, Attempt, HostedAllowanceInput, *time.Time) {
	t.Helper()
	f, a, in := cooldownObservationFixture(t)
	now := time.Now().UTC()
	f.e.schedulingNow = func() time.Time { return now }
	if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, 1, in); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.ScheduleHostedCooldown(t.Context(), attemptProject, a.ID, 1); err != nil {
		t.Fatal(err)
	}
	return f, a, in, &now
}

func TestCooldownSchemaRetainsDependentRows(t *testing.T) {
	f, a, in := cooldownObservationFixture(t)
	if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, 1, in); err != nil {
		t.Fatal(err)
	}
	// Retain real CLI preflight and final evidence beside the preparing
	// Hosted query/observation/reservation, exercising every dependent table.
	cli := f.start(t, attemptProject, f.enqueue(t, attemptProject, "migration-cli", "cli", 4, 1))
	anchor := attemptAnchor(attemptProject, 4)
	if err := f.e.RecordCLIAllowance(t.Context(), attemptProject, cli.ID, 1, CLIAllowanceObservation{Anchor: anchor, ObservedAt: stamp(), Remaining: 3, Limit: 5, FullCapacityInMS: 12000, RollingWindowMS: 3600000, ChangedFiles: 2}); err != nil {
		t.Fatal(err)
	}
	cli, err := f.e.Admit(t.Context(), attemptProject, cli.ID, 1, anchor, "")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("1", 64)
	capture := ReviewEvidenceInput{CaptureID: "review_capture_" + digest[:32], CaptureSHA256: digest, CaptureBytes: 1024, StartedAt: stamp(), FinishedAt: stamp(), ExpectedAnchor: anchor, Review: reviewprovider.ParsedReview{Outcome: "completed", Complete: true, ReportedFindings: 0, ReviewedFiles: []string{"changed.go"}}}
	if _, err := f.e.RecordReviewEvidence(t.Context(), attemptProject, cli.ID, capture); err != nil {
		t.Fatal(err)
	}

	tables := []string{"review_execution_attempts", "review_execution_reservations", "review_execution_transitions", "review_cli_preflight", "review_hosted_preflight", "review_hosted_allowance_queries", "review_execution_evidence", "review_hosted_observations", "review_operations", "receipts", "events"}
	before := map[string]string{}
	for _, table := range tables {
		before[table] = snapshotTable(t, f, table)
	}
	restorePreCooldownAttemptSchema(t, f)
	admissionSQL(t, f, `UPDATE metadata SET value='8' WHERE key='schema:review_execution'`)
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("retained migration", err)
	}
	assertRetryIndexesRestored(t, f)
	for _, table := range tables {
		if after := snapshotTable(t, f, table); after != before[table] {
			t.Fatalf("migration rewrote %s", table)
		}
	}
	if err := EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("idempotent migration", err)
	}
	if err := validateExecutionForeignKeysTest(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
}

func snapshotTable(t *testing.T, f *attemptFixture, table string) string {
	t.Helper()
	rows, err := f.store.DB().Query(`SELECT * FROM ` + table + ` ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	result := [][]any{}
	for rows.Next() {
		values := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		result = append(result, values)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(result)
	return string(b)
}
func validateExecutionForeignKeysTest(ctx context.Context, db *sql.DB) error {
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	return validateExecutionForeignKeys(ctx, c)
}

func TestCooldownWaitDueRestartAndOriginalHistory(t *testing.T) {
	f, a, in, now := queuedCooldown(t)
	scope := f.scope(t, attemptProject, f.writer, false)
	o := bindingOperation(t, f, scope, a.OperationID)
	if o.State != "queued" || o.AttemptID != "" || o.Wait == nil || o.Wait.BaselineAttemptID != a.ID || o.Wait.RetryNotBefore != in.Observation.RetryNotBefore.Format(time.RFC3339Nano) || o.Wait.Paused {
		t.Fatal("wait", o)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
		t.Fatal("cooldown retained capacity")
	}
	original := snapshotTable(t, f, "review_hosted_preflight") + snapshotTable(t, f, "review_hosted_allowance_queries") + snapshotTable(t, f, "review_hosted_observations")
	pending, err := f.e.pending(t.Context())
	if err != nil || len(pending) != 0 {
		t.Fatal("early scheduler", pending, err)
	}
	early, err := f.e.StartAttempt(t.Context(), attemptProject, o.ID)
	if err != nil || early.ID != "" {
		t.Fatal("early attempt", early, err)
	}
	cliAllowanceReopen(t, f)
	f.e.schedulingNow = func() time.Time { return *now }
	if err := f.e.RecoverInterrupted(t.Context()); err != nil {
		t.Fatal(err)
	}
	after := bindingOperation(t, f, scope, a.OperationID)
	if !reflect.DeepEqual(o, after) {
		t.Fatal("restart changed wait", after)
	}
	*now = in.Observation.RetryNotBefore
	pending, err = f.e.pending(t.Context())
	if err != nil || len(pending) != 1 {
		t.Fatal("due scheduler", pending, err)
	}
	next := f.start(t, attemptProject, Receipt{ID: o.ID})
	if next.ID == a.ID || next.OperationID != a.OperationID {
		t.Fatal("retry identity", next)
	}
	baseline, err := f.e.RetryBaseline(t.Context(), attemptProject, o.ID)
	if err != nil || baseline == nil || *baseline != in.Anchor {
		t.Fatal("baseline", baseline, err)
	}
	if records, err := f.e.ReadHostedObservations(t.Context(), attemptProject, a.ID); err != nil || len(records) != 1 {
		t.Fatal("old observations", records, err)
	}
	if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, 1, in); err != nil {
		t.Fatal("historical replay", err)
	}
	if original != snapshotTable(t, f, "review_hosted_preflight")+snapshotTable(t, f, "review_hosted_allowance_queries")+snapshotTable(t, f, "review_hosted_observations") {
		t.Fatal("retry rewrote prior source")
	}

	if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts WHERE operation_id=?`, o.ID) != 2 {
		t.Fatal("attempt history")
	}
}

func timerControl(t *testing.T, f *attemptFixture, id, action, key string) OperationControlReceipt {
	t.Helper()
	scope := f.scope(t, attemptProject, f.writer, false)
	o := bindingOperation(t, f, scope, id)
	raw, err := f.e.ControlOperation(t.Context(), scope, key, id, OperationControl{ExpectedRevision: o.Revision, Action: action})
	if err != nil {
		t.Fatal(action, err)
	}
	var receipt OperationControlReceipt
	if json.Unmarshal(raw, &receipt) != nil {
		t.Fatal("control receipt")
	}
	return receipt
}

func TestCooldownControlPauseResumeCancelAndProjectPause(t *testing.T) {
	for _, scenario := range []string{"operation pause", "project pause", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			f, a, in, now := queuedCooldown(t)
			scope := f.scope(t, attemptProject, f.writer, false)
			switch scenario {
			case "operation pause":
				timerControl(t, f, a.OperationID, "pause", "pause")
			case "project pause":
				f.configure(t, attemptProject, "test-capability", 1, true)
			case "cancel":
				timerControl(t, f, a.OperationID, "cancel", "cancel")
			}
			*now = in.Observation.RetryNotBefore.Add(time.Hour)
			pending, err := f.e.pending(t.Context())
			if err != nil || len(pending) != 0 {
				t.Fatal("paused/cancelled scheduled", pending, err)
			}
			got, err := f.e.StartAttempt(t.Context(), attemptProject, a.OperationID)
			if scenario == "cancel" {
				attemptCode(t, err, "review_conflict")
				o := bindingOperation(t, f, scope, a.OperationID)
				if o.State != "cancelled" || o.Wait != nil {
					t.Fatal("cancel projection", o)
				}
				return
			}
			if err != nil || got.ID != "" {
				t.Fatal("paused started", got, err)
			}
			if scenario == "project pause" {
				f.configure(t, attemptProject, "test-capability", 2, false)
			} else {
				timerControl(t, f, a.OperationID, "resume", "resume")
			}
			next := f.start(t, attemptProject, Receipt{ID: a.OperationID})
			if next.ID == a.ID {
				t.Fatal("resume reused attempt")
			}
			o := bindingOperation(t, f, scope, a.OperationID)
			if o.ConfigurationRevision != 1 || o.Wait != nil {
				t.Fatal("resume projection/provenance", o)
			}
			_, err = f.e.ControlOperation(t.Context(), scope, "too-late", o.ID, OperationControl{ExpectedRevision: o.Revision, Action: "cancel"})
			attemptCode(t, err, "review_operation_started")
		})
	}
}

func TestCooldownDueRechecksCurrentAuthority(t *testing.T) {
	for _, scenario := range []string{"revoked", "policy", "capability", "configuration", "closed allocation"} {
		t.Run(scenario, func(t *testing.T) {
			var f *attemptFixture
			var a Attempt
			var in HostedAllowanceInput
			if scenario == "closed allocation" {
				f = roundFixture(t)
				roundGrant(t, f, 2, "hosted", 0, 0, 3, "grant")
				a = f.start(t, attemptProject, f.enqueue(t, attemptProject, "bound-cooldown", "hosted", 2, 1))
				in = retainTimerCooldown(t, f, a, 3*time.Minute)
				if _, err := f.e.ScheduleHostedCooldown(t.Context(), attemptProject, a.ID, 1); err != nil {
					t.Fatal(err)
				}
				if configured, err := f.e.RoundAdmission(t.Context(), attemptProject, a.OperationID); err != nil || !configured {
					t.Fatal("cooldown request lost its original grant binding", configured, err)
				}
			} else {
				f, a, in, _ = queuedCooldown(t)
			}
			switch scenario {
			case "revoked":
				admissionSQL(t, f, `UPDATE credentials SET revoked=1 WHERE id='exec-writer-cred'`)
			case "policy":
				admissionPolicy(t, f, 1)
			case "capability":
				bindEngine(t, f, Capability{ID: "test-capability", Provider: "coderabbit", Account: "changed-account", Channels: []string{"cli", "hosted"}})
			case "configuration":
				f.configure(t, attemptProject, "other-account", 1, false)
			case "closed allocation":
				revision := int64(1)
				if _, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.admin, true), "close", 2, "hosted", RoundControlRequest{ExpectedRevision: &revision, Action: "close"}); err != nil {
					t.Fatal(err)
				}
			}
			f.e.schedulingNow = func() time.Time { return in.Observation.RetryNotBefore }
			next, err := f.e.StartAttempt(t.Context(), attemptProject, a.OperationID)
			if err != nil || next.ID != "" {
				t.Fatal("changed authority started", next, err)
			}
			var state, reason string
			if err := f.store.DB().QueryRow(`SELECT state,reason FROM review_operations WHERE id=?`, a.OperationID).Scan(&state, &reason); err != nil {
				t.Fatal(err)
			}
			if state != "held" || reason == "" {
				t.Fatal("missing explicit hold", state, reason)
			}
			if scenario == "closed allocation" && reason != "review_round_closed" {
				t.Fatal("closed bound allocation held for another reason", reason)
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts WHERE operation_id=?`, a.OperationID) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
				t.Fatal("authority refusal allocated retry")
			}
		})
	}
}

func TestCooldownWaitProgressAndWireOptIn(t *testing.T) {
	f, a, _, _ := queuedCooldown(t)
	progress, err := f.e.ReadRoundProgressStages(t.Context(), evidenceReadScope(t, f, attemptProject, f.reader), []int64{2})
	if err != nil || progress.Items[0].Channels[0].Wait == nil || progress.Items[0].Channels[1].Wait != nil {
		t.Fatal("current channel wait", progress, err)
	}
	for _, path := range []string{"/api/v1/projects/" + attemptProject + "/reviews/operations/" + a.OperationID, "/api/v1/projects/" + attemptProject + "/reviews/operations/" + a.OperationID + "/status", roundProgressPath(attemptProject) + "?pull_numbers=2&view=stages"} {
		for _, opt := range []bool{false, true} {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("Authorization", "Bearer "+f.reader)
			if opt {
				r.Header.Set(operationWaitHeader, "1")
			}
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r)
			if w.Code != 200 || strings.Contains(w.Body.String(), `"wait":`) != opt {
				t.Fatal("wire opt-in", path, opt, w.Code, w.Body.String())
			}
		}
	}
}

func TestOperationHTTPPreservesReservedFlagsWithoutExposingThem(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "reserved-operation-flags", "cli", 2, 1)
	admissionSQL(t, f, `UPDATE review_operations SET state='held',reason='synthetic_hold',allow_out_of_order=1,override_file_limit=1 WHERE id=?`, receipt.ID)
	before := snapshotTable(t, f, "review_operations")
	for _, version := range []string{"", "1", "2", "3", "4", "5", "unsupported"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(method+"/"+version, func(t *testing.T) {
				path := "/api/v1/projects/" + attemptProject + "/reviews/operations/" + receipt.ID
				body, token := "", f.reader
				if method == http.MethodPost {
					path = "/api/v1/projects/" + attemptProject + "/reviews/requests"
					body = encoded(Request{ExpectedConfigurationRevision: 1, PullNumber: 2, Channel: "cli", HeadSHA: attemptAnchor(attemptProject, 2).CandidateSHA})
					token = f.writer
				}
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+token)
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Idempotency-Key", "reserved-operation-flags")
				r.Header.Set("Prefer", "wait=1")
				r.Header.Set(operationWaitHeader, version)
				w := httptest.NewRecorder()
				f.handler.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatal(w.Code, w.Body.String())
				}
				if strings.Contains(w.Body.String(), `"allow_out_of_order"`) || strings.Contains(w.Body.String(), `"override_file_limit"`) {
					t.Fatal("reserved flags escaped without a negotiated contract", w.Body.String())
				}
				var legacy client.ReviewOperation
				decoder := json.NewDecoder(w.Body)
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&legacy); err != nil || legacy.ID != receipt.ID || legacy.State != "held" {
					t.Fatal("strict client rejected unnegotiated operation shape", legacy, err)
				}
			})
		}
	}
	o := cliWaitRead(t, f, receipt.ID)
	if !o.AllowOutOfOrder || !o.OverrideFileLimit || before != snapshotTable(t, f, "review_operations") {
		t.Fatal("HTTP projection mutated retained flags", o)
	}
}

func TestCooldownSnapshotRejectsCorruptWaitOwnership(t *testing.T) {
	for _, scenario := range []string{"valid queued", "valid current retry", "deadline", "baseline", "queued pointer", "reservation", "evidence", "terminal held time", "missing transition"} {
		t.Run(scenario, func(t *testing.T) {
			f, a, in, now := queuedCooldown(t)
			switch scenario {
			case "valid current retry":
				*now = in.Observation.RetryNotBefore
				f.start(t, attemptProject, Receipt{ID: a.OperationID})
			case "deadline":
				admissionSQL(t, f, `UPDATE review_operation_waits SET retry_not_before=?`, in.Observation.RetryNotBefore.Add(time.Hour).Format(time.RFC3339Nano))
			case "baseline":
				admissionSQL(t, f, `UPDATE review_operations SET attempt_id=? WHERE id=?`, a.ID, a.OperationID)
			case "queued pointer":
				admissionSQL(t, f, `UPDATE review_operations SET state='active' WHERE id=?`, a.OperationID)
			case "reservation":
				admissionSQL(t, f, `INSERT INTO review_execution_reservations(provider,repository_id,pull_number,action_class,account,attempt_id) VALUES('coderabbit',801,2,'hosted','test-account',?)`, a.ID)
			case "evidence":
				admissionSQL(t, f, `INSERT INTO review_execution_evidence(id,project_id,attempt_id,operation_id,body_json,fingerprint) VALUES('corrupt',?,?,?,'{}','corrupt')`, attemptProject, a.ID, a.OperationID)
			case "terminal held time":
				admissionSQL(t, f, `UPDATE review_execution_transitions SET created_at=? WHERE attempt_id=? AND revision=2`, in.Observation.RetryNotBefore.Format(time.RFC3339Nano), a.ID)
			case "missing transition":
				admissionSQL(t, f, `DELETE FROM review_execution_transitions WHERE attempt_id=? AND revision=2`, a.ID)
			}
			tx, err := f.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			err = ValidateOperationWaitsSnapshot(t.Context(), tx)
			if strings.HasPrefix(scenario, "valid") {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("corrupt wait accepted")
			} else if scenario == "missing transition" {
				attemptCode(t, err, "storage_unavailable")
			}
		})
	}
}

func TestHistoricalCooldownLookupPreservesCancellation(t *testing.T) {
	f, staleAttempt, _, _ := queuedCooldown(t)
	currentAttempt, err := readAttempt(context.Background(), f.store.DB(), attemptProject, staleAttempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := readOperationBase(context.Background(), f.store.DB(), attemptProject, staleAttempt.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := historicalCooldownOperation(ctx, f.store.DB(), operation, currentAttempt); !errors.Is(err, context.Canceled) {
		t.Fatal("historical cooldown lookup hid cancellation", err)
	}
}

func TestCooldownSnapshotFindsDetachedHistoryWithoutWaitOrPreflight(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		for _, current := range []bool{false, true} {
			t.Run(channel+map[bool]string{false: "/detached", true: "/legacy_current"}[current], func(t *testing.T) {
				var f *attemptFixture
				var a Attempt
				var err error
				if channel == "cli" {
					f, a, _, _ = cliWaitFixture(t)
				} else {
					var in HostedAllowanceInput
					f, a, in = cooldownObservationFixture(t)
					if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, a.Revision, in); err != nil {
						t.Fatal(err)
					}
				}
				reason, preflight := "allowance_exhausted", "review_cli_preflight"
				if channel == "hosted" {
					reason, preflight = "hosted_allowance_cooldown", "review_hosted_preflight"
				}
				if current {
					_, err = f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "held", reason, "")
				} else if channel == "cli" {
					_, err = f.e.ScheduleCLICooldown(t.Context(), attemptProject, a.ID, a.Revision)
				} else {
					_, err = f.e.ScheduleHostedCooldown(t.Context(), attemptProject, a.ID, a.Revision)
				}
				if err != nil {
					t.Fatal(err)
				}
				tx, err := f.store.DB().BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				for _, table := range []string{"review_operation_waits", preflight} {
					if _, err := tx.Exec("DELETE FROM " + table); err != nil {
						t.Fatal(err)
					}
				}
				err = ValidateOperationWaitsSnapshot(t.Context(), tx)
				if current && err != nil {
					t.Fatal("legacy current hold requires no detached wait", err)
				}
				if !current && !isWaitUnavailable(err) {
					t.Fatal("detached cooldown lost required evidence without snapshot refusal", err)
				}
			})
		}
	}
}

func TestScheduleHostedCooldownPreservesAllowanceReadErrors(t *testing.T) {
	for _, scenario := range []string{"absent", "malformed", "database", "available"} {
		t.Run(scenario, func(t *testing.T) {
			var f *attemptFixture
			var a Attempt
			var in HostedAllowanceInput
			if scenario == "available" {
				f, a, _, in = hostedAllowanceFixture(t)
				if err := f.e.RecordHostedAllowance(t.Context(), attemptProject, a.ID, a.Revision, in); err != nil {
					t.Fatal(err)
				}
			} else {
				f, a, in = cooldownObservationFixture(t)
				if scenario != "absent" {
					if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, a.Revision, in); err != nil {
						t.Fatal(err)
					}
				}
			}
			tables := []string{"review_operations", "review_execution_attempts", "review_execution_reservations", "review_execution_transitions", "review_operation_waits", "review_hosted_preflight", "events"}
			before := make(map[string]string)
			for _, table := range tables {
				before[table] = snapshotTable(t, f, table)
			}
			tx, err := f.store.DB().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if scenario == "malformed" {
				_, err = tx.ExecContext(t.Context(), `UPDATE review_hosted_preflight SET body_json='{}' WHERE attempt_id=?`, a.ID)
			} else if scenario == "database" {
				_, err = tx.ExecContext(t.Context(), `DROP TABLE review_hosted_preflight`)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := f.e.scheduleHostedCooldown(t.Context(), tx, attemptProject, a.ID, a.Revision)
			if got.ID != "" || err == nil {
				t.Fatal("invalid allowance scheduled a cooldown", got, err)
			}
			switch scenario {
			case "absent":
				if !errors.Is(err, errAllowanceObservationAbsent) {
					t.Error("missing observation classification changed", err)
				}
			case "malformed":
				if !isStoredUnavailable(err, storedHostedObservation) {
					t.Error("malformed observation classification changed", err)
				}
			case "database":
				if isWaitUnavailable(err) || !strings.Contains(err.Error(), "no such table: review_hosted_preflight") {
					t.Error("database failure became damaged waiting intent", err)
				}
			case "available":
				if !isWaitUnavailable(err) {
					t.Error("non-cooldown observation was not refused", err)
				}
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			for _, table := range tables {
				if snapshotTable(t, f, table) != before[table] {
					t.Errorf("failed cooldown changed %s", table)
				}
			}
		})
	}
}

// Restore the actual schema8 attempt cardinality only in a disposable fixture.
// Other migration regressions invoke this before replaying older migrations.
func restorePreCooldownAttemptSchema(t *testing.T, f *attemptFixture) {
	t.Helper()
	// Dropping waits removes its retry index. Rewind the entire independent
	// migration so startup also recreates its companion transition indexes.
	restorePreRetryIndexSchema(t, f)
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	statements := []string{`PRAGMA foreign_keys=OFF`, `DROP TABLE review_operation_waits`, `DROP INDEX review_attempts_operation`, `DROP INDEX review_attempts_live_operation`, `CREATE TABLE old_attempts(id TEXT PRIMARY KEY,operation_id TEXT NOT NULL UNIQUE REFERENCES review_operations(id),project_id TEXT NOT NULL REFERENCES projects(id),provider TEXT NOT NULL,account TEXT NOT NULL,state TEXT NOT NULL,revision INTEGER NOT NULL,anchor_json TEXT NOT NULL,intent TEXT NOT NULL,external_id TEXT NOT NULL)`, `INSERT INTO old_attempts SELECT * FROM review_execution_attempts`, `DROP TABLE review_execution_attempts`, `ALTER TABLE old_attempts RENAME TO review_execution_attempts`, `PRAGMA foreign_keys=ON`}
	for _, statement := range statements {
		if _, err := conn.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(statement, err)
		}
	}
}

func TestCooldownSchemaRejectsDanglingReferencesAndRollsBackFailures(t *testing.T) {
	for _, scenario := range []string{"dangling child", "version write failure"} {
		t.Run(scenario, func(t *testing.T) {
			f, a, in := cooldownObservationFixture(t)
			if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, 1, in); err != nil {
				t.Fatal(err)
			}
			restorePreCooldownAttemptSchema(t, f)
			admissionSQL(t, f, `UPDATE metadata SET value='8' WHERE key='schema:review_execution'`)
			if scenario == "dangling child" {
				conn, err := f.store.DB().Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				for _, statement := range []string{`PRAGMA foreign_keys=OFF`, `UPDATE review_hosted_preflight SET attempt_id='missing-retained-attempt'`, `PRAGMA foreign_keys=ON`} {
					if _, err := conn.ExecContext(t.Context(), statement); err != nil {
						t.Fatal(err)
					}
				}
				conn.Close()
			} else {
				admissionSQL(t, f, `CREATE TRIGGER fail_timer_version BEFORE UPDATE ON metadata WHEN NEW.key='schema:review_execution' AND NEW.value='9' BEGIN SELECT RAISE(ABORT,'injected migration failure'); END`)
			}
			before := snapshotTable(t, f, "review_execution_attempts") + snapshotTable(t, f, "review_execution_reservations") + snapshotTable(t, f, "review_execution_transitions") + snapshotTable(t, f, "review_hosted_preflight") + snapshotTable(t, f, "review_hosted_allowance_queries") + snapshotTable(t, f, "review_hosted_observations") + snapshotTable(t, f, "metadata")
			if err := EnsureSchema(t.Context(), f.store); err == nil {
				t.Fatal("invalid/injected migration committed")
			}
			after := snapshotTable(t, f, "review_execution_attempts") + snapshotTable(t, f, "review_execution_reservations") + snapshotTable(t, f, "review_execution_transitions") + snapshotTable(t, f, "review_hosted_preflight") + snapshotTable(t, f, "review_hosted_allowance_queries") + snapshotTable(t, f, "review_hosted_observations") + snapshotTable(t, f, "metadata")
			if before != after {
				t.Fatal("failed migration changed retained bytes")
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM sqlite_master WHERE name IN ('review_operation_waits','review_execution_attempts_next','review_attempts_operation','review_attempts_live_operation')`) != 0 {
				t.Fatal("failed migration left new schema")
			}
			var ddl string
			if err := f.store.DB().QueryRow(`SELECT sql FROM sqlite_master WHERE name='review_execution_attempts'`).Scan(&ddl); err != nil || !strings.Contains(ddl, "UNIQUE") {
				t.Fatal("failed migration lost old attempt uniqueness", ddl, err)
			}
			var enabled int
			if err := f.store.DB().QueryRow(`PRAGMA foreign_keys`).Scan(&enabled); err != nil || enabled != 1 {
				t.Fatal("foreign key enforcement changed", enabled, err)
			}
		})
	}
}

func retainTimerCooldown(t *testing.T, f *attemptFixture, a Attempt, minutes time.Duration) HostedAllowanceInput {
	t.Helper()
	anchor := attemptAnchor(attemptProject, 2)
	q, created, err := f.e.BeginHostedAllowanceQuery(t.Context(), attemptProject, a.ID, 1, anchor, reviewprovider.Author{ID: 12, Login: "poster", Kind: "User"}, reviewprovider.Author{ID: 30, Login: "coderabbitai[bot]", Kind: "Bot"})
	if err != nil || !created {
		t.Fatal("fresh query", err)
	}
	q, err = f.e.ConfirmHostedAllowanceQuery(t.Context(), attemptProject, a.ID, 1, hostedQueryComment(t, q))
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("c", 64)
	observed := stamp()
	start, _ := time.Parse(time.RFC3339Nano, q.EarliestPosting)
	in := HostedAllowanceInput{QueryID: q.ID, Anchor: anchor, ObservedAt: observed, ChangedFiles: 2, CaptureID: "review_capture_" + digest[:32], CaptureSHA256: digest, CaptureBytes: 1234, Observation: reviewprovider.HostedAllowanceObservation{State: "cooldown_observed", Reason: "provider_cooldown_observed", QueryCommentID: q.Comment.ID, ResponseCommentID: 92, QueryCreatedAt: q.Comment.CreatedAt, ResponseCreatedAt: q.Comment.CreatedAt.Add(time.Nanosecond), RetryNotBefore: q.Comment.CreatedAt.Add(time.Nanosecond).Add(minutes)}}
	if _, err := f.e.RecordHostedObservation(t.Context(), attemptProject, a.ID, HostedObservationInput{Kind: "allowance_query", CaptureID: in.CaptureID, CaptureSHA256: digest, CaptureBytes: in.CaptureBytes, StartedAt: start.Truncate(time.Second).Format(time.RFC3339Nano), FinishedAt: observed, ObservedAt: observed, ExpectedAnchor: anchor, Intent: q.Intent}); err != nil {
		t.Fatal(err)
	}
	if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, 1, in); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestCooldownMultipleWaitsPreserveOneRoundOccupancyAndReleaseReservations(t *testing.T) {
	f := roundFixture(t)
	roundGrant(t, f, 2, "hosted", 0, 0, 2, "grant")
	receipt := f.enqueue(t, attemptProject, "one-intent", "hosted", 2, 1)
	first := f.start(t, attemptProject, receipt)
	in := retainTimerCooldown(t, f, first, 3*time.Minute)
	if _, err := f.e.ScheduleHostedCooldown(t.Context(), attemptProject, first.ID, 1); err != nil {
		t.Fatal(err)
	}
	firstHistory := hostedAllowanceOnlyAttempt(t, f, first)
	now := in.Observation.RetryNotBefore
	f.e.schedulingNow = func() time.Time { return now }
	second := f.start(t, attemptProject, receipt)
	next := retainTimerCooldown(t, f, second, 6*time.Minute)
	if _, err := f.e.ScheduleHostedCooldown(t.Context(), attemptProject, second.ID, 1); err != nil {
		t.Fatal(err)
	}
	o := bindingOperation(t, f, f.scope(t, attemptProject, f.writer, false), receipt.ID)
	if o.Wait == nil || o.Wait.BaselineAttemptID != first.ID || o.Wait.RetryNotBefore != next.Observation.RetryNotBefore.Format(time.RFC3339Nano) {
		t.Fatal("repeated timer lost first comparison/latest deadline", o)
	}
	progress, err := f.e.ReadRoundProgressStages(t.Context(), evidenceReadScope(t, f, attemptProject, f.reader), []int64{2})
	if err != nil {
		t.Fatal(err)
	}
	c := progress.Items[0].Channels[0]
	if c.Pending != 1 || c.PendingExecution == nil || *c.PendingExecution != 1 || c.Used != 0 || c.Dry != 0 || c.Wait == nil {
		t.Fatal("cooldown changed round accounting", c)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_evidence`) != 0 {
		t.Fatal("timer reserved capacity/credited review")
	}
	if hostedAllowanceOnlyAttempt(t, f, first) != firstHistory {
		t.Fatal("second timer rewrote initial retained observation")
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := ValidateOperationWaitsSnapshot(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
	timerControl(t, f, receipt.ID, "cancel", "cancel")
	if c := readProgress(t, f, 2).Items[0].Channels[0]; c.Pending != 0 || c.Used != 0 {
		t.Fatal("cancel did not release pending round", c)
	}
}
func hostedAllowanceOnlyAttempt(t *testing.T, f *attemptFixture, a Attempt) string {
	t.Helper()
	var preflight, query string
	if err := f.store.DB().QueryRow(`SELECT body_json FROM review_hosted_preflight WHERE attempt_id=?`, a.ID).Scan(&preflight); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DB().QueryRow(`SELECT body_json FROM review_hosted_allowance_queries WHERE attempt_id=?`, a.ID).Scan(&query); err != nil {
		t.Fatal(err)
	}
	return preflight + query
}

func TestCooldownRecoveryPreservesOnlyProvenFuturePreparingWait(t *testing.T) {
	for _, scenario := range []string{"future", "elapsed", "unknown", "old held"} {
		t.Run(scenario, func(t *testing.T) {
			f, a, in := cooldownObservationFixture(t)
			if scenario != "unknown" {
				if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, 1, in); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "elapsed" {
				f.e.schedulingNow = func() time.Time { return in.Observation.RetryNotBefore }
			}
			if scenario == "old held" {
				if _, err := f.e.Advance(t.Context(), attemptProject, a.ID, 1, "held", "hosted_allowance_cooldown", ""); err != nil {
					t.Fatal(err)
				}
			}
			before := hostedAllowanceOnlyAttemptOptional(t, f, a)
			if err := f.e.RecoverInterrupted(t.Context()); err != nil {
				t.Fatal(err)
			}
			o := bindingOperation(t, f, f.scope(t, attemptProject, f.writer, false), a.OperationID)
			if scenario == "future" {
				if o.State != "queued" || o.AttemptID != "" || o.Wait == nil {
					t.Fatal("preparation crash lost known timer", o)
				}
			} else if scenario == "unknown" {
				// With no original replay driver, query+observation evidence remains
				// preparing and reserved until it can be reconciled, never cancelled.
				if o.Wait != nil || o.State != "preparing" || o.AttemptID != a.ID {
					t.Fatal("missing driver discarded replayable preparation", o)
				}
			} else if o.Wait != nil || o.State != "cancelled" && scenario != "old held" || scenario == "old held" && o.State != "held" {
				t.Fatal("unproven/elapsed/terminal work reopened", o)
			}
			if scenario == "elapsed" {
				recovered, err := readAttempt(t.Context(), f.store.DB(), attemptProject, a.ID)
				if err != nil || recovered.State != "cancelled" || recovered.Revision != a.Revision+1 || o.Reason != "supervisor_interrupted" {
					t.Fatal("interrupted unused preparation lost its cancellation history", recovered, o, err)
				}
			}
			reservations := 0
			if scenario == "unknown" {
				reservations = 1
			}
			if before != hostedAllowanceOnlyAttemptOptional(t, f, a) || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != reservations {
				t.Fatal("recovery changed retained query/source or reserved capacity")
			}
			if err := f.e.RecoverInterrupted(t.Context()); err != nil {
				t.Fatal("recovery replay", err)
			}
		})
	}
}
func hostedAllowanceOnlyAttemptOptional(t *testing.T, f *attemptFixture, a Attempt) string {
	t.Helper()
	var result string
	if err := f.store.DB().QueryRow(`SELECT coalesce((SELECT body_json FROM review_hosted_preflight WHERE attempt_id=?),'')||coalesce((SELECT body_json FROM review_hosted_allowance_queries WHERE attempt_id=?),'')`, a.ID, a.ID).Scan(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestCooldownRestoredProviderReleaseHoldsWaitAndRetainsHistory(t *testing.T) {
	f, a, in, _ := queuedCooldown(t)
	before := hostedAllowanceOnlyAttempt(t, f, a)
	restoredHeld(t, f)
	summary, err := restoredCall(t, f, time.Now())
	if err != nil || summary.QueuedOperations != 1 || summary.Attempts != 0 || summary.PausedProjects != 1 {
		t.Fatal("restore reconciliation", summary, err)
	}
	o := bindingOperation(t, f, f.scope(t, attemptProject, f.writer, false), a.OperationID)
	if o.State != "held" || o.Reason != "restore_reconciled" || o.Wait != nil || o.AttemptID != "" {
		t.Fatal("restore resumed pending intent", o)
	}
	f.e.schedulingNow = func() time.Time { return in.Observation.RetryNotBefore.Add(time.Hour) }
	pending, err := f.e.pending(t.Context())
	if err != nil || len(pending) != 0 {
		t.Fatal("restore scheduled wait", pending, err)
	}
	if before != hostedAllowanceOnlyAttempt(t, f, a) {
		t.Fatal("restore changed cooldown provenance")
	}
}

func TestCooldownRestoredProviderReleaseFreshAttemptAfterWaitAndControls(t *testing.T) {
	for _, scenario := range []string{"fresh preparing retry", "pause resume then prepare"} {
		t.Run(scenario, func(t *testing.T) {
			var f *attemptFixture
			var current Attempt
			var firstID string
			if scenario == "fresh preparing retry" {
				var in HostedAllowanceInput
				var now *time.Time
				f, current, in, now = queuedCooldown(t)
				firstID = current.ID
				*now = in.Observation.RetryNotBefore
				current = f.start(t, attemptProject, Receipt{ID: current.OperationID})
			} else {
				f = newAttemptFixture(t)
				f.configure(t, attemptProject, "test-capability", 0, false)
				receipt := f.enqueue(t, attemptProject, "pause-restore", "hosted", 2, 1)
				timerControl(t, f, receipt.ID, "pause", "pause")
				timerControl(t, f, receipt.ID, "resume", "resume")
				current = f.start(t, attemptProject, receipt)
			}
			restoredHeld(t, f)
			summary, err := restoredCall(t, f, time.Now())
			if err != nil || summary.Attempts != 1 || summary.QueuedOperations != 0 || summary.PausedProjects != 1 {
				t.Fatal("fresh revision reconciliation", summary, err)
			}
			o := bindingOperation(t, f, f.scope(t, attemptProject, f.writer, false), current.OperationID)
			if o.State != "cancelled" || o.Reason != "restore_reconciled" || o.AttemptID != current.ID || o.Wait != nil {
				t.Fatal("restored fresh attempt", o)
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
				t.Fatal("restored retry reservation retained")
			}
			if firstID != "" {
				var state string
				if err := f.store.DB().QueryRow(`SELECT state FROM review_execution_attempts WHERE id=?`, firstID).Scan(&state); err != nil || state != "held" {
					t.Fatal("old cooldown changed", state, err)
				}
			}
		})
	}
}

func TestCooldownControlCASReplayAndAtomicEventFailure(t *testing.T) {
	f, a, _, _ := queuedCooldown(t)
	scope := f.scope(t, attemptProject, f.writer, false)
	o := bindingOperation(t, f, scope, a.OperationID)
	input := OperationControl{ExpectedRevision: o.Revision, Action: "pause"}
	admissionSQL(t, f, `CREATE TRIGGER fail_wait_control BEFORE INSERT ON events WHEN NEW.event_type='review.operation_updated' BEGIN SELECT RAISE(ABORT,'injected control failure'); END`)
	before := snapshotTable(t, f, "review_operation_waits") + snapshotTable(t, f, "review_operations") + snapshotTable(t, f, "receipts")
	if _, err := f.e.ControlOperation(t.Context(), scope, "pause-key", o.ID, input); err == nil {
		t.Fatal("failed event accepted control")
	}
	if before != snapshotTable(t, f, "review_operation_waits")+snapshotTable(t, f, "review_operations")+snapshotTable(t, f, "receipts") {
		t.Fatal("failed control changed wait/request/receipt")
	}
	admissionSQL(t, f, `DROP TRIGGER fail_wait_control`)
	first, err := f.e.ControlOperation(t.Context(), scope, "pause-key", o.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	before = snapshotTable(t, f, "review_operation_waits") + snapshotTable(t, f, "review_operations") + snapshotTable(t, f, "receipts") + snapshotTable(t, f, "events")
	replay, err := f.e.ControlOperation(t.Context(), scope, "pause-key", o.ID, input)
	if err != nil || string(first) != string(replay) {
		t.Fatal("control replay", err)
	}
	if before != snapshotTable(t, f, "review_operation_waits")+snapshotTable(t, f, "review_operations")+snapshotTable(t, f, "receipts")+snapshotTable(t, f, "events") {
		t.Fatal("control replay repeated mutation")
	}
	_, err = f.e.ControlOperation(t.Context(), scope, "stale-control", o.ID, input)
	attemptCode(t, err, "review_conflict")
	input.Action = "cancel"
	_, err = f.e.ControlOperation(t.Context(), scope, "pause-key", o.ID, input)
	attemptCode(t, err, "idempotency_conflict")
}

func TestCooldownDetachedWorkspacesRetireWithoutTouchingCurrentAttempt(t *testing.T) {
	f, a, in, now := queuedCooldown(t)
	later := time.Now().Add(10 * time.Minute)
	disposable, err := f.e.WorkspaceDisposable(t.Context(), "test-capability", a.ID, later)
	if err != nil || !disposable {
		t.Fatal("detached cooldown leaked workspace", disposable, err)
	}
	disposable, err = f.e.WorkspaceDisposable(t.Context(), "test-capability", a.ID, time.Now())
	if err != nil || disposable {
		t.Fatal("cooldown workspace retired too early", disposable, err)
	}
	*now = in.Observation.RetryNotBefore
	next := f.start(t, attemptProject, Receipt{ID: a.OperationID})
	disposable, err = f.e.WorkspaceDisposable(t.Context(), "test-capability", a.ID, later)
	if err != nil || !disposable {
		t.Fatal("new attempt hid old terminal workspace", disposable, err)
	}
	disposable, err = f.e.WorkspaceDisposable(t.Context(), "test-capability", next.ID, later)
	if err != nil || disposable {
		t.Fatal("current preparation workspace disposable", disposable, err)
	}
	admissionSQL(t, f, `DELETE FROM review_operation_waits WHERE operation_id=?`, a.OperationID)
	disposable, err = f.e.WorkspaceDisposable(t.Context(), "test-capability", a.ID, later)
	if err != nil || disposable {
		t.Fatal("unowned detached workspace disposable", disposable, err)
	}
}

func TestCooldownDetachedAttemptPublicationRepairsLedgerOnlyHistory(t *testing.T) {
	f := attemptProjectionFixture(t, false)
	first := f.start(t, attemptProject, f.enqueue(t, attemptProject, "ledger-only-cooldown", "hosted", 2, 1))
	in := retainTimerCooldown(t, f, first, 3*time.Minute)
	first, err := f.e.ScheduleHostedCooldown(t.Context(), attemptProject, first.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotTable(t, f, "review_operations") + snapshotTable(t, f, "review_operation_waits") + snapshotTable(t, f, "review_execution_transitions") + hostedAllowanceOnlyAttempt(t, f, first)
	pull := projectionPull(2)
	receipt, err := f.e.PublishAttempt(t.Context(), attemptProject, first.ID, &pull)
	if err != nil {
		t.Fatal("initial detached publication", err)
	}
	_, projected := projectedAttempt(t, f, first)
	assertProjectedTimes(t, f, first, projected, true)
	if projected.Reason != "hosted_allowance_cooldown" || projected.SourceRunID != "" || projected.TriggerID != "" || projected.State != "held" {
		t.Fatal("publication invented provider action/credit", projected)
	}
	digest := projectionDigest(t, f, "")
	events := attemptCount(t, f.store, `SELECT count(*) FROM events`)
	replay, err := f.e.PublishAttempt(t.Context(), attemptProject, first.ID, nil)
	if err != nil || receipt != replay || digest != projectionDigest(t, f, "") || events != attemptCount(t, f.store, `SELECT count(*) FROM events`) {
		t.Fatal("detached publication replay", replay, err)
	}
	if before != snapshotTable(t, f, "review_operations")+snapshotTable(t, f, "review_operation_waits")+snapshotTable(t, f, "review_execution_transitions")+hostedAllowanceOnlyAttempt(t, f, first) {
		t.Fatal("publication changed waiting authorization/history")
	}
	f.e.schedulingNow = func() time.Time { return in.Observation.RetryNotBefore }
	next := f.start(t, attemptProject, Receipt{ID: first.OperationID})
	if _, err := f.e.PublishAttempt(t.Context(), attemptProject, first.ID, nil); err != nil {
		t.Fatal("later current attempt blocked history repair", err)
	}
	_, live := projectedAttempt(t, f, next)
	if live.State != "preparing" {
		t.Fatal("historical publication changed live projection", live)
	}
	admissionSQL(t, f, `DELETE FROM review_operation_waits WHERE operation_id=?`, first.OperationID)
	_, err = f.e.PublishAttempt(t.Context(), attemptProject, first.ID, nil)
	attemptCode(t, err, "observation_conflict")
	if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_evidence`) != 0 {
		t.Fatal("historical attempt projection created evidence")
	}
}

// restorePreSelectionExecutionSchema reconstructs the physical predecessor in
// an owned migration fixture, including pre-cooldown attempt cardinality and
// pre-repository hosted reservation cardinality.
func restorePreSelectionExecutionSchema(t *testing.T, f *attemptFixture) {
	t.Helper()
	restorePreCooldownAttemptSchema(t, f)
	admissionSQL(t, f, `CREATE TABLE old_reservations(provider TEXT NOT NULL,repository_id INTEGER NOT NULL,pull_number INTEGER NOT NULL,action_class TEXT NOT NULL,account TEXT NOT NULL,attempt_id TEXT NOT NULL UNIQUE REFERENCES review_execution_attempts(id),PRIMARY KEY(provider,repository_id,pull_number,action_class),UNIQUE(provider,account,action_class))`)
	admissionSQL(t, f, `INSERT INTO old_reservations SELECT provider,repository_id,pull_number,action_class,account,attempt_id FROM review_execution_reservations`)
	admissionSQL(t, f, `DROP TABLE review_execution_reservations`)
	admissionSQL(t, f, `ALTER TABLE old_reservations RENAME TO review_execution_reservations`)
	admissionSQL(t, f, `ALTER TABLE review_operations DROP COLUMN allow_out_of_order`)
	admissionSQL(t, f, `ALTER TABLE review_operations DROP COLUMN override_file_limit`)
	// Rebuilding the attempt table removed its derived-proof triggers, as on
	// deployed predecessors; the independent comparison repair restores them.
	admissionSQL(t, f, `UPDATE metadata SET value='1' WHERE key='schema:review_comparison'`)
}

func TestOperationWaitPreservesDependencyLookupErrors(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		t.Run(channel, func(t *testing.T) {
			var f *attemptFixture
			var a Attempt
			if channel == "cli" {
				f, a, _, _ = cliWaitFixture(t)
				if _, err := f.e.ScheduleCLICooldown(t.Context(), attemptProject, a.ID, a.Revision); err != nil {
					t.Fatal(err)
				}
			} else {
				f, a, _, _ = queuedCooldown(t)
			}
			o, err := readOperation(t.Context(), f.store.DB(), attemptProject, a.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			tables := []string{"review_operations", "review_execution_attempts", "review_operation_waits", "review_cli_preflight", "review_hosted_preflight", "events"}
			before := map[string]string{}
			for _, table := range tables {
				before[table] = snapshotTable(t, f, table)
			}
			matches := []string{"FROM review_execution_attempts", "FROM review_" + channel + "_preflight", "FROM projects"}
			if channel == "hosted" {
				matches = []string{"FROM review_execution_attempts", "FROM review_hosted_preflight", "FROM review_hosted_allowance_queries", "FROM review_hosted_observations"}
			}
			for _, match := range matches {
				for _, canceled := range []bool{false, true} {
					q := cliRetryFailureQuery{EvidenceQuery: f.store.DB(), match: match, cancel: canceled}
					wait, err := readOperationWait(t.Context(), q, o)
					if wait != nil || err == nil || isWaitUnavailable(err) || storedAllowanceUnavailable(err) || canceled && !errors.Is(err, context.Canceled) || !canceled && !strings.Contains(err.Error(), "missing_cli_retry_history") {
						t.Errorf("lookup reclassified: %s canceled=%t wait=%v err=%v", match, canceled, wait, err)
					}
				}
			}
			for _, table := range tables {
				if snapshotTable(t, f, table) != before[table] {
					t.Fatal("read changed retained state", table)
				}
			}
		})
	}
}

func TestOperationWaitRejectsMissingAndCorruptBaseline(t *testing.T) {
	for _, damage := range []string{"missing attempt", "invalid anchor", "missing allowance", "corrupt allowance"} {
		t.Run(damage, func(t *testing.T) {
			f, a, _, _ := queuedCooldown(t)
			o, err := readOperation(t.Context(), f.store.DB(), attemptProject, a.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "missing attempt":
				admissionSQL(t, f, `UPDATE review_execution_attempts SET project_id=? WHERE id=?`, otherAttemptProject, a.ID)
			case "invalid anchor":
				admissionSQL(t, f, `UPDATE review_execution_attempts SET anchor_json='{' WHERE id=?`, a.ID)
			case "missing allowance":
				admissionSQL(t, f, `DELETE FROM review_hosted_preflight WHERE attempt_id=?`, a.ID)
			case "corrupt allowance":
				admissionSQL(t, f, `UPDATE review_hosted_preflight SET body_json='{}' WHERE attempt_id=?`, a.ID)
			}
			if wait, err := readOperationWait(t.Context(), f.store.DB(), o); wait != nil || !isWaitUnavailable(err) {
				t.Fatal("retained dependency accepted", wait, err)
			}
		})
	}
}

func TestCooldownRecoveryRetainsAgedAttributedResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, attempt, input := cooldownObservationFixture(t)
		time.Sleep(2 * time.Minute)
		if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, attempt.ID, 1, input); err != nil {
			t.Fatal("original cooldown could not be retained after restart", err)
		}
		if err := f.e.RecoverInterrupted(t.Context()); err != nil {
			t.Fatal(err)
		}
		operation := bindingOperation(t, f, f.scope(t, attemptProject, f.writer, false), attempt.OperationID)
		if operation.State != "queued" || operation.AttemptID != "" || operation.Wait == nil || operation.Wait.RetryNotBefore != input.Observation.RetryNotBefore.Format(time.RFC3339Nano) {
			t.Fatal("recovery did not preserve the original future cooldown", operation)
		}
	})
}

func TestCooldownRecoveryPreservesEvidenceWhenOriginalDriverIsAbsent(t *testing.T) {
	f, attempt, _ := cooldownObservationFixture(t)
	skipped, err := f.e.reconcilePreparingDrivers(t.Context(), nil)
	if err != nil || !skipped[attempt.ID] {
		t.Fatal("missing recovery driver did not preserve preparation", err)
	}
	operation := bindingOperation(t, f, f.scope(t, attemptProject, f.writer, false), attempt.OperationID)
	if operation.State != "preparing" || operation.AttemptID != attempt.ID {
		t.Fatal("reconciliation changed the original preparation", operation)
	}
}

func TestHostedCooldownOffsetDeadlineRejected(t *testing.T) {
	f, a, in := cooldownObservationFixture(t)
	before := attemptState(t, f, a)
	in.Observation.RetryNotBefore = in.Observation.RetryNotBefore.In(time.FixedZone("offset", 3600))
	err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, 1, in)
	attemptCode(t, err, "validation_failed")
	if before != attemptState(t, f, a) || attemptCount(t, f.store, `SELECT count(*) FROM review_operation_waits`) != 0 {
		t.Fatal("invalid offset altered retained state")
	}
}

func TestHostedContinuationManualSelectionSupersessionScope(t *testing.T) {
	for _, target := range []struct {
		name     string
		expected *int64
	}{{"untargeted", nil}, {"explicit", new(int64)}} {
		t.Run(target.name, func(t *testing.T) {
			f := selectionFixture(t)
			const front, other int64 = 2, 4
			if target.expected != nil {
				*target.expected = front
			}
			receipt, _ := selectionEnqueue(t, f, "later-manual-selection", "hosted", target.expected)
			check := func(pull int64, want bool) {
				t.Helper()
				tx, err := f.store.DB().BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				c := &hostedContinuation{Project: attemptProject}
				got, err := hostedContinuationSuperseded(t.Context(), tx, c, pull)
				if err != nil || got != want {
					t.Fatalf("pull %d: superseded=%t, want %t, err=%v", pull, got, want, err)
				}
			}
			check(other, false)
			check(front, target.expected != nil)

			selectionNext(t, f, &refreshTestReader{})
			run := selectionRead(t, f, receipt.ID)
			if run.State != "selected" || run.OperationID == "" {
				t.Fatal("expected a real selected Hosted operation", run)
			}
			timerControl(t, f, run.OperationID, "cancel", "cancel-selected")
			// After cancellation, the same-pull request remains in the audit
			// log; no queued operation is needed to prove supersession.
			check(front, true)
			check(other, false)
		})
	}
}

func TestRetainedHostedSelectionKeepsExternalSettlementWait(t *testing.T) {
	run := Run{Channel: "hosted", State: "held", Reason: "external_hosted_pending"}
	if !continuationSelectionWait(run) {
		t.Fatal("a blocked external result must not strand the retained selection")
	}
	run.OperationID = "already-owned-native-operation"
	if continuationSelectionWait(run) {
		t.Fatal("an already-owned operation cannot be resumed as a read-only selection")
	}
}

func TestHostedContinuationSupersessionUsesAcceptedEventFloor(t *testing.T) {
	for _, kind := range []string{"native request", "explicit selection"} {
		t.Run(kind, func(t *testing.T) {
			f := selectionFixture(t)
			const front int64 = 2
			request := func(key string) string {
				t.Helper()
				if kind == "explicit selection" {
					expected := front
					receipt, _ := selectionEnqueue(t, f, key, "hosted", &expected)
					return receipt.ID
				}
				receipt := f.enqueue(t, attemptProject, key, "hosted", front, 1)
				timerControl(t, f, receipt.ID, "cancel", "cancel-"+key)
				return receipt.ID
			}
			prior := request("same-target-before")
			var accepted int64
			if err := f.store.DB().QueryRow(`SELECT sequence FROM events WHERE project_id=? AND resource_id=?
				AND event_type IN('review.requested','review.selection_requested')`, attemptProject, prior).Scan(&accepted); err != nil || accepted <= 0 {
				t.Fatalf("fixture did not identify the accepted event: %d %v", accepted, err)
			}
			check := func(floor int64, want bool) {
				t.Helper()
				tx, err := f.store.DB().BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				got, err := hostedContinuationSuperseded(t.Context(), tx, &hostedContinuation{Project: attemptProject, Event: floor}, front)
				if err != nil || got != want {
					t.Fatalf("event floor %d: superseded=%t, want %t, err=%v", floor, got, want, err)
				}
			}
			// At the exact acceptance boundary an explicit selection has
			// not created a separate, legitimately newer child request.
			check(accepted, false)
			if kind == "explicit selection" {
				selectionNext(t, f, &refreshTestReader{})
				run := selectionRead(t, f, prior)
				if run.State != "selected" || run.OperationID == "" {
					t.Fatal("expected a selected same-target operation", run)
				}
				timerControl(t, f, run.OperationID, "cancel", "cancel-before-floor")
			}
			var floor int64
			if err := f.store.DB().QueryRow("SELECT max(sequence) FROM events").Scan(&floor); err != nil || floor < accepted {
				t.Fatalf("missing archived cutoff: %d %v", floor, err)
			}
			check(floor, false)
			check(floor+1, false)
			request("same-target-after")
			check(floor, true)
		})
	}
}

func TestHostedCooldownCoexistsWithCurrentSourceRetry(t *testing.T) {
	f, original, in, now := queuedCooldown(t)
	*now = in.Observation.RetryNotBefore.Add(time.Second)
	f.e.attemptNow = func() time.Time { return *now }
	f.e.sourceReadGroups = map[string]string{"test-capability": strings.Repeat("a", 64)}
	next := f.start(t, attemptProject, Receipt{ID: original.OperationID})
	scheduled, err := f.e.ScheduleSourceRetry(t.Context(), attemptProject, next.ID, next.Revision, sourceFailure(*now))
	if err != nil || !scheduled {
		t.Fatal(scheduled, err)
	}
	o := bindingOperation(t, f, f.scope(t, attemptProject, f.writer, false), original.OperationID)
	if o.Wait == nil || o.Wait.BaselineAttemptID != original.ID || o.Wait.SourceRetry == nil || o.Wait.SourceRetry.AttemptID != next.ID {
		t.Fatal(o)
	}
}

func TestHostedCooldownRetainsNegativeEvidenceDuringPullPause(t *testing.T) {
	f, a, in := cooldownObservationFixture(t)
	scope := f.scope(t, attemptProject, f.writer, false)
	zero, paused := int64(0), true
	if _, err := f.e.ConfigurePullScheduling(t.Context(), scope, "pause-for-negative-evidence", in.Anchor.PullNumber, PullSchedulingRequest{ExpectedRevision: &zero, Paused: &paused}); err != nil {
		t.Fatal(err)
	}
	if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, a.Revision, in); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.ScheduleHostedCooldown(t.Context(), attemptProject, a.ID, a.Revision); err != nil {
		t.Fatal(err)
	}
	o := bindingOperation(t, f, scope, a.OperationID)
	if o.State != "queued" || o.Wait == nil || o.Wait.BaselineAttemptID != a.ID {
		t.Fatal(o)
	}
	f.e.schedulingNow = func() time.Time { return in.Observation.RetryNotBefore.Add(time.Second) }
	started, err := f.e.StartAttempt(t.Context(), attemptProject, a.OperationID)
	if started.ID != "" {
		t.Fatal(started, err)
	}
	attemptCode(t, err, "pull_scheduling_paused")
}

func TestHostedContinuationKeepsOrdinaryRoutedFindingWait(t *testing.T) {
	run := Run{Channel: "hosted", State: "held", Reason: "routed_findings_pending"}
	if !continuationSelectionWait(run) {
		t.Fatal("a pending route stranded an operation-free continuation")
	}
	run.OperationID = "already-owned"
	if continuationSelectionWait(run) {
		t.Fatal("an owned operation is not a read-only selection")
	}
	run = Run{Channel: "hosted", State: "held", Reason: "predecessor_unfinished"}
	if !continuationSelectionWait(run) {
		t.Fatal("an unfinished predecessor stranded a read-only continuation")
	}
}
