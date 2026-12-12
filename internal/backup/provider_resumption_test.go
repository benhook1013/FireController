package backup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
)

func resumptionFixture(t *testing.T) (*activationFixture, ProviderResumptionRequest, ActivationSummary) {
	t.Helper()
	f := activationTestFixture(t)
	activation, err := Activate(t.Context(), f.dir, f.request)
	if err != nil {
		t.Fatal(err)
	}
	return f, ProviderResumptionRequest{ExpectedInstanceID: activation.InstanceID, FencedPredecessorID: activation.SourceInstanceID, ProviderEffectsSettled: true, AbandonRetainedWork: true, Reason: "External effects independently settled", EvidenceReference: "operator-owned://synthetic-proof"}, activation
}

func TestProviderResumptionReconcilesAtomicallyAndExactReplayIsHistorical(t *testing.T) {
	f, in, activation := resumptionFixture(t)
	before := activationRows(t, f.dir)
	released, err := ResumeProviders(t.Context(), f.dir, in)
	if err != nil || released.InstanceID != activation.InstanceID || released.SourceInstanceID != activation.SourceInstanceID || released.BundleID != activation.BundleID || released.State != "coordination_active" || released.ProvidersHeld || released.ReleasedAt == "" || released.Counts.Attempts != 1 || released.Counts.PausedProjects != 1 {
		t.Fatal("provider release failed", released, err)
	}
	after := activationRows(t, f.dir)
	for _, table := range []string{"credentials", "grants", "receipts", "jobs", "job_history", "inbox_messages", "inbox_recipient_state", "review_hosted_allowance_queries"} {
		original, present := before[table]
		retained, stillPresent := after[table]
		if !present || !stillPresent || !reflect.DeepEqual(original, retained) {
			t.Fatal("release rewrote unrelated retained state", table)
		}
	}
	// Revocation and new pending work after release cannot be reversed by retry.
	s := activationOpen(t, f.dir)
	e, err := reviewexec.New(s, []reviewexec.Capability{{ID: "restore-cap", Provider: "coderabbit", Account: "fixture-account", Channels: []string{"hosted"}, Fingerprint: strings.Repeat("f", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("project_id", f.source.project)
	r.Header.Set("Authorization", "Bearer "+f.token)
	r.Header.Set("X-FC-Instance", s.InstanceID())
	r.Header.Set("X-FC-Worker", f.source.worker)
	scope, err := s.AdminScope(r)
	if err != nil {
		t.Fatal(err)
	}
	previous := int64(2)
	if _, err = e.Configure(t.Context(), scope, "post-release-config", reviewexec.Configuration{ExpectedRevision: &previous, CapabilityID: "restore-cap", Mode: "independent", Queue: []int64{2, 3}, Channels: []string{"hosted"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Enqueue(t.Context(), scope, "post-release-work", reviewexec.Request{ExpectedConfigurationRevision: 3, PullNumber: 3, Channel: "hosted", HeadSHA: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}
	activationExec(t, f.dir, `UPDATE credentials SET revoked=1 WHERE id=?`, activation.CredentialID)
	beforeReplay := activationRows(t, f.dir)
	replayed, err := ResumeProviders(t.Context(), f.dir, in)
	if err != nil || replayed != released || !reflect.DeepEqual(beforeReplay, activationRows(t, f.dir)) {
		t.Fatal("exact retry was not historical/read-only", replayed, err)
	}
	oldActivation, err := Activate(t.Context(), f.dir, f.request)
	if err != nil || oldActivation != activation || !oldActivation.ProvidersHeld {
		t.Fatal("activation retry changed its original held result", oldActivation, err)
	}
	status, err := ReadRecoveryStatus(t.Context(), s)
	if err != nil || status.ProvidersHeld || StartupGuard(t.Context(), s) != nil {
		t.Fatal("released coordination status was not retained", status, err)
	}
	changed := in
	changed.Reason += " changed"
	if _, err = ResumeProviders(t.Context(), f.dir, changed); err == nil || !reflect.DeepEqual(beforeReplay, activationRows(t, f.dir)) {
		t.Fatal("changed release request mutated history", err)
	}
}

func TestProviderResumptionRefusalsAndEscapedAuditRollback(t *testing.T) {
	f, heldRequest, _ := resumptionFixture(t)
	heldRows := activationRows(t, f.dir)
	for _, mode := range []string{"identity", "predecessor", "effects", "abandon", "empty", "control", "invalid-utf8", "too-long", "escaped-audit"} {
		t.Run(mode, func(t *testing.T) {
			dir := copyBackupFixtureTree(t, f.dir)
			in := heldRequest
			if !reflect.DeepEqual(heldRows, activationRows(t, dir)) {
				t.Fatal("copied fixture lost held state")
			}
			switch mode {
			case "identity":
				in.ExpectedInstanceID = core.NewID("instance")
			case "predecessor":
				in.FencedPredecessorID = core.NewID("instance")
			case "effects":
				in.ProviderEffectsSettled = false
			case "abandon":
				in.AbandonRetainedWork = false
			case "empty":
				in.Reason = " "
			case "control":
				in.EvidenceReference = "unsafe\nreference"
			case "invalid-utf8":
				in.Reason = string([]byte{255})
			case "too-long":
				in.Reason = strings.Repeat("x", 257)
			case "escaped-audit":
				in.Reason, in.EvidenceReference = strings.Repeat("<", 256), strings.Repeat("&", 256)
			}
			_, err := ResumeProviders(t.Context(), dir, in)
			if err == nil || !reflect.DeepEqual(heldRows, activationRows(t, dir)) {
				t.Fatal("refused release changed retained work/access/history", err)
			}
			if mode == "escaped-audit" {
				var failure *core.Error
				if !errors.As(err, &failure) || failure.Code != "restore_release_too_large" {
					t.Fatal("escaped audit did not roll back after reconciliation", err)
				}
			}
		})
	}
}

func TestProviderResumptionConcurrentExactRetryAndFutureActivation(t *testing.T) {
	f, in, _ := resumptionFixture(t)
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	activationExec(t, f.dir, `UPDATE metadata SET value=? WHERE key='restore:activated_at'`, future)
	var results [2]ProviderResumptionSummary
	var errs [2]error
	var group sync.WaitGroup
	for i := range 2 {
		group.Go(func() { results[i], errs[i] = ResumeProviders(t.Context(), f.dir, in) })
	}
	group.Wait()
	if errs[0] != nil || errs[1] != nil || results[0] != results[1] || results[0].ReleasedAt != future || results[0].Counts.Attempts != 1 {
		t.Fatal("concurrent exact retry/clock floor lost original release", results, errs)
	}
}

func TestProviderResumptionReleasedGenerationRestoresHeld(t *testing.T) {
	f, in, _ := resumptionFixture(t)
	if _, err := ResumeProviders(t.Context(), f.dir, in); err != nil {
		t.Fatal(err)
	}
	original := generationBody(t, f.dir)
	bundle, err := CreateFromDirectory(t.Context(), f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal("released source backup", err)
	}
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal("released provenance inspection", err)
	}
	dir := filepath.Join(t.TempDir(), "next-generation")
	restored, err := Restore(t.Context(), bundle.Path, dir)
	if err != nil {
		t.Fatal("released generation restore", err)
	}
	_, file := generationToken(t)
	active, err := Activate(t.Context(), dir, ActivationRequest{ExpectedInstanceID: restored.InstanceID, FencedPredecessorID: restored.SourceInstanceID, AdminTokenFile: file})
	if err != nil || !active.ProvidersHeld {
		t.Fatal("old release granted new generation provider access", active, err)
	}
	rows := generationRead(t, dir, `SELECT body_json FROM restore_history`)
	if len(rows) != 1 || rows[0][0] != original || generationBody(t, f.dir) != original {
		t.Fatal("released provenance was rewritten instead of archived")
	}
	var fields map[string]string
	if json.Unmarshal([]byte(generationBody(t, dir)), &fields) != nil || len(fields) != 9 || fields["restore:provider_release"] != "" {
		t.Fatal("new activation inherited predecessor release")
	}
}

func TestProviderResumptionRejectsCorruptAndOversizedMetadata(t *testing.T) {
	f, in, _ := resumptionFixture(t)
	if _, err := ResumeProviders(t.Context(), f.dir, in); err != nil {
		t.Fatal(err)
	}
	releasedRows := activationRows(t, f.dir)
	for _, mode := range []string{"unknown", "wrong-identity", "early-time", "oversized-key", "oversized-value"} {
		t.Run(mode, func(t *testing.T) {
			dir := copyBackupFixtureTree(t, f.dir)
			if !reflect.DeepEqual(releasedRows, activationRows(t, dir)) {
				t.Fatal("copied fixture lost released state")
			}
			if mode == "unknown" || mode == "oversized-key" || mode == "oversized-value" {
				key, value := "restore:extra", "extra"
				if mode == "oversized-key" {
					key += strings.Repeat("x", 129)
				}
				if mode == "oversized-value" {
					value = strings.Repeat("x", 4097)
				}
				activationExec(t, dir, `INSERT INTO metadata VALUES(?,?)`, key, value)
			} else {
				rows := generationRead(t, dir, `SELECT value FROM metadata WHERE key='restore:provider_release'`)
				var value providerRelease
				if json.Unmarshal([]byte(rows[0][0].(string)), &value) != nil {
					t.Fatal("fixture release")
				}
				switch mode {
				case "invalid-count":
					value.Counts.Attempts = -1
				case "missing-count":
				case "unknown-release":
				case "wrong-identity":
					value.Request.ExpectedInstanceID = core.NewID("instance")
				case "early-time":
					value.ReleasedAt = "2000-01-01T00:00:00Z"
				}
				body, _ := json.Marshal(value)
				if mode == "missing-count" {
					body = []byte(strings.Replace(string(body), `"attempts":1,`, "", 1))
				}
				if mode == "unknown-release" {
					body = append(body[:len(body)-1], []byte(`,"extra":false}`)...)
				}
				activationExec(t, dir, `UPDATE metadata SET value=? WHERE key='restore:provider_release'`, string(body))
			}
			before := activationRows(t, dir)
			if _, err := ResumeProviders(t.Context(), dir, in); err == nil || !reflect.DeepEqual(before, activationRows(t, dir)) {
				t.Fatal("corrupt release accepted or repaired", err)
			}
		})
	}
}

func TestProviderResumptionRetriesConnectionWhileDatabaseLocked(t *testing.T) {
	f, in, _ := resumptionFixture(t)
	before := activationRows(t, f.dir)
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Unlike an immediate WAL writer, an exclusive rollback-journal writer
	// blocks the schema read performed by the new connection's PRAGMAs.
	var mode string
	if err = conn.QueryRowContext(t.Context(), "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil || mode != "delete" {
		t.Fatal("select rollback-journal mode", mode, err)
	}
	if _, err = conn.ExecContext(t.Context(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(t.Context(), "ROLLBACK")

	type outcome struct {
		result ProviderResumptionSummary
		err    error
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	interrupted := make(chan outcome, 1)
	firstObserved := make(chan struct{}, 1)
	go func() {
		result, err := resumeProviders(ctx, f.dir, in, func() {
			cancel()
			select {
			case firstObserved <- struct{}{}:
			default:
			}
		}, nil)
		interrupted <- outcome{result, err}
	}()
	watchdog := time.NewTimer(3 * time.Second)
	defer watchdog.Stop()
	select {
	case <-firstObserved:
	case out := <-interrupted:
		select {
		case <-firstObserved:
			interrupted <- out
		default:
			t.Fatal("first acquisition finished without observing connection contention", out)
		}
	case <-watchdog.C:
		t.Fatal("first acquisition did not observe connection contention")
	}
	watchdog.Reset(3 * time.Second)
	select {
	case out := <-interrupted:
		var failure *core.Error
		if !errors.As(out.err, &failure) || failure.Code != "restore_reconciliation_interrupted" || out.result != (ProviderResumptionSummary{}) {
			t.Fatal("connection lock did not honor caller cancellation", out)
		}
	case <-watchdog.C:
		if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
			t.Fatal("release connection lock after watchdog", err)
		}
		select {
		case <-interrupted:
		case <-time.After(5 * time.Second):
			t.Fatal("interrupted call remained blocked after connection lock was released")
		}
		t.Fatal("interrupted call did not complete while the connection lock was held")
	}

	// Observe persisted state after unlocking without allowing a retry to
	// replay and mask an unexpected release by the interrupted call.
	if _, err = conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal("release lock after interrupted call", err)
	}
	if after := activationRows(t, f.dir); !reflect.DeepEqual(before, after) {
		t.Fatal("interrupted acquisition changed retained state before retry")
	}
	if _, err = conn.ExecContext(t.Context(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal("reacquire lock for independent retry", err)
	}
	retryCtx, cancelRetry := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancelRetry()
	done := make(chan outcome, 1)
	observed := make(chan struct{}, 1)
	go func() {
		result, err := resumeProviders(retryCtx, f.dir, in, func() {
			select {
			case observed <- struct{}{}:
			default:
			}
		}, nil)
		done <- outcome{result, err}
	}()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	select {
	case out := <-done:
		t.Fatal("release returned before transient connection lock cleared", out)
	case <-observed:
	case <-timeout.C:
		t.Fatal("connection setup did not observe the held lock")
	}
	if _, err = conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	var out outcome
	postUnlock := time.NewTimer(3 * time.Second)
	defer postUnlock.Stop()
	select {
	case out = <-done:
	case <-postUnlock.C:
		cancelRetry()
		t.Fatal("provider reconciliation did not finish after releasing the connection lock")
	}
	if out.err != nil || out.result.ReleasedAt == "" || out.result.Counts.Attempts != 1 || out.result.ProvidersHeld {
		t.Fatal("release did not reconcile after transient connection lock", out)
	}
	replay, err := ResumeProviders(t.Context(), f.dir, in)
	if err != nil || replay != out.result {
		t.Fatal("exact retry lost original release", replay, err)
	}
}

func TestProviderResumptionRollsBackDetachedBeginAfterBudget(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "private.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var started bool
	tx, err := acquireProviderResumptionTx(ctx, ctx, func(detached context.Context, options *sql.TxOptions) (*sql.Tx, error) {
		cancel()
		late, err := db.BeginTx(detached, options)
		started = err == nil
		return late, err
	}, nil)
	var failure *core.Error
	if !started || tx != nil || !errors.As(err, &failure) || failure.Code != "restore_reconciliation_interrupted" {
		t.Fatal("late detached transaction was not rejected", started, tx, err)
	}
	check, cancelCheck := context.WithTimeout(t.Context(), time.Second)
	defer cancelCheck()
	if err := db.PingContext(check); err != nil {
		t.Fatal("connection was not reusable after late transaction rollback", err)
	}
}

// The controlled driver proves order directly: availability of a real
// connection after return is not evidence that the rollback preceded return.
type providerRollbackDriver struct{ tx *providerBlockedRollback }
type providerRollbackConn struct{ tx *providerBlockedRollback }
type providerBlockedRollback struct {
	started chan struct{}
	finish  chan struct{}
}

func (d providerRollbackDriver) Open(string) (driver.Conn, error) {
	return providerRollbackConn{tx: d.tx}, nil
}
func (c providerRollbackConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected Prepare")
}
func (c providerRollbackConn) Close() error              { return nil }
func (c providerRollbackConn) Begin() (driver.Tx, error) { return c.tx, nil }
func (r *providerBlockedRollback) Commit() error         { return errors.New("unexpected Commit") }
func (r *providerBlockedRollback) Rollback() error {
	close(r.started)
	<-r.finish
	return nil
}

type providerRollbackConnector struct{ d providerRollbackDriver }

func (c providerRollbackConnector) Driver() driver.Driver { return c.d }
func (c providerRollbackConnector) Connect(context.Context) (driver.Conn, error) {
	return c.d.Open("")
}

func TestProviderResumptionDoesNotReturnBeforeLateRollbackFinishes(t *testing.T) {
	for _, tc := range []struct {
		name, code  string
		callerFirst bool
	}{
		{"caller_cancelled", "restore_reconciliation_interrupted", true},
		{"caller_cancelled_during_rollback", "backup_unavailable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tx := &providerBlockedRollback{started: make(chan struct{}), finish: make(chan struct{})}
				db := sql.OpenDB(providerRollbackConnector{d: providerRollbackDriver{tx: tx}})
				defer db.Close()
				release := sync.OnceFunc(func() { close(tx.finish) })
				defer release()
				caller, cancel := context.WithCancel(t.Context())
				defer cancel()
				acquire := &resumptionObservedDeadline{Context: caller}
				done := make(chan error, 1)
				go func() {
					result, err := acquireProviderResumptionTx(acquire, caller, func(detached context.Context, options *sql.TxOptions) (*sql.Tx, error) {
						if tc.callerFirst {
							cancel()
						} else {
							acquire.expired.Store(true)
						}
						return db.BeginTx(detached, options)
					}, nil)
					if result != nil {
						err = errors.New("late acquisition returned a transaction")
						release()
						_ = result.Rollback()
					}
					done <- err
				}()
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatal("acquisition returned while rollback was still blocked", err)
				default:
				}
				select {
				case <-tx.started:
				default:
					t.Fatal("late rollback never started")
				}
				if !tc.callerFirst {
					cancel()
				}
				release()
				synctest.Wait()
				select {
				case err := <-done:
					var failure *core.Error
					if !errors.As(err, &failure) || failure.Code != tc.code {
						t.Fatal("late acquisition lost the failure reason", err)
					}
				default:
					t.Fatal("acquisition did not return after rollback finished")
				}
			})
		})
	}
}

type resumptionObservedDeadline struct {
	context.Context
	expired atomic.Bool
}

func (c *resumptionObservedDeadline) Deadline() (time.Time, bool) {
	if c.expired.Load() {
		return time.Time{}, true
	}
	return c.Context.Deadline()
}

func TestProviderResumptionInternalAcquisitionDeadlineLeavesRetainedState(t *testing.T) {
	for _, tc := range []struct {
		name, journalMode, begin string
	}{
		{"connection", "delete", "BEGIN EXCLUSIVE"},
		{"transaction", "wal", "BEGIN IMMEDIATE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, in, _ := resumptionFixture(t)
			rowsBefore := activationRows(t, f.dir)
			caller := t.Context()
			db, err := sql.Open("sqlite", filepath.Join(f.dir, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(caller)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var journalMode string
			if err = conn.QueryRowContext(caller, "PRAGMA journal_mode="+tc.journalMode).Scan(&journalMode); err != nil || journalMode != tc.journalMode {
				t.Fatal("select journal mode", journalMode, err)
			}
			if _, err = conn.ExecContext(caller, tc.begin); err != nil {
				t.Fatal("acquire fixture lock", err)
			}
			defer conn.ExecContext(caller, "ROLLBACK")

			// Start without a ticking wall clock; force the internal budget
			// to expire only after SQLite actually refuses the expected attempt.
			var observed []string
			acquire := &resumptionObservedDeadline{Context: caller}
			expireAfter := func(phase string) func() {
				return func() {
					observed = append(observed, phase)
					acquire.expired.Store(true)
				}
			}
			budgetStarts := 0
			result, err := resumeProvidersWithAcquisitionContext(caller, f.dir, in,
				func(context.Context) (context.Context, context.CancelFunc) {
					budgetStarts++
					return acquire, func() {}
				},
				expireAfter("connection"), expireAfter("transaction"), nil)
			if budgetStarts != 1 {
				t.Fatalf("connection setup and BEGIN started %d acquisition budgets, want one", budgetStarts)
			}
			if !reflect.DeepEqual(observed, []string{tc.name}) || caller.Err() != nil {
				t.Fatal("expected only the selected internal acquisition to time out", observed, caller.Err())
			}
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "backup_unavailable" || failure.Status != 503 || result != (ProviderResumptionSummary{}) {
				t.Fatal("internal acquisition timeout misclassified", result, err)
			}
			if _, err = conn.ExecContext(caller, "ROLLBACK"); err != nil {
				t.Fatal("release fixture lock", err)
			}
			if !reflect.DeepEqual(rowsBefore, activationRows(t, f.dir)) {
				t.Fatal("failed acquisition changed retained state")
			}
			status, err := ReadRecoveryStatus(caller, activationOpen(t, f.dir))
			if err != nil || !status.ProvidersHeld {
				t.Fatal("failed acquisition released the provider hold", status, err)
			}
			result, err = ResumeProviders(caller, f.dir, in)
			if err != nil || result.ReleasedAt == "" || result.ProvidersHeld || result.Counts.Attempts != 1 {
				t.Fatal("same request did not reconcile after unlocking", result, err)
			}
		})
	}
}

func TestProviderResumptionHeldWriterHonorsCallerDeadline(t *testing.T) {
	f, in, _ := resumptionFixture(t)
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(`ROLLBACK`)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err = ResumeProviders(ctx, f.dir, in); err == nil || time.Since(started) > 300*time.Millisecond {
		t.Fatal("local lock ignored smaller caller deadline", err, time.Since(started))
	}
}

func TestProviderResumptionHeldWriterHonorsEarlyCancellation(t *testing.T) {
	f, in, _ := resumptionFixture(t)
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(`ROLLBACK`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := ResumeProviders(ctx, f.dir, in); done <- err }()
	timer := time.AfterFunc(10*time.Millisecond, cancel)
	defer timer.Stop()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled release succeeded")
		}
	case <-time.After(300 * time.Millisecond):
		t.Error("cancellation did not interrupt local lock wait")
		_, _ = db.Exec(`ROLLBACK`)
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("release did not stop after lock cleanup")
		}
	}
}

func TestProviderResumptionOrdinaryAndInactiveRemainUnchanged(t *testing.T) {
	f := activationTestFixture(t)
	for _, dir := range []string{f.dir, f.source.dir} {
		before := activationRows(t, dir)
		in := ProviderResumptionRequest{ExpectedInstanceID: f.request.ExpectedInstanceID, FencedPredecessorID: f.request.FencedPredecessorID, ProviderEffectsSettled: true, AbandonRetainedWork: true, Reason: "settled", EvidenceReference: "private-proof"}
		if dir == f.source.dir {
			in.ExpectedInstanceID = f.source.store.InstanceID()
			in.FencedPredecessorID = core.NewID("instance")
		}
		if _, err := ResumeProviders(t.Context(), dir, in); err == nil || !reflect.DeepEqual(before, activationRows(t, dir)) {
			t.Fatal("ordinary/inactive source changed", err)
		}
	}
}

func TestProviderResumptionReleasedGenerationDoesNotAdoptLegacySchedule(t *testing.T) {
	f, m := newManagedFixture(t, 1)
	managedRecoveryAttempt(t, m)
	past := time.Now().UTC().Add(-time.Hour)
	if err := m.update(t.Context(), func(r *managedRecord, _ *sql.Tx) error {
		r.SourceInstanceID = ""
		r.Status.LastAttempt.SourceInstanceID = ""
		r.Status.LastAttempt.StartedAt = managedStamp(past.Add(-time.Minute))
		r.Status.LastAttempt.FinishedAt = managedStamp(past)
		r.Status.NextAttemptAt = managedStamp(past)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, dir := managedActivatedCopy(t, f)
	status, err := ReadRecoveryStatus(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	in := ProviderResumptionRequest{ExpectedInstanceID: status.InstanceID, FencedPredecessorID: status.SourceInstanceID, ProviderEffectsSettled: true, AbandonRetainedWork: true, Reason: "settled", EvidenceReference: "private-proof"}
	if _, err = ResumeProviders(t.Context(), dir, in); err != nil {
		t.Fatal(err)
	}
	next := managedFreshDue(t, s, dir, m.config)
	before := next.next
	// Once this generation has explicitly selected its own schedule, restarts
	// preserve that due time even though its provider hold has been released.
	restarted, err := NewManager(s, dir, m.config)
	if err != nil || !restarted.next.Equal(before) {
		t.Fatal("same-generation schedule was lost", err)
	}
}

// Cancel at a selected real database/sql call inside the actual validation
// phase, after transaction acquisition. No timer or production hook is used.
type resumptionValidationCancellation struct {
	context.Context
	cancel  context.CancelFunc
	phase   string
	once    sync.Once
	reached atomic.Bool
}

func (c *resumptionValidationCancellation) Done() <-chan struct{} {
	if c.Context.Err() == nil {
		var pcs [48]uintptr
		n := runtime.Callers(2, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])
		selected, sqlCall, nestedValidation := false, false, false
		for {
			frame, more := frames.Next()
			selected = selected || frame.Function == "github.com/benhook1013/FireController/internal/backup."+c.phase || frame.Function == "github.com/benhook1013/FireController/internal/reviewexec."+c.phase
			sqlCall = sqlCall || strings.HasPrefix(frame.Function, "database/sql.")
			// readRecoveryStatus is also called by validateSchema. Select the
			// independent later call in ResumeProviders, not the earlier nested one.
			nestedValidation = nestedValidation || c.phase == "readRecoveryStatus" && frame.Function == "github.com/benhook1013/FireController/internal/backup.validateSchema"
			if !more {
				break
			}
		}
		if selected && sqlCall && !nestedValidation {
			c.once.Do(func() { c.reached.Store(true); c.cancel() })
		}
	}
	return c.Context.Done()
}

func TestProviderResumptionValidationCancellationIsRetryableAndUnchanged(t *testing.T) {
	for _, phase := range []string{"validateSchema", "activationIntegrity", "readRecoveryStatus"} {
		t.Run(phase, func(t *testing.T) {
			f, in, _ := resumptionFixture(t)
			rowsBefore := activationRows(t, f.dir)
			filesBefore := restoreTree(t, f.dir)
			base, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := &resumptionValidationCancellation{Context: base, cancel: cancel, phase: phase}
			result, err := ResumeProviders(ctx, f.dir, in)
			if !ctx.reached.Load() || !errors.Is(base.Err(), context.Canceled) {
				t.Fatal("selected SQL validation phase was not interrupted", phase)
			}
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "restore_reconciliation_interrupted" || failure.Status != 503 || result != (ProviderResumptionSummary{}) {
				t.Error("validation interruption lost retryable reconciliation result", result, err)
			}
			if !reflect.DeepEqual(rowsBefore, activationRows(t, f.dir)) || !reflect.DeepEqual(filesBefore, restoreTree(t, f.dir)) {
				t.Fatal("interrupted prevalidation changed durable rows or retained files")
			}
			status, err := ReadRecoveryStatus(t.Context(), activationOpen(t, f.dir))
			if err != nil || !status.ProvidersHeld {
				t.Fatal("interrupted prevalidation released provider hold", status, err)
			}
			retried, err := ResumeProviders(t.Context(), f.dir, in)
			if err != nil || retried.ProvidersHeld || retried.ReleasedAt == "" || retried.Counts.Attempts != 1 {
				t.Fatal("same request did not reconcile after validation cancellation", retried, err)
			}
		})
	}
}

func TestProviderResumptionInvalidSchemaRemainsInvalidAndUnchanged(t *testing.T) {
	f, in, _ := resumptionFixture(t)
	activationExec(t, f.dir, `PRAGMA user_version=99`)
	rowsBefore := activationRows(t, f.dir)
	filesBefore := restoreTree(t, f.dir)
	result, err := ResumeProviders(t.Context(), f.dir, in)
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "backup_invalid" || result != (ProviderResumptionSummary{}) {
		t.Fatal("actual incompatible schema was misclassified", result, err)
	}
	if !reflect.DeepEqual(rowsBefore, activationRows(t, f.dir)) || !reflect.DeepEqual(filesBefore, restoreTree(t, f.dir)) {
		t.Fatal("refused incompatible schema changed durable state")
	}
}

type resumptionPendingDeadline struct {
	context.Context
	at time.Time
}

func (c resumptionPendingDeadline) Deadline() (time.Time, bool) { return c.at, true }

func TestProviderResumptionCommitGuardHonorsDeadlineBeforeTimer(t *testing.T) {
	ctx := resumptionPendingDeadline{t.Context(), time.Now().Add(-time.Second)}
	if ctx.Err() != nil {
		t.Fatal("fixture must not report timer cancellation", ctx.Err())
	}
	guard := providerResumptionCommitGuard{ctx: ctx}
	if guard.authorize() == 0 || !errors.Is(guard.veto, context.DeadlineExceeded) {
		t.Fatal("commit decision did not reject expired budget", guard.veto)
	}
	guard = providerResumptionCommitGuard{ctx: resumptionPendingDeadline{t.Context(), time.Now().Add(time.Hour)}}
	if guard.authorize() != 0 || guard.veto != nil {
		t.Fatal("commit decision refused a live budget", guard.veto)
	}
}

// Simulate that Deadline has elapsed while the parent has not published Err.
type providerResumptionDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c providerResumptionDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func TestProviderResumptionElapsedDeadlineClassificationAndRetry(t *testing.T) {
	ctx := providerResumptionDeadlineContext{t.Context(), time.Now().Add(-time.Second)}
	var failure *core.Error
	if err := providerResumptionAcquisitionError(ctx, ctx, context.DeadlineExceeded); !errors.As(err, &failure) || failure.Code != "restore_reconciliation_interrupted" {
		t.Fatal("elapsed caller deadline lost interruption classification", err)
	}
	if err := providerResumptionAcquisitionError(ctx, t.Context(), context.DeadlineExceeded); !errors.As(err, &failure) || failure.Code != "backup_unavailable" {
		t.Fatal("internal acquisition deadline was misreported as caller interruption", err)
	}
	_, err := retryProviderResumptionLock(ctx, func(context.Context) (int, error) {
		t.Error("attempt invoked after the acquisition deadline")
		return 0, nil
	}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("retry ignored acquisition deadline", err)
	}
}
