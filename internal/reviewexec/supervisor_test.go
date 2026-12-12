package reviewexec

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/fixturestore"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/server"
)

// Tests inspecting all small eligible sets use the production selection and
// expansion primitives; the supervisor itself stops at its first claimed work.
func (e *Engine) pending(ctx context.Context) ([]Operation, error) {
	candidates, err := e.pendingCandidates(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Operation, 0, len(candidates))
	for _, id := range candidates {
		op, eligible, err := e.pendingCandidate(ctx, id)
		if err != nil {
			if automaticProjectRefused(err) || e.skipUnavailableConfiguration(ctx, op, err) || e.skipUnavailableWait(ctx, op, err) {
				continue
			}
			return nil, err
		}
		if eligible {
			out = append(out, op)
		}
	}
	return out, nil
}

func TestSupervisorClaimsFirstCandidateBeforeReadingLaterDependency(t *testing.T) {
	f := templateSupervisorFixture(t)
	f.configure(t, otherAttemptProject, "other-account", 0, false)
	first := f.enqueue(t, attemptProject, "first-lazy-candidate", "cli", 2, 1)
	later := f.enqueue(t, otherAttemptProject, "later-corrupt-candidate", "cli", 2, 1)
	if _, err := f.store.DB().Exec(`UPDATE review_operations SET created_at=? WHERE id=?`, "2026-01-01T00:00:00Z", first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`UPDATE review_operations SET created_at=? WHERE id=?`, "2026-01-01T00:00:01Z", later.ID); err != nil {
		t.Fatal(err)
	}
	// A later record's real configuration read fails, while its lightweight
	// candidate identity remains selectable. It must not stop earlier work.
	if _, err := f.store.DB().Exec(`UPDATE review_execution_config SET body_json='{' WHERE project_id=?`, otherAttemptProject); err != nil {
		t.Fatal(err)
	}
	ids, err := f.e.pendingCandidates(t.Context())
	if err != nil || len(ids) != 2 || ids[0].operation != first.ID || ids[1].operation != later.ID {
		t.Fatal("fixture lost exact candidate order", ids, err)
	}
	driver := &controlledDriver{}
	drivers := map[string]Driver{"test-capability": driver, "other-account": driver}
	if err := f.e.processNext(t.Context(), drivers); err != nil {
		t.Fatal("later dependency blocked first eligible work", err)
	}
	if driver.prepares.Load() != 1 || driver.calls.Load() != 1 || supervisorOperationState(t, f, first.ID) != "completed" || supervisorOperationState(t, f, later.ID) != "queued" {
		t.Fatal("first work did not complete independently of later candidate")
	}
	if _, _, err := f.e.pendingCandidate(t.Context(), ids[1]); !automaticProjectRefused(err) {
		t.Fatal("later candidate lost its typed configuration guard", err)
	}
	if err := f.e.processNext(t.Context(), drivers); err != nil {
		t.Fatal("typed project-local dependency stopped independent work", err)
	}
	if driver.prepares.Load() != 1 || driver.calls.Load() != 1 || supervisorOperationState(t, f, later.ID) != "queued" || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts`) != 1 {
		t.Fatal("corrupt later candidate started work or changed prior outcome")
	}
}

func TestSupervisorPendingSkipsBusyBeforeLimitAndWakesAfterRelease(t *testing.T) {
	f := supervisorFixture(t)
	f.configure(t, otherAttemptProject, "other-account", 0, false)
	busy := f.start(t, attemptProject, f.enqueue(t, attemptProject, "reserved", "cli", 2, 1))
	seed := f.enqueue(t, attemptProject, "busy-seed", "cli", 4, 1)
	other := f.enqueue(t, otherAttemptProject, "other-account", "cli", 2, 1)
	hosted := f.enqueue(t, attemptProject, "other-channel", "hosted", 4, 1)
	// Exercise the selection bound independently of public admission's smaller
	// capacity, proving busy prefixes cannot hide later eligible work.
	for i := range 299 {
		if _, err := f.store.DB().Exec(`INSERT INTO review_operations (id,project_id,actor_id,worker_id,configuration_revision,pull_number,channel,head_sha,state,revision,reason,attempt_id,created_at,updated_at,capability_fingerprint,policy_revision) SELECT ?,project_id,actor_id,worker_id,configuration_revision,pull_number,channel,head_sha,state,revision,reason,attempt_id,created_at,updated_at,capability_fingerprint,policy_revision FROM review_operations WHERE id=?`, fmt.Sprintf("busy-%03d", i), seed.ID); err != nil {
			t.Fatal(err)
		}
	}
	before := attemptState(t, f, busy)
	operations, err := f.e.pending(context.Background())
	if err != nil || len(operations) != 2 {
		t.Fatalf("busy prefix hid eligible account/channel: count=%d err=%v", len(operations), err)
	}
	found := map[string]bool{}
	for _, o := range operations {
		found[o.ID] = true
	}
	if !found[other.ID] || !found[hosted.ID] || before != attemptState(t, f, busy) {
		t.Fatal("pending changed reservations or selected reserved work")
	}
	if _, err := f.e.Advance(context.Background(), attemptProject, busy.ID, busy.Revision, "cancelled", "synthetic_release", ""); err != nil {
		t.Fatal(err)
	}
	// The synthetic prefix deliberately exceeds native admission. Preserve the
	// SQL selection ceiling without eagerly expanding 256 unadmitted records.
	candidates, err := f.e.pendingCandidates(context.Background())
	if err != nil || len(candidates) != 256 {
		t.Fatalf("released reservation did not expose bounded queued candidates: %d %v", len(candidates), err)
	}
}

// Priority needs full applicability only when an earlier queued intent exists.
// The selected target still faces the ordinary claim/admission guards later.
func TestSupervisorPrioritySkipsAdmissionOnlyWhenNoEarlierQueuedIntent(t *testing.T) {
	for _, earlierQueued := range []bool{false, true} {
		t.Run(fmt.Sprint("earlier-", earlierQueued), func(t *testing.T) {
			f := supervisorFixture(t)
			if earlierQueued {
				f.enqueue(t, attemptProject, "earlier-priority", "cli", 2, 1)
			}
			selected := f.enqueue(t, attemptProject, "selected-priority", "cli", 4, 1)
			// A real current-admission dependency is unavailable. Priority's
			// empty-earlier fast path must not read it, but actual claim must.
			if _, err := f.store.DB().Exec(`DROP TABLE review_pull_scheduling`); err != nil {
				t.Fatal(err)
			}
			tx, err := f.store.DB().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			op, err := readOperation(t.Context(), tx, attemptProject, selected.ID)
			if err != nil {
				t.Fatal(err)
			}
			config, revision, err := readConfiguration(t.Context(), tx, attemptProject)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.e.hostedPriorityBinding(t.Context(), tx, op); err == nil {
				t.Fatal("fixture did not refuse full current-admission reads")
			}
			prior, err := f.e.earlierQueuedReviewIntent(t.Context(), tx, op, config, revision)
			if earlierQueued && err == nil || !earlierQueued && (err != nil || prior != nil) {
				t.Fatalf("priority did not restrict full admission to an existing earlier intent: earlier%t prior%v err%v", earlierQueued, prior, err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if _, err := f.e.StartAttempt(t.Context(), attemptProject, selected.ID); err == nil {
				t.Fatal("priority fast path bypassed actual target admission")
			}
			if supervisorOperationState(t, f, selected.ID) != "queued" || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts`) != 0 {
				t.Fatal("refused actual claim changed the operation or created an attempt")
			}
		})
	}
}

func TestSupervisorPendingCLIQuotaDeadlineLeavesUnknownCandidates(t *testing.T) {
	f := supervisorFixture(t)
	f.configure(t, otherAttemptProject, "other-account", 0, false)
	busy := f.start(t, attemptProject, f.enqueue(t, attemptProject, "occupied-account", "cli", 2, 1))
	cli := f.enqueue(t, attemptProject, "quota-unexamined-cli", "cli", 4, 1)
	other := f.enqueue(t, otherAttemptProject, "quota-independent-cli", "cli", 2, 1)
	hosted := f.enqueue(t, otherAttemptProject, "quota-independent-hosted", "hosted", 4, 1)

	// An expired scan-wide quota budget is no evidence that any account
	// is blocked. The write-side admission still refuses the busy account.
	check := func(budget time.Duration, wantBusyCandidate bool) {
		t.Helper()
		items, err := f.e.pendingSchedulingCandidatesWithQuotaBudget(t.Context(), false, budget)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, item := range items {
			found[item.operation] = true
		}
		if found[cli.ID] != wantBusyCandidate || !found[other.ID] || !found[hosted.ID] {
			t.Fatalf("busy candidate=%t (want %t), other CLI=%t, Hosted=%t", found[cli.ID], wantBusyCandidate, found[other.ID], found[hosted.ID])
		}
	}
	check(0, true)
	if _, err := f.e.StartAttempt(t.Context(), attemptProject, cli.ID); err == nil {
		t.Fatal("unknown scan quota bypassed final admission")
	} else {
		attemptCode(t, err, "review_busy")
	}
	if state := supervisorOperationState(t, f, cli.ID); state != "queued" {
		t.Fatalf("quota refusal changed CLI operation: %s", state)
	}
	check(time.Second, false)
	if _, err := f.e.Advance(t.Context(), attemptProject, busy.ID, busy.Revision, "cancelled", "synthetic_release", ""); err != nil {
		t.Fatal(err)
	}
	check(time.Second, true)
}

func TestSupervisorPendingUsesRetainedAccountAndStableTarget(t *testing.T) {
	f := supervisorFixture(t)
	f.start(t, attemptProject, f.enqueue(t, attemptProject, "reserved", "cli", 2, 1))
	f.enqueue(t, attemptProject, "original-account", "cli", 4, 1)
	previous := int64(1)
	if _, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "next-account-and-distinct-target", Configuration{ExpectedRevision: &previous, CapabilityID: "other-account", Mode: "independent", Queue: []int64{2, 4, 6}, Channels: []string{"cli", "hosted"}}); err != nil {
		t.Fatal(err)
	}
	free := f.enqueue(t, attemptProject, "free-target-other-account", "cli", 6, 2)
	hosted := f.enqueue(t, attemptProject, "independent-channel", "hosted", 2, 2)
	if _, err := f.store.DB().Exec(`UPDATE projects SET repository='renamed/repository' WHERE id=?`, attemptProject); err != nil {
		t.Fatal(err)
	}
	_, err := f.e.Enqueue(t.Context(), f.scope(t, attemptProject, f.writer, false), "reserved-target-other-account", Request{ExpectedConfigurationRevision: 2, PullNumber: 2, Channel: "cli", HeadSHA: strings.Repeat("a", 40)})
	attemptCode(t, err, "review_inflight")
	operations, err := f.e.pending(context.Background())
	if err != nil || len(operations) != 2 {
		t.Fatalf("retained account/target filtering failed: %d %v", len(operations), err)
	}
	for _, o := range operations {
		if o.ID != free.ID && o.ID != hosted.ID {
			t.Fatal("selected reserved original account or stable target after rename")
		}
	}
	// Removed capabilities still reach StartAttempt's normal hold handling;
	// absence of a binding is not proof that a current account is occupied.
	withoutCapabilities, err := New(f.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	operations, err = withoutCapabilities.pending(context.Background())
	if err != nil || len(operations) != 3 {
		t.Fatalf("unavailable capabilities were silently hidden: %d %v", len(operations), err)
	}
}

func TestSupervisorBusyQueueDoesNotEnterWriterAndCoordinationStaysUsable(t *testing.T) {
	f := supervisorFixture(t)
	if err := inbox.EnsureSchema(context.Background(), f.store); err != nil {
		t.Fatal(err)
	}
	inbox.Register(f.handler.(*http.ServeMux), f.store)
	for _, worker := range []string{"sender", "recipient"} {
		if _, err := f.store.DB().Exec(`INSERT INTO workers(project_id,id,name) VALUES(?,?,?)`, attemptProject, worker, worker); err != nil {
			t.Fatal(err)
		}
	}
	queue := []int64{2}
	for i := range 31 {
		queue = append(queue, int64(100+i))
	}
	previous := int64(1)
	if _, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "busy-distinct-targets", Configuration{ExpectedRevision: &previous, CapabilityID: "test-capability", Mode: "independent", Queue: queue, Channels: []string{"cli", "hosted"}}); err != nil {
		t.Fatal(err)
	}
	r := f.enqueue(t, attemptProject, "reserved", "cli", 2, 2)
	busy := f.start(t, attemptProject, r)
	if _, err := f.e.Admit(context.Background(), attemptProject, busy.ID, busy.Revision, attemptAnchor(attemptProject, 2), ""); err != nil {
		t.Fatal(err)
	}
	for i := range 31 {
		f.enqueue(t, attemptProject, fmt.Sprintf("busy-%02d", i), "cli", int64(100+i), 2)
	}
	otherQueue := []int64{}
	for i := range 8 {
		otherQueue = append(otherQueue, int64(200+i))
	}
	zero := int64(0)
	if _, err := f.e.Configure(t.Context(), f.scope(t, otherAttemptProject, f.admin, true), "other-busy-distinct-targets", Configuration{ExpectedRevision: &zero, CapabilityID: "test-capability", Mode: "independent", Queue: otherQueue, Channels: []string{"cli", "hosted"}}); err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		f.enqueue(t, otherAttemptProject, fmt.Sprintf("other-project-busy-%02d", i), "cli", int64(200+i), 1)
	}
	// Occupy the real writer admission slot. A read-only busy scan must finish
	// without waiting for it; a failed StartAttempt would still wait here.
	entered, release := make(chan struct{}), make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- f.store.BackgroundWrite(context.Background(), func(context.Context, *sql.Tx) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	driver := &controlledDriver{}
	go func() { done <- f.e.processNext(ctx, map[string]Driver{"test-capability": driver}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("reserved queue attempted writer admission")
		cancel()
		<-done
	}
	cancel()
	close(release)
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, 1)
	driver.prepare = func(ctx context.Context, _ Operation, _ Configuration, _ Attempt) (Preparation, error) {
		ready <- struct{}{}
		<-ctx.Done()
		return Preparation{}, ctx.Err()
	}
	stop := runSupervisor(t, f, driver)
	waitOperationState(t, f, r.ID, "uncertain")
	started := time.Now()
	for i := range 5 {
		proveOrdinaryCoordination(t, f, fmt.Sprintf("busy-job-%d", i), r.ID)
		request := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+attemptProject+"/messages", strings.NewReader(`{"recipient_worker_id":"recipient","body":"Synthetic busy-queue coordination"}`))
		request.Header.Set("Authorization", "Bearer "+f.writer)
		request.Header.Set("X-FC-Worker", "sender")
		request.Header.Set("Idempotency-Key", fmt.Sprintf("busy-message-%d", i))
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		if response.Code != http.StatusCreated {
			t.Fatalf("message write failed during busy scheduling: %d %s", response.Code, response.Body.String())
		}
	}
	t.Logf("five job/message write pairs with busy supervisor: %s", time.Since(started))
	if time.Since(started) > time.Second || driver.prepares.Load() != 0 || driver.calls.Load() != 0 {
		t.Fatal("busy queue delayed coordination or performed provider work")
	}
	if _, err := f.e.Advance(context.Background(), attemptProject, busy.ID, busy.Revision+2, "cancelled", "synthetic_release", ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not resume queued work after reservation release")
	}
	stop()
}

type controlledDriver struct {
	prepare  func(context.Context, Operation, Configuration, Attempt) (Preparation, error)
	dispatch func(context.Context, Operation, Attempt, func(context.Context, string) error) (Result, error)
	prepares atomic.Int32
	calls    atomic.Int32
}

func (d *controlledDriver) Prepare(ctx context.Context, o Operation, c Configuration, a Attempt) (Preparation, error) {
	d.prepares.Add(1)
	if d.prepare != nil {
		return d.prepare(ctx, o, c, a)
	}
	intent := ""
	if o.Channel == "hosted" {
		intent = "synthetic-intent-" + a.ID
	}
	return Preparation{Anchor: attemptAnchor(o.ProjectID, o.PullNumber), Intent: intent}, nil
}

func (d *controlledDriver) Dispatch(ctx context.Context, o Operation, a Attempt, trigger func(context.Context, string) error) (Result, error) {
	d.calls.Add(1)
	if d.dispatch != nil {
		return d.dispatch(ctx, o, a, trigger)
	}
	return Result{State: "completed", Reason: "synthetic_capture"}, nil
}

func supervisorFixture(t *testing.T) *attemptFixture {
	t.Helper()
	f := newAttemptFixture(t)
	phaseStarted := time.Now()
	if err := jobs.EnsureSchema(context.Background(), f.store); err != nil {
		t.Fatalf("fixture jobs schema after %s: %v", time.Since(phaseStarted), err)
	}
	t.Logf("fixture jobs schema completed in %s", time.Since(phaseStarted))
	return configureSupervisorFixture(t, f)
}

func templateSupervisorFixture(t *testing.T) *attemptFixture {
	t.Helper()
	httpFixture := newHTTPFixtureWithOpener(t, true, func(t *testing.T, dir string) *core.Store {
		return fixturestore.Open(t, dir, "reviewexec-supervisor", reviews.EnsureSchema, EnsureSchema, jobs.EnsureSchema)
	})
	return configureSupervisorFixture(t, attemptFixtureFromHTTP(t, httpFixture))
}

func configureSupervisorFixture(t *testing.T, f *attemptFixture) *attemptFixture {
	t.Helper()
	phaseStarted := time.Now()
	if err := reviews.EnsureSchema(context.Background(), f.store); err != nil {
		t.Fatalf("fixture reviews schema after %s: %v", time.Since(phaseStarted), err)
	}
	t.Logf("fixture reviews schema completed in %s", time.Since(phaseStarted))
	registerSupervisorHTTP(f)
	f.configure(t, attemptProject, "test-capability", 0, false)
	return f
}

func registerSupervisorHTTP(f *attemptFixture) {
	mux := http.NewServeMux()
	f.e.Register(mux)
	jobs.Register(mux, f.store)
	f.handler = mux
}

func waitSupervisor(t *testing.T, message string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out: " + message)
}

func runSupervisor(t *testing.T, f *attemptFixture, driver Driver) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done, err := f.e.Start(ctx, map[string]Driver{"test-capability": driver, "other-account": driver})
	if err != nil {
		cancel()
		t.Fatal("supervisor startup:", err)
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err, ok := <-done:
			if !ok || err != nil {
				t.Error("orderly supervisor shutdown:", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("cooperative supervisor did not shut down in finite time")
		}
	}
	t.Cleanup(stop)
	return stop
}

func supervisorOperationState(t *testing.T, f *attemptFixture, id string) string {
	t.Helper()
	var state string
	if err := f.store.DB().QueryRow(`SELECT state FROM review_operations WHERE id=?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func waitOperationState(t *testing.T, f *attemptFixture, id, state string) {
	t.Helper()
	waitSupervisor(t, "operation state "+state, func() bool { return supervisorOperationState(t, f, id) == state })
}

func supervisorRequest(t *testing.T, f *attemptFixture, key, channel string, number int) (Receipt, []byte) {
	t.Helper()
	data, _ := json.Marshal(Request{ExpectedConfigurationRevision: 1, PullNumber: int64(number), Channel: channel, HeadSHA: attemptAnchor(attemptProject, int64(number)).CandidateSHA})
	started := time.Now()
	response := f.request(http.MethodPost, "/api/v1/projects/"+attemptProject+"/reviews/requests", f.writer, key, string(data))
	if time.Since(started) > time.Second || response.Code != http.StatusAccepted {
		t.Fatalf("receipt waited for provider or failed: %d %s", response.Code, response.Body.String())
	}
	var receipt Receipt
	var fields map[string]any
	if json.Unmarshal(response.Body.Bytes(), &receipt) != nil || json.Unmarshal(response.Body.Bytes(), &fields) != nil || len(fields) != 3 {
		t.Fatal("receipt was not compact id/state/revision")
	}
	return receipt, append([]byte(nil), response.Body.Bytes()...)
}

func proveOrdinaryCoordination(t *testing.T, f *attemptFixture, key, operation string) {
	t.Helper()
	started := time.Now()
	created := f.request(http.MethodPost, "/api/v1/projects/"+attemptProject+"/jobs", f.writer, key, `{"title":"Synthetic coordination during provider wait","brief":"Private fixture","status":"active","worker_id":""}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("ordinary write blocked/failed: %d %s", created.Code, created.Body.String())
	}
	listed := f.request(http.MethodGet, "/api/v1/projects/"+attemptProject+"/jobs", f.reader, "", "")
	read := f.request(http.MethodGet, "/api/v1/projects/"+attemptProject+"/reviews/operations/"+operation, f.reader, "", "")
	if listed.Code != http.StatusOK || read.Code != http.StatusOK || time.Since(started) > time.Second {
		t.Fatal("ordinary authenticated read/write waited for provider")
	}
}

func TestSupervisorReceiptsAndCoordinationRemainFastDuringProviderWait(t *testing.T) {
	f := templateSupervisorFixture(t)
	prepareEntered, dispatchEntered := make(chan struct{}), make(chan struct{})
	releasePreparation, releaseDispatch := make(chan struct{}), make(chan struct{})
	driver := &controlledDriver{}
	driver.prepare = func(ctx context.Context, o Operation, _ Configuration, _ Attempt) (Preparation, error) {
		if o.PullNumber != 2 {
			<-ctx.Done()
			return Preparation{}, ctx.Err()
		}
		close(prepareEntered)
		select {
		case <-releasePreparation:
			return Preparation{Anchor: attemptAnchor(o.ProjectID, o.PullNumber)}, nil
		case <-ctx.Done():
			return Preparation{}, ctx.Err()
		}
	}
	driver.dispatch = func(ctx context.Context, _ Operation, _ Attempt, _ func(context.Context, string) error) (Result, error) {
		close(dispatchEntered)
		select {
		case <-releaseDispatch:
			return Result{State: "completed", Reason: "process_exit_zero"}, nil
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	stop := runSupervisor(t, f, driver)
	receipt, original := supervisorRequest(t, f, "fast-receipt", "cli", 2)
	select {
	case <-prepareEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("preparation did not begin")
	}
	proveOrdinaryCoordination(t, f, "write-during-preparation", receipt.ID)
	queuedDuringPrepare, _ := supervisorRequest(t, f, "new-during-preparation", "cli", 4)
	if supervisorOperationState(t, f, queuedDuringPrepare.ID) != "queued" {
		t.Fatal("new receipt waited for or bypassed occupied account during preparation")
	}
	_, replay := supervisorRequest(t, f, "fast-receipt", "cli", 2)
	if !bytes.Equal(original, replay) || driver.prepares.Load() != 1 {
		t.Fatal("receipt replay re-enqueued preparation")
	}
	close(releasePreparation)
	select {
	case <-dispatchEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatch did not begin")
	}
	proveOrdinaryCoordination(t, f, "write-during-dispatch", receipt.ID)
	// A second key for the already queued target must return its original
	// operation reference promptly rather than buy another future CLI round.
	started := time.Now()
	duplicate := f.request(http.MethodPost, "/api/v1/projects/"+attemptProject+"/reviews/requests", f.writer, "new-during-dispatch", `{"expected_configuration_revision":1,"pull_number":4,"channel":"cli","head_sha":"`+strings.Repeat("a", 40)+`"}`)
	if time.Since(started) > time.Second || duplicate.Code != http.StatusConflict || !strings.Contains(duplicate.Body.String(), "review_inflight") || !strings.Contains(duplicate.Body.String(), queuedDuringPrepare.ID) {
		t.Fatal("duplicate queued request was slow or lost original recovery reference", duplicate.Code, duplicate.Body.String())
	}
	if supervisorOperationState(t, f, queuedDuringPrepare.ID) != "queued" {
		t.Fatal("duplicate receipt changed the original queued request")
	}
	_, replay = supervisorRequest(t, f, "fast-receipt", "cli", 2)
	if !bytes.Equal(original, replay) || driver.calls.Load() != 1 {
		t.Fatal("replay dispatched a duplicate")
	}
	close(releaseDispatch)
	waitOperationState(t, f, receipt.ID, "completed")
	stop()
	for _, table := range []string{"review_workspace", "review_snapshots", "review_runs", "review_findings"} {
		if attemptCount(t, f.store, "SELECT count(*) FROM "+table) != 0 {
			t.Fatal("driver exit/state manufactured review credit")
		}
	}
}

func TestSupervisorLanesPerLoginSkipBusyAccountAndKeepChannelsIndependent(t *testing.T) {
	f := templateSupervisorFixture(t)
	f.configure(t, otherAttemptProject, "other-account", 0, false)
	entered := make(chan Operation, 8)
	releaseHosted := make(chan struct{})
	var active, peak atomic.Int32
	driver := &controlledDriver{dispatch: func(ctx context.Context, o Operation, _ Attempt, _ func(context.Context, string) error) (Result, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for n > peak.Load() {
			previous := peak.Load()
			if peak.CompareAndSwap(previous, n) {
				break
			}
		}
		entered <- o
		if o.Channel == "hosted" {
			select {
			case <-releaseHosted:
				return Result{State: "failed", Reason: "synthetic_no_post"}, nil
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
		}
		<-ctx.Done()
		return Result{}, ctx.Err()
	}}
	stop := runSupervisor(t, f, driver)
	f.enqueue(t, attemptProject, "slot-one", "cli", 2, 1)
	select {
	case o := <-entered:
		if o.Channel != "cli" || o.PullNumber != 2 {
			t.Fatal("wrong first dispatch")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first slot did not dispatch")
	}
	busy := f.enqueue(t, attemptProject, "same-account-busy", "cli", 4, 1)
	f.enqueue(t, attemptProject, "independent-hosted", "hosted", 2, 1)
	select {
	case o := <-entered:
		if o.Channel != "hosted" {
			t.Fatal("busy CLI account was not skipped")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("independent hosted channel was blocked")
	}
	// Each CLI login brings its own lane, so a free second account starts
	// while the first account and Hosted are both busy.
	third := f.enqueue(t, otherAttemptProject, "third-free-account", "cli", 2, 1)
	select {
	case o := <-entered:
		if o.ProjectID != otherAttemptProject {
			t.Fatal("supervisor failed to skip independently busy account")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a free login did not get its own lane")
	}
	if supervisorOperationState(t, f, busy.ID) != "queued" || supervisorOperationState(t, f, third.ID) == "queued" {
		t.Fatal("busy account left the queue or the free account did not start")
	}
	select {
	case <-entered:
		t.Fatal("more driver slots became active than logins and Hosted allow")
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseHosted)
	stop()
	if peak.Load() != 3 || active.Load() != 0 {
		t.Fatal("lane bound or cooperative cleanup failed", peak.Load())
	}
}

func TestSupervisorPreparationChangesAndFailuresNeverDispatch(t *testing.T) {
	for _, change := range []string{"configuration", "revocation", "preflight_error"} {
		t.Run(change, func(t *testing.T) {
			f := templateSupervisorFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			driver := &controlledDriver{prepare: func(ctx context.Context, o Operation, _ Configuration, _ Attempt) (Preparation, error) {
				close(entered)
				select {
				case <-ctx.Done():
					return Preparation{}, ctx.Err()
				case <-release:
				}
				if change == "preflight_error" {
					return Preparation{}, errors.New("private provider diagnostic")
				}
				return Preparation{Anchor: attemptAnchor(o.ProjectID, o.PullNumber)}, nil
			}}
			stop := runSupervisor(t, f, driver)
			r := f.enqueue(t, attemptProject, "prepare-"+change, "cli", 2, 1)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("preflight did not start")
			}
			if change == "configuration" {
				f.configure(t, attemptProject, "test-capability", 1, false)
			}
			if change == "revocation" {
				r := httptest.NewRequest(http.MethodDelete, "/api/v1/projects/"+attemptProject+"/credentials/exec-writer-cred", strings.NewReader(`{}`))
				r.Header.Set("Authorization", "Bearer "+f.admin)
				r.Header.Set("Idempotency-Key", "revoke-during-preflight")
				response := httptest.NewRecorder()
				server.New(f.store).ServeHTTP(response, r)
				if response.Code != http.StatusOK {
					t.Fatalf("credential revocation: %d %s", response.Code, response.Body.String())
				}
			}
			close(release)
			waitOperationState(t, f, r.ID, "held")
			stop()
			if driver.calls.Load() != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
				t.Fatal("preflight hold dispatched or retained reservation")
			}
			var reason string
			if err := f.store.DB().QueryRow(`SELECT reason FROM review_operations WHERE id=?`, r.ID).Scan(&reason); err != nil {
				t.Fatal(err)
			}
			if reason != "admission_changed" && reason != "preparation_failed" {
				t.Fatal("unsafe preflight reason", reason)
			}
		})
	}
}

func TestSupervisorHostedTriggerPersistsDuringDispatch(t *testing.T) {
	f := templateSupervisorFixture(t)
	callbackResults := make(chan []error, 1)
	release := make(chan struct{})
	driver := &controlledDriver{dispatch: func(ctx context.Context, _ Operation, _ Attempt, record func(context.Context, string) error) (Result, error) {
		callbackResults <- []error{record(ctx, "comment_123"), record(ctx, "comment_123"), record(ctx, "comment_456")}
		select {
		case <-release:
			return Result{State: "completed", Reason: "capture_retained", ExternalID: "comment_123"}, nil
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}}
	stop := runSupervisor(t, f, driver)
	r := f.enqueue(t, attemptProject, "hosted-trigger", "hosted", 2, 1)
	select {
	case results := <-callbackResults:
		if results[0] != nil || results[1] != nil {
			t.Fatal("valid/repeated trigger failed", results)
		}
		attemptCode(t, results[2], "review_conflict")
	case <-time.After(3 * time.Second):
		t.Fatal("hosted trigger callback did not run")
	}
	waitOperationState(t, f, r.ID, "active")
	var id, intent, external, anchor string
	var revision int
	if err := f.store.DB().QueryRow(`SELECT id,intent,external_id,anchor_json,revision FROM review_execution_attempts WHERE operation_id=?`, r.ID).Scan(&id, &intent, &external, &anchor, &revision); err != nil {
		t.Fatal(err)
	}
	if intent != "synthetic-intent-"+id || external != "comment_123" || revision != 3 || anchor == "null" {
		t.Fatal("immediate callback failed to retain trigger, anchor or intent")
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_transitions WHERE attempt_id=?`, id) != 3 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, id) != 1 {
		t.Fatal("repeated callback mutated journal or released active reservation")
	}
	proveOrdinaryCoordination(t, f, "coordination-while-trigger-waits", r.ID)
	close(release)
	waitOperationState(t, f, r.ID, "completed")
	stop()
}

func TestSupervisorDispatchErrorsAndInvalidResultsBecomeUncertain(t *testing.T) {
	for _, mode := range []string{"error", "invalid_state", "invalid_reason", "invalid_external_id", "changed_external_id"} {
		t.Run(mode, func(t *testing.T) {
			f := templateSupervisorFixture(t)
			driver := &controlledDriver{dispatch: func(ctx context.Context, _ Operation, _ Attempt, record func(context.Context, string) error) (Result, error) {
				switch mode {
				case "error":
					return Result{}, errors.New("private provider failure")
				case "invalid_state":
					return Result{State: "invented", Reason: "bad_result"}, nil
				case "invalid_reason":
					return Result{State: "completed", Reason: "bad reason"}, nil
				case "invalid_external_id":
					return Result{State: "completed", Reason: "retained", ExternalID: "bad/external"}, nil
				default:
					if err := record(ctx, "comment_123"); err != nil {
						return Result{}, err
					}
					return Result{State: "completed", Reason: "retained", ExternalID: "comment_456"}, nil
				}
			}}
			stop := runSupervisor(t, f, driver)
			channel := "cli"
			if mode == "invalid_external_id" || mode == "changed_external_id" {
				channel = "hosted"
			}
			r := f.enqueue(t, attemptProject, "uncertain-"+mode, channel, 2, 1)
			waitOperationState(t, f, r.ID, "uncertain")
			stop()
			if driver.calls.Load() != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 1 {
				t.Fatal("uncertain action retried or lost reservation")
			}
			// Starting another supervisor cannot redispatch a settled uncertain journal.
			stopAgain := runSupervisor(t, f, driver)
			time.Sleep(40 * time.Millisecond)
			stopAgain()
			if driver.calls.Load() != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts`) != 1 {
				t.Fatal("uncertainty caused replacement dispatch")
			}
		})
	}
}

func TestSupervisorCooperativeShutdownRetainsInterruptedDispatch(t *testing.T) {
	for _, phase := range []string{"prepare", "dispatch"} {
		t.Run(phase, func(t *testing.T) {
			f := supervisorFixture(t)
			entered := make(chan struct{})
			driver := &controlledDriver{}
			if phase == "prepare" {
				driver.prepare = func(ctx context.Context, _ Operation, _ Configuration, _ Attempt) (Preparation, error) {
					close(entered)
					<-ctx.Done()
					return Preparation{}, ctx.Err()
				}
			} else {
				driver.dispatch = func(ctx context.Context, _ Operation, _ Attempt, _ func(context.Context, string) error) (Result, error) {
					close(entered)
					<-ctx.Done()
					return Result{}, ctx.Err()
				}
			}
			stop := runSupervisor(t, f, driver)
			r := f.enqueue(t, attemptProject, "shutdown-"+phase, "cli", 2, 1)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("driver did not start")
			}
			started := time.Now()
			stop()
			if time.Since(started) > time.Second {
				t.Fatal("cooperative shutdown was not prompt")
			}
			state, reservations := "uncertain", 1
			if phase == "prepare" {
				state, reservations = "cancelled", 0
			}
			if supervisorOperationState(t, f, r.ID) != state || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != reservations {
				t.Fatal("shutdown lost dispatch ambiguity or retained undispatched work")
			}
		})
	}
}

func TestSupervisorRejectsInvalidDriverMapsAndDuplicateOwner(t *testing.T) {
	f := templateSupervisorFixture(t)
	driver := &controlledDriver{}
	var nilDriver *controlledDriver
	for _, drivers := range []map[string]Driver{nil, {"test-capability": driver}, {"test-capability": driver, "other-account": nil}, {"test-capability": driver, "other-account": nilDriver}, {"test-capability": driver, "other-account": driver, "unknown": driver}} {
		done, err := f.e.Start(context.Background(), drivers)
		attemptCode(t, err, "validation_failed")
		if done != nil {
			t.Fatal("invalid bindings returned a worker completion channel")
		}
		if f.e.running.Load() {
			t.Fatal("rejected supervisor retained ownership")
		}
	}
	stop := runSupervisor(t, f, driver)
	done, err := f.e.Start(context.Background(), map[string]Driver{"test-capability": driver, "other-account": driver})
	attemptCode(t, err, "review_conflict")
	if done != nil {
		t.Fatal("duplicate supervisor returned a worker completion channel")
	}
	stop()
}

func requireSupervisorCompletion(t *testing.T, f *attemptFixture, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	select {
	case err, ok := <-done:
		if !ok || err != nil {
			t.Fatal("missing or unsuccessful terminal result", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor shutdown did not complete")
	}
	select {
	case _, ok := <-done:
		if ok {
			t.Fatal("supervisor emitted more than one terminal result")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not close its completion channel")
	}
	if f.e.running.Load() {
		t.Fatal("terminal result was visible before ownership was released")
	}
}

func TestSupervisorStartCommitsRecoveryBeforeReturning(t *testing.T) {
	for _, state := range []string{"preparing", "posting", "active"} {
		t.Run(state, func(t *testing.T) {
			f := supervisorFixture(t)
			channel := "cli"
			if state == "posting" {
				channel = "hosted"
			}
			r := f.enqueue(t, attemptProject, "interrupted-before-start", channel, 2, 1)
			a := f.start(t, attemptProject, r)
			if state != "preparing" {
				intent := ""
				if channel == "hosted" {
					intent = "retained-startup-intent"
				}
				var err error
				a, err = f.e.Admit(context.Background(), attemptProject, a.ID, a.Revision, attemptAnchor(attemptProject, 2), intent)
				if err != nil {
					t.Fatal(err)
				}
			}
			beforeTransitions := attemptCount(t, f.store, `SELECT count(*) FROM review_execution_transitions WHERE attempt_id=?`, a.ID)
			driver := &controlledDriver{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done, err := f.e.Start(ctx, map[string]Driver{"test-capability": driver, "other-account": driver})
			if err != nil {
				t.Fatal(err)
			}
			// No readiness poll: the durable state must already be committed when
			// Start returns, before an HTTP listener would accept a new request.
			want, reservations := "uncertain", 1
			if state == "preparing" {
				want, reservations = "cancelled", 0
			}
			if supervisorOperationState(t, f, r.ID) != want || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, a.ID) != reservations || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_transitions WHERE attempt_id=?`, a.ID) != beforeTransitions+1 || driver.prepares.Load() != 0 || driver.calls.Load() != 0 {
				t.Fatal("Start returned before recovery or dispatched interrupted work")
			}
			requireSupervisorCompletion(t, f, cancel, done)
		})
	}
}

func TestSupervisorStartRecoveryFailureHasNoWorkersAndAllowsRetry(t *testing.T) {
	f := supervisorFixture(t)
	r := f.enqueue(t, attemptProject, "startup-recovery-fault", "cli", 2, 1)
	a := f.start(t, attemptProject, r)
	before := attemptState(t, f, a)
	if _, err := f.store.DB().Exec(`CREATE TRIGGER reject_startup_recovery BEFORE UPDATE ON review_operations BEGIN SELECT RAISE(ABORT,'synthetic startup recovery fault'); END`); err != nil {
		t.Fatal(err)
	}
	driver := &controlledDriver{}
	drivers := map[string]Driver{"test-capability": driver, "other-account": driver}
	done, err := f.e.Start(context.Background(), drivers)
	if err == nil || done != nil || f.e.running.Load() || attemptState(t, f, a) != before || driver.prepares.Load() != 0 || driver.calls.Load() != 0 {
		t.Fatal("failed synchronous recovery leaked ownership/workers or partial state", err)
	}
	if _, err := f.store.DB().Exec(`DROP TRIGGER reject_startup_recovery`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, err = f.e.Start(ctx, drivers)
	if err != nil || supervisorOperationState(t, f, r.ID) != "cancelled" {
		t.Fatal("valid startup could not retry recovery", err)
	}
	requireSupervisorCompletion(t, f, cancel, done)
}

func TestSupervisorStartWaitsForRecoveryTransaction(t *testing.T) {
	f := supervisorFixture(t)
	r := f.enqueue(t, attemptProject, "recovery-behind-owned-write", "cli", 2, 1)
	f.start(t, attemptProject, r)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseWrite := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseWrite)
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- f.store.BackgroundWrite(context.Background(), func(ctx context.Context, _ *sql.Tx) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("owned startup fixture writer did not enter")
	}
	type startup struct {
		done <-chan error
		err  error
	}
	started := make(chan startup, 1)
	driver := &controlledDriver{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		done, err := f.e.Start(ctx, map[string]Driver{"test-capability": driver, "other-account": driver})
		started <- startup{done, err}
	}()
	select {
	case result := <-started:
		t.Fatal("startup returned before its recovery transaction could run", result.err)
	case <-time.After(80 * time.Millisecond):
	}
	releaseWrite()
	select {
	case err := <-writerDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("owned writer did not release")
	}
	var result startup
	select {
	case result = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("startup did not complete after writer release")
	}
	if result.err != nil || result.done == nil || supervisorOperationState(t, f, r.ID) != "cancelled" || driver.prepares.Load() != 0 || driver.calls.Load() != 0 {
		t.Fatal("startup did not commit recovery before success", result.err)
	}
	requireSupervisorCompletion(t, f, cancel, result.done)
}

func TestSupervisorConcurrentStartOwnsOnePoolAndCopiesBindings(t *testing.T) {
	f := supervisorFixture(t)
	driver := &controlledDriver{}
	drivers := map[string]Driver{"test-capability": driver, "other-account": driver}
	if done, err := f.e.Start(nil, drivers); done != nil || err == nil || f.e.running.Load() {
		t.Fatal("nil context admitted a supervisor")
	}
	interrupted, interrupt := context.WithCancel(context.Background())
	interrupt()
	if done, err := f.e.Start(interrupted, drivers); done != nil || err == nil || f.e.running.Load() {
		t.Fatal("cancelled startup retained ownership or returned workers")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type startup struct {
		done <-chan error
		err  error
	}
	results := make(chan startup, 8)
	start := make(chan struct{})
	var callers sync.WaitGroup
	for range 8 {
		callers.Go(func() { <-start; done, err := f.e.Start(ctx, drivers); results <- startup{done, err} })
	}
	close(start)
	callers.Wait()
	var winner <-chan error
	for range 8 {
		got := <-results
		if got.err == nil {
			if winner != nil || got.done == nil {
				t.Fatal("multiple owners or missing completion channel")
			}
			winner = got.done
		} else {
			attemptCode(t, got.err, "review_conflict")
			if got.done != nil {
				t.Fatal("rejected start returned worker channel")
			}
		}
	}
	if winner == nil {
		t.Fatal("no concurrent startup succeeded")
	}
	// Mutating the caller's map after Start returns must not affect the pool.
	delete(drivers, "test-capability")
	drivers["other-account"] = nil
	r := f.enqueue(t, attemptProject, "copied-startup-drivers", "cli", 2, 1)
	waitOperationState(t, f, r.ID, "completed")
	if driver.prepares.Load() != 1 || driver.calls.Load() != 1 {
		t.Fatal("owned driver binding changed or redispatched")
	}
	requireSupervisorCompletion(t, f, cancel, winner)
}

func TestSupervisorStartCancellationDuringRecoveryPreservesInterruptedAttempt(t *testing.T) {
	f := supervisorFixture(t)
	a := f.start(t, attemptProject, f.enqueue(t, attemptProject, "startup-cancellation", "cli", 2, 1))
	before := attemptState(t, f, a)
	entered, release := make(chan struct{}), make(chan struct{})
	writerDone := make(chan error, 1)
	// Delay actual startup recovery at the serialized writer boundary. Ownership
	// is already visible, but no recovery statement has been allowed to run.
	go func() {
		writerDone <- f.store.BackgroundWrite(context.Background(), func(context.Context, *sql.Tx) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	defer func() {
		close(release)
		if err := <-writerDone; err != nil {
			t.Error("fixture writer failed", err)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	driver := &controlledDriver{}
	type startup struct {
		done <-chan error
		err  error
	}
	started := make(chan startup, 1)
	go func() {
		done, err := f.e.Start(ctx, map[string]Driver{"test-capability": driver, "other-account": driver})
		started <- startup{done, err}
	}()
	waitSupervisor(t, "startup ownership", func() bool { return f.e.running.Load() })
	cancel()
	select {
	case result := <-started:
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatal("startup fixture did not cancel its context")
		}
		// Ownership precedes the preparation-recovery read. Cancellation may
		// reach that QueryContext (context.Canceled) or the serialized writer
		// admission (overloaded); neither path may launch a supervisor or mutate
		// the retained attempt. Do not accept unrelated startup/storage failures.
		if !errors.Is(result.err, context.Canceled) {
			attemptCode(t, result.err, "overloaded")
		}
		if result.done != nil {
			t.Error("cancelled synchronous startup returned a worker completion channel")
		}
	case <-time.After(time.Second):
		t.Fatal("startup cancellation waited for unrelated writer")
	}
	if f.e.running.Load() || driver.prepares.Load() != 0 || driver.calls.Load() != 0 || attemptState(t, f, a) != before {
		t.Fatal("startup shutdown changed retained preparation/reservation or started provider work")
	}
}

func TestSupervisorStartRecoveryStorageFailureRemainsVisible(t *testing.T) {
	f := supervisorFixture(t)
	a := f.start(t, attemptProject, f.enqueue(t, attemptProject, "startup-storage-failure", "cli", 2, 1))
	before := attemptState(t, f, a)
	if _, err := f.store.DB().Exec(`CREATE TRIGGER reject_startup_recovery BEFORE UPDATE OF state ON review_execution_attempts BEGIN SELECT RAISE(ABORT,'synthetic-private-startup-diagnostic'); END`); err != nil {
		t.Fatal(err)
	}
	driver := &controlledDriver{}
	done, err := f.e.Start(context.Background(), map[string]Driver{"test-capability": driver, "other-account": driver})
	attemptCode(t, err, "storage_unavailable")
	if done != nil || strings.Contains(err.Error(), "synthetic-private-startup-diagnostic") || f.e.running.Load() || driver.prepares.Load() != 0 || driver.calls.Load() != 0 || attemptState(t, f, a) != before {
		t.Fatal("startup storage failure was hidden, leaked diagnostics or changed retained preparation")
	}
}

func TestSupervisorBackgroundWriteCancelsRealSQLiteAndRollsBackJournal(t *testing.T) {
	f := templateSupervisorFixture(t)
	r := f.enqueue(t, attemptProject, "rollback-expensive-sql", "cli", 2, 1)
	beforeEvents := attemptCount(t, f.store, `SELECT count(*) FROM events`)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	started := time.Now()
	entered := false
	err := f.store.BackgroundWrite(ctx, func(derived context.Context, tx *sql.Tx) error {
		entered = true
		if _, ok := derived.Deadline(); !ok {
			t.Error("background transaction omitted deadline")
		}
		if _, err := tx.ExecContext(derived, `UPDATE review_operations SET reason='staged_private_reason' WHERE id=?`, r.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(derived, `INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at) VALUES(?,'synthetic.staged',?,1,'synthetic','{}',?)`, attemptProject, r.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		var sum int64
		return tx.QueryRowContext(derived, `WITH RECURSIVE expensive(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM expensive WHERE n<1000000000) SELECT sum(n) FROM expensive`).Scan(&sum)
	})
	if !entered || time.Since(started) > time.Second {
		t.Fatal("expensive SQLite cancellation did not stay bounded")
	}
	attemptCode(t, err, "overloaded")
	var reason string
	if err := f.store.DB().QueryRow(`SELECT reason FROM review_operations WHERE id=?`, r.ID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "" || attemptCount(t, f.store, `SELECT count(*) FROM events`) != beforeEvents {
		t.Fatal("cancelled transaction committed staged journal effects")
	}
	proveOrdinaryCoordination(t, f, "write-after-sql-cancel", r.ID)
}

func TestSupervisorPreparationReasonsAreSafeAndInspectable(t *testing.T) {
	copyFixture := attemptFixtureCopies(t, supervisorFixture(t))
	for _, tc := range []struct {
		name    string
		failure error
		want    string
	}{
		{"pending", core.Fail("review_evidence_pending", "private diagnostic", 409), "review_evidence_pending"},
		{"covered", &core.Error{Code: "review_held", Details: map[string]string{"reason": "target_already_covered"}}, "target_already_covered"},
		{"ancestor comparison", &core.Error{Code: "review_held", Details: map[string]string{"reason": "predecessor_parent_moved"}}, "predecessor_parent_moved"},
		{"unavailable", &core.Error{Code: "review_held", Details: map[string]string{"reason": "source_unavailable"}}, "source_unavailable"},
		{"source deadline", &core.Error{Code: "review_held", Details: map[string]string{"reason": "source_fetch_timeout"}}, "source_fetch_timeout"},
		{"allowance reply pending", &core.Error{Code: "review_held", Details: map[string]string{"reason": "hosted_allowance_reply_pending"}}, "hosted_allowance_reply_pending"},
		{"standing baseline", &core.Error{Code: "review_held", Details: map[string]string{"reason": "standing_baseline_unproven"}}, "standing_baseline_unproven"},
		{"unsafe details", &core.Error{Code: "review_held", Details: map[string]string{"reason": "private_path_or_token"}}, "preparation_failed"},
		{"unrelated code", &core.Error{Code: "other", Details: map[string]string{"reason": "target_already_covered"}}, "preparation_failed"},
		{"capacity", core.Fail("review_capacity", "private diagnostic", 409), "review_capacity"},
		{"wrapped capacity", fmt.Errorf("private wrapper: %w", core.Fail("review_capacity", "private diagnostic", 409)), "review_capacity"},
		{"repository changed", &core.Error{Code: "review_held", Details: map[string]string{"reason": "repository_changed"}}, "repository_changed"},
		{"allowance exhausted", &core.Error{Code: "review_held", Details: map[string]string{"reason": "allowance_exhausted"}}, "allowance_exhausted"},
		{"allowance not started", &core.Error{Code: "review_held", Details: map[string]string{"reason": "allowance_command_not_started"}}, "allowance_command_not_started"},
		{"allowance timeout", &core.Error{Code: "review_held", Details: map[string]string{"reason": "allowance_timeout"}}, "allowance_timeout"},
		{"allowance command failed", &core.Error{Code: "review_held", Details: map[string]string{"reason": "allowance_command_failed"}}, "allowance_command_failed"},
		{"wrapped allowance response", fmt.Errorf("private wrapper: %w", &core.Error{Code: "review_held", Details: map[string]string{"reason": "allowance_response_unproven"}}), "allowance_response_unproven"},
		{"wrapped allowance unavailable", fmt.Errorf("private wrapper: %w", &core.Error{Code: "review_held", Details: map[string]string{"reason": "allowance_unavailable"}}), "allowance_unavailable"},
		{"unrelated allowance code", &core.Error{Code: "other", Details: map[string]string{"reason": "allowance_exhausted"}}, "preparation_failed"},
		{"text is not typed", errors.New("rate_limited private diagnostic"), "preparation_failed"},
		{"raw error", errors.New("private provider diagnostic"), "preparation_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := copyFixture(t)
			registerSupervisorHTTP(f)
			driver := &controlledDriver{prepare: func(context.Context, Operation, Configuration, Attempt) (Preparation, error) {
				return Preparation{}, tc.failure
			}}
			stop := runSupervisor(t, f, driver)
			receipt, _ := supervisorRequest(t, f, "inspect-held-reason", "cli", 2)
			waitOperationState(t, f, receipt.ID, "held")
			stop()
			response := f.request(http.MethodGet, "/api/v1/projects/"+attemptProject+"/reviews/operations/"+receipt.ID, f.reader, "", "")
			var operation Operation
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &operation) != nil || operation.Reason != tc.want {
				t.Fatalf("held classification: %d %s", response.Code, response.Body.String())
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
				t.Fatal("held preparation kept reservation")
			}
			if driver.calls.Load() != 0 || strings.Contains(response.Body.String(), "private") {
				t.Fatal("unsafe hold diagnostic or provider dispatch")
			}
		})
	}
}

func TestSupervisorAttemptStartStorageFailureStopsWithoutDispatch(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "start-attempt-storage-failure", "cli", 2, 1)
	// The read-only queue selection must work. Fail the real admission INSERT,
	// where silently skipping every error would leave queued work retrying forever.
	if _, err := f.store.DB().Exec(`CREATE TRIGGER reject_attempt_insert BEFORE INSERT ON review_execution_attempts BEGIN SELECT RAISE(ABORT,'synthetic-private-storage-diagnostic'); END`); err != nil {
		t.Fatal(err)
	}
	pending, err := f.e.pending(context.Background())
	if err != nil || len(pending) != 1 || pending[0].ID != receipt.ID {
		t.Fatal("fixture did not isolate StartAttempt failure", pending, err)
	}
	beforeEvents := attemptCount(t, f.store, `SELECT count(*) FROM events`)
	beforeReceipts := attemptCount(t, f.store, `SELECT count(*) FROM receipts`)
	driver := &controlledDriver{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done, err := f.e.Start(ctx, map[string]Driver{"test-capability": driver, "other-account": driver})
	if err == nil {
		err = <-done
	}
	attemptCode(t, err, "review_persistence_failed")
	if strings.Contains(err.Error(), "synthetic-private-storage-diagnostic") {
		t.Fatal("supervisor exposed private persistence diagnostic")
	}
	if ctx.Err() != nil || f.e.running.Load() || driver.prepares.Load() != 0 || driver.calls.Load() != 0 || supervisorOperationState(t, f, receipt.ID) != "queued" || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts`) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_transitions`) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM events`) != beforeEvents || attemptCount(t, f.store, `SELECT count(*) FROM receipts`) != beforeReceipts {
		t.Fatal("attempt-start failure did not stop promptly/atomically before provider work")
	}
	var revision int64
	var attemptID string
	if err := f.store.DB().QueryRow(`SELECT revision,attempt_id FROM review_operations WHERE id=?`, receipt.ID).Scan(&revision, &attemptID); err != nil || revision != 1 || attemptID != "" {
		t.Fatal("failed attempt start changed queued identity", revision, attemptID, err)
	}
}

func TestSupervisorAdmissionStorageFailureRetainsPreparingAttempt(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "admission-storage-failure", "cli", 2, 1)
	// StartAttempt and pending reads remain healthy. Only the real preparing to
	// active admission statement fails, so a hold would falsely claim changed facts.
	if _, err := f.store.DB().Exec(`CREATE TRIGGER reject_admission BEFORE UPDATE OF state ON review_execution_attempts WHEN OLD.state='preparing' AND NEW.state='active' BEGIN SELECT RAISE(ABORT,'synthetic-private-admission-diagnostic'); END`); err != nil {
		t.Fatal(err)
	}
	driver := &controlledDriver{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done, err := f.e.Start(ctx, map[string]Driver{"test-capability": driver, "other-account": driver})
	if err == nil {
		err = <-done
	}
	attemptCode(t, err, "review_persistence_failed")
	if strings.Contains(err.Error(), "synthetic-private-admission-diagnostic") {
		t.Fatal("admission infrastructure error exposed private diagnostics")
	}
	if ctx.Err() != nil || f.e.running.Load() || driver.prepares.Load() != 1 || driver.calls.Load() != 0 || supervisorOperationState(t, f, receipt.ID) != "preparing" || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_transitions`) != 1 {
		t.Fatal("infrastructure failure was hidden as a hold or lost recoverable preparation")
	}
	var state, anchor, intent, reason string
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT a.state,a.revision,a.anchor_json,a.intent,o.reason FROM review_execution_attempts a JOIN review_operations o ON o.id=a.operation_id WHERE o.id=?`, receipt.ID).Scan(&state, &revision, &anchor, &intent, &reason); err != nil || state != "preparing" || revision != 1 || anchor != "null" || intent != "" || reason != "" {
		t.Fatal("failed admission partially changed original facts", state, revision, anchor, intent, reason, err)
	}
	// Explicit normal startup recovery can cancel undispatched preparation; this
	// failure path itself must not invent that later lifecycle decision.
	if err := f.e.RecoverInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if supervisorOperationState(t, f, receipt.ID) != "cancelled" || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 || driver.calls.Load() != 0 {
		t.Fatal("retained preparation was not safely recoverable")
	}
}

func TestSupervisorRetainedConfigurationFailureRetainsPreparingAttempt(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "retained-configuration-failure", "cli", 2, 1)
	// StartAttempt validates the configuration before inserting its attempt.
	// Corrupt that exact retained revision only after validation, so the next
	// configuration read fails after preparation and its reservation commit.
	if _, err := f.store.DB().Exec(`CREATE TRIGGER corrupt_retained_configuration AFTER INSERT ON review_execution_attempts BEGIN UPDATE review_execution_config SET body_json='synthetic-private-configuration-diagnostic' WHERE project_id=NEW.project_id AND revision=(SELECT configuration_revision FROM review_operations WHERE id=NEW.operation_id); END`); err != nil {
		t.Fatal(err)
	}
	beforeEvents := attemptCount(t, f.store, `SELECT count(*) FROM events`)
	beforeReceipts := attemptCount(t, f.store, `SELECT count(*) FROM receipts`)
	driver := &controlledDriver{}
	err := f.e.processNext(context.Background(), map[string]Driver{"test-capability": driver, "other-account": driver})
	attemptCode(t, err, "review_persistence_failed")
	if err.Error() != persistenceFailure().Error() {
		t.Fatal("retained configuration failure exposed private diagnostics", err)
	}
	var attemptID, operationState, state, anchor, intent, reason string
	var operationRevision, revision int64
	if err := f.store.DB().QueryRow(`SELECT a.id,o.state,o.revision,a.state,a.revision,a.anchor_json,a.intent,o.reason FROM review_execution_attempts a JOIN review_operations o ON o.id=a.operation_id WHERE o.id=?`, receipt.ID).Scan(&attemptID, &operationState, &operationRevision, &state, &revision, &anchor, &intent, &reason); err != nil || attemptID == "" || operationState != "preparing" || operationRevision != 2 || state != "preparing" || revision != 1 || anchor != "null" || intent != "" || reason != "" {
		t.Fatal("configuration read failure changed original preparation", operationState, operationRevision, state, revision, anchor, intent, reason, err)
	}
	var reservedAttempt, transitionState, transitionReason string
	var transitionRevision int64
	if err := f.store.DB().QueryRow(`SELECT attempt_id FROM review_execution_reservations`).Scan(&reservedAttempt); err != nil || reservedAttempt != attemptID {
		t.Fatal("configuration read failure lost original reservation", reservedAttempt, err)
	}
	if err := f.store.DB().QueryRow(`SELECT revision,state,reason FROM review_execution_transitions WHERE attempt_id=?`, attemptID).Scan(&transitionRevision, &transitionState, &transitionReason); err != nil || transitionRevision != 1 || transitionState != "preparing" || transitionReason != "preparing" {
		t.Fatal("configuration read failure rewrote original transition", transitionRevision, transitionState, transitionReason, err)
	}
	// Preparation committed before the failing configuration read, including its
	// lifecycle event. The failure itself must add no event or dispatch effect.
	if driver.prepares.Load() != 0 || driver.calls.Load() != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_transitions`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM events`) != beforeEvents+1 || attemptCount(t, f.store, `SELECT count(*) FROM receipts`) != beforeReceipts {
		t.Fatal("configuration failure dispatched, settled or added unexpected journal effects")
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM events WHERE event_type='review.operation_updated' AND project_id=? AND resource_id=? AND revision=2 AND actor_id=? AND payload_json='{}'`, attemptProject, receipt.ID, f.scope(t, attemptProject, f.writer, false).PrincipalID) != 1 {
		t.Fatal("missing exact committed preparation event")
	}
}

func TestSupervisorShutdownAfterSuccessfulPrepareCancelsBeforeAdmission(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "shutdown-before-admission", "cli", 2, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	driver := &controlledDriver{prepare: func(_ context.Context, o Operation, _ Configuration, _ Attempt) (Preparation, error) {
		anchor := attemptAnchor(o.ProjectID, o.PullNumber)
		cancel()
		return Preparation{Anchor: anchor}, nil
	}}
	done, err := f.e.Start(ctx, map[string]Driver{"test-capability": driver, "other-account": driver})
	if err == nil {
		select {
		case err = <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("shutdown after successful preflight did not finish")
		}
	}
	if err != nil {
		t.Fatal("shutdown after successful preflight failed", err)
	}
	var state, reason, anchor, intent string
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT a.state,a.revision,a.anchor_json,a.intent,o.reason FROM review_execution_attempts a JOIN review_operations o ON o.id=a.operation_id WHERE o.id=?`, receipt.ID).Scan(&state, &revision, &anchor, &intent, &reason); err != nil || state != "cancelled" || revision != 2 || anchor != "null" || intent != "" || reason != "supervisor_stopping" || driver.prepares.Load() != 1 || driver.calls.Load() != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
		t.Fatal("undispatched shutdown was incorrectly held or admitted", state, reason, revision, err)
	}
}

func TestSupervisorAdmissionValidationRefusalRemainsHeld(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "invalid-prepared-anchor", "cli", 2, 1)
	driver := &controlledDriver{prepare: func(_ context.Context, o Operation, _ Configuration, _ Attempt) (Preparation, error) {
		anchor := attemptAnchor(o.ProjectID, o.PullNumber)
		anchor.CandidateSHA = "invalid"
		return Preparation{Anchor: anchor}, nil
	}}
	if err := f.e.processNext(context.Background(), map[string]Driver{"test-capability": driver, "other-account": driver}); err != nil {
		t.Fatal("admission refusal became infrastructure failure", err)
	}
	var state, reason string
	if err := f.store.DB().QueryRow(`SELECT state,reason FROM review_operations WHERE id=?`, receipt.ID).Scan(&state, &reason); err != nil || state != "held" || reason != "admission_changed" || driver.calls.Load() != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 {
		t.Fatal("invalid admission contract was not safely held", state, reason, err)
	}
}

func TestSupervisorAdmissionWriterOverloadRetainsPreparation(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "admission-writer-overload", "cli", 2, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	writerDone := make(chan error, 1)
	// Hold the real serialized writer after StartAttempt commits. The admission
	// call must exhaust its own finite writer budget, independently of shutdown.
	driver := &controlledDriver{prepare: func(_ context.Context, o Operation, _ Configuration, _ Attempt) (Preparation, error) {
		go func() {
			writerDone <- f.store.BackgroundWrite(context.Background(), func(context.Context, *sql.Tx) error { close(entered); <-release; return nil })
		}()
		<-entered
		return Preparation{Anchor: attemptAnchor(o.ProjectID, o.PullNumber)}, nil
	}}
	released := false
	defer func() {
		if !released {
			close(release)
			<-writerDone
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	done, err := f.e.Start(ctx, map[string]Driver{"test-capability": driver, "other-account": driver})
	if err == nil {
		err = <-done
	}
	close(release)
	released = true
	<-writerDone // Only this fixture's held transaction; it has no domain writes.
	attemptCode(t, err, "review_persistence_failed")
	if ctx.Err() != nil || f.e.running.Load() || supervisorOperationState(t, f, receipt.ID) != "preparing" || driver.prepares.Load() != 1 || driver.calls.Load() != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_transitions`) != 1 {
		t.Fatal("writer overload was hidden as changed admission facts or retried externally")
	}
}

func TestSupervisorUnusableHostedCooldownHoldsOnlyItsOperation(t *testing.T) {
	testUnusableCooldownHoldsOnlyItsOperation(t, "hosted", supervisorFixture, nil)
}

// testUnusableCooldownHoldsOnlyItsOperation proves an unusable retained
// cooldown holds one operation locally while other projects keep working;
// extra adds checks once the hold is in place.
func testUnusableCooldownHoldsOnlyItsOperation(t *testing.T, channel string, fixture func(*testing.T) *attemptFixture, extra func(t *testing.T, f *attemptFixture, operationID, scenario string)) {
	table, reason := "review_hosted_preflight", "hosted_allowance_cooldown"
	if channel == "cli" {
		table, reason = "review_cli_preflight", "allowance_exhausted"
	}
	for _, scenario := range []string{"absent", "malformed", "oversized"} {
		t.Run(scenario, func(t *testing.T) {
			f := fixture(t)
			f.configure(t, otherAttemptProject, "other-account", 0, false)
			receipt := f.enqueue(t, attemptProject, "unusable-"+channel+"-cooldown", channel, 2, 1)
			body := "{}"
			if scenario == "oversized" {
				body = strings.Repeat("x", 16385)
			}
			driver := &controlledDriver{prepare: func(ctx context.Context, o Operation, _ Configuration, a Attempt) (Preparation, error) {
				if o.ProjectID != attemptProject {
					return Preparation{Anchor: attemptAnchor(o.ProjectID, o.PullNumber)}, nil
				}
				if scenario != "absent" {
					if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO `+table+`(attempt_id,project_id,body_json) VALUES(?,?,?)`, a.ID, o.ProjectID, body); err != nil {
						return Preparation{}, err
					}
				}
				return Preparation{}, sourceHold(reason)
			}}
			drivers := map[string]Driver{"test-capability": driver, "other-account": driver}
			if err := f.e.processNext(t.Context(), drivers); err != nil {
				t.Fatal("unusable cooldown evidence stopped unrelated work", channel, err)
			}
			var state, got string
			if err := f.store.DB().QueryRow(`SELECT state,reason FROM review_operations WHERE id=?`, receipt.ID).Scan(&state, &got); err != nil || state != "held" || got != reason {
				t.Fatal("cooldown refusal did not retain local hold", state, got, err)
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_operation_waits WHERE baseline_attempt_id IS NOT NULL`) != 0 || driver.calls.Load() != 0 {
				t.Fatal("unproven cooldown retained capacity, invented timer, or dispatched")
			}
			if scenario != "absent" {
				var retained string
				if err := f.store.DB().QueryRow(`SELECT body_json FROM ` + table).Scan(&retained); err != nil || retained != body {
					t.Fatal("local hold rewrote malformed retained evidence", err)
				}
			}
			if extra != nil {
				extra(t, f, receipt.ID, scenario)
			}
			other := f.enqueue(t, otherAttemptProject, "healthy-after-"+channel+"-hold", "cli", 2, 1)
			if err := f.e.processNext(t.Context(), drivers); err != nil || supervisorOperationState(t, f, other.ID) != "completed" || driver.calls.Load() != 1 {
				t.Fatal("another project did not continue after local hold", err)
			}
		})
	}
}

func TestSupervisorHostedCooldownDatabaseFailureRemainsFatal(t *testing.T) {
	testCooldownDatabaseFailureRemainsFatal(t, "hosted")
}

func testCooldownDatabaseFailureRemainsFatal(t *testing.T, channel string) {
	table, reason := "review_hosted_preflight", "hosted_allowance_cooldown"
	if channel == "cli" {
		table, reason = "review_cli_preflight", "allowance_exhausted"
	}
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "cooldown-database-failure", channel, 2, 1)
	driver := &controlledDriver{prepare: func(ctx context.Context, _ Operation, _ Configuration, _ Attempt) (Preparation, error) {
		if _, err := f.store.DB().ExecContext(ctx, `DROP TABLE `+table); err != nil {
			return Preparation{}, err
		}
		return Preparation{}, sourceHold(reason)
	}}
	err := f.e.processNext(t.Context(), map[string]Driver{"test-capability": driver})
	attemptCode(t, err, "review_persistence_failed")
	if supervisorOperationState(t, f, receipt.ID) != "preparing" || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 1 || driver.calls.Load() != 0 {
		t.Fatal("database failure became a hold or lost guarded preparation")
	}
}

func TestCooldownEvidenceClassificationPreservesOperationalErrors(t *testing.T) {
	for _, err := range []error{errAllowanceObservationAbsent, allowanceUnavailable(), hostedAllowanceUnavailable()} {
		if !cooldownEvidenceUnavailable("hosted", fmt.Errorf("wrapped: %w", err)) {
			t.Fatal("unusable Hosted evidence lost its local classification", err)
		}
	}
	for _, err := range []error{sql.ErrNoRows, context.Canceled, context.DeadlineExceeded, errors.New("database failed"), core.Fail("storage_unavailable", "Stored hosted allowance observation is unavailable.", 500)} {
		if cooldownEvidenceUnavailable("hosted", err) {
			t.Fatal("operational error became an evidence hold", err)
		}
	}
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "missing-cooldown-attempt", "hosted", 2, 1)
	a := f.start(t, attemptProject, receipt)
	o, err := readOperationBase(t.Context(), f.store.DB(), attemptProject, receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.ID = "review_attempt_" + strings.Repeat("f", 32)
	_, err = f.e.persistCooldown(t.Context(), o, a)
	attemptCode(t, err, "review_persistence_failed")
	if supervisorOperationState(t, f, receipt.ID) != "preparing" {
		t.Fatal("missing attempt changed original preparation")
	}
}

func TestCooldownReconciliationSurvivesCallerCancellation(t *testing.T) {
	for _, scenario := range []string{"committed", "mismatched", "uncommitted"} {
		t.Run(scenario, func(t *testing.T) {
			f, a, input := cooldownObservationFixture(t)
			original, err := readOperationBase(t.Context(), f.store.DB(), attemptProject, a.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			// persistCooldown receives the queued operation from before its
			// preparation transition, not the now-preparing operation revision.
			original.Revision--
			original.State, original.AttemptID = "queued", ""
			if err := f.e.RecordHostedCooldown(t.Context(), attemptProject, a.ID, a.Revision, input); err != nil {
				t.Fatal(err)
			}
			var committed Attempt
			if scenario != "uncommitted" {
				committed, err = f.e.ScheduleHostedCooldown(t.Context(), attemptProject, a.ID, a.Revision)
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "mismatched" {
				original.HeadSHA = strings.Repeat("f", 40)
			}
			tables := []string{"review_operations", "review_execution_attempts", "review_execution_transitions", "review_execution_reservations", "review_operation_waits", "review_hosted_preflight", "events", "receipts"}
			before := map[string]string{}
			for _, table := range tables {
				before[table] = snapshotTable(t, f, table)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			// Present the real durable outcome after caller cancellation. This
			// exercises reconciliation without fabricating a database commit fault.
			recovered, ok := f.e.recordedCooldown(ctx, original, a)
			if ok != (scenario == "committed") || ok && (recovered.ID != committed.ID || recovered.Revision != committed.Revision || recovered.State != "held") {
				t.Fatal("canceled caller lost or invented exact committed cooldown", recovered, ok)
			}
			for _, table := range tables {
				if snapshotTable(t, f, table) != before[table] {
					t.Fatal("read-only reconciliation changed durable history", table)
				}
			}
		})
	}
}

func TestSupervisorUnusableCLICooldownHoldsOnlyItsOperation(t *testing.T) {
	for _, scenario := range []string{"absent", "malformed", "oversized"} {
		t.Run(scenario, func(t *testing.T) {
			f := supervisorFixture(t)
			f.configure(t, otherAttemptProject, "other-account", 0, false)
			receipt := f.enqueue(t, attemptProject, "unusable-cli-cooldown", "cli", 2, 1)
			body := "{}"
			if scenario == "oversized" {
				body = strings.Repeat("x", 16385)
			}
			driver := &controlledDriver{prepare: func(ctx context.Context, o Operation, _ Configuration, a Attempt) (Preparation, error) {
				if o.ProjectID != attemptProject {
					return Preparation{Anchor: attemptAnchor(o.ProjectID, o.PullNumber)}, nil
				}
				if scenario != "absent" {
					if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO review_cli_preflight(attempt_id,project_id,body_json) VALUES(?,?,?)`, a.ID, o.ProjectID, body); err != nil {
						return Preparation{}, err
					}
				}
				return Preparation{}, sourceHold("allowance_exhausted")
			}}
			drivers := map[string]Driver{"test-capability": driver, "other-account": driver}
			if err := f.e.processNext(t.Context(), drivers); err != nil {
				t.Fatal("unusable CLI evidence stopped unrelated work", err)
			}
			var state, reason string
			if err := f.store.DB().QueryRow(`SELECT state,reason FROM review_operations WHERE id=?`, receipt.ID).Scan(&state, &reason); err != nil || state != "held" || reason != "allowance_exhausted" {
				t.Fatal("cooldown refusal did not retain local hold", state, reason, err)
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 0 || attemptCount(t, f.store, `SELECT count(*) FROM review_operation_waits WHERE baseline_attempt_id IS NOT NULL`) != 0 || driver.calls.Load() != 0 {
				t.Fatal("unproven cooldown retained capacity, invented timer, or dispatched")
			}
			if scenario != "absent" {
				var retained string
				if err := f.store.DB().QueryRow(`SELECT body_json FROM review_cli_preflight`).Scan(&retained); err != nil || retained != body {
					t.Fatal("local hold rewrote malformed retained evidence", err)
				}
			}
			other := f.enqueue(t, otherAttemptProject, "healthy-after-cli-hold", "cli", 2, 1)
			if err := f.e.processNext(t.Context(), drivers); err != nil || supervisorOperationState(t, f, other.ID) != "completed" || driver.calls.Load() != 1 {
				t.Fatal("another project did not continue after local hold", err)
			}
		})
	}
}

func TestCLICooldownClassificationPreservesOperationalErrors(t *testing.T) {
	for _, err := range []error{errAllowanceObservationAbsent, allowanceUnavailable()} {
		if !cooldownEvidenceUnavailable("cli", err) {
			t.Fatal("optional evidence not local", err)
		}
	}
	for _, err := range []error{sql.ErrNoRows, context.Canceled, context.DeadlineExceeded, errors.New("database failure"), hostedAllowanceUnavailable()} {
		if cooldownEvidenceUnavailable("cli", err) {
			t.Fatal("operational error became local hold", err)
		}
	}
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "missing-cli-attempt", "cli", 2, 1)
	a := f.start(t, attemptProject, receipt)
	o, err := readOperationBase(t.Context(), f.store.DB(), attemptProject, receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.ID = "review_attempt_" + strings.Repeat("f", 32)
	_, err = f.e.persistCooldown(t.Context(), o, a)
	attemptCode(t, err, "review_persistence_failed")
}

func TestSupervisorCLICooldownDatabaseFailureRemainsFatal(t *testing.T) {
	f := supervisorFixture(t)
	receipt := f.enqueue(t, attemptProject, "cooldown-database-failure", "cli", 2, 1)
	driver := &controlledDriver{prepare: func(ctx context.Context, _ Operation, _ Configuration, _ Attempt) (Preparation, error) {
		if _, err := f.store.DB().ExecContext(ctx, `DROP TABLE review_cli_preflight`); err != nil {
			return Preparation{}, err
		}
		return Preparation{}, sourceHold("allowance_exhausted")
	}}
	err := f.e.processNext(t.Context(), map[string]Driver{"test-capability": driver})
	attemptCode(t, err, "review_persistence_failed")
	if supervisorOperationState(t, f, receipt.ID) != "preparing" || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations`) != 1 || driver.calls.Load() != 0 {
		t.Fatal("database failure became a hold or lost guarded preparation")
	}
}

func TestPendingPullPauseDoesNotStopIndependentCandidate(t *testing.T) {
	f := supervisorFixture(t)
	f.configure(t, otherAttemptProject, "other-account", 0, false)
	blocked := f.enqueue(t, attemptProject, "pause-pending-pull", "hosted", 2, 1)
	healthy := f.enqueue(t, otherAttemptProject, "unrelated-pending-pull", "hosted", 2, 1)
	admissionSQL(t, f, `UPDATE review_operations SET created_at='2020-01-01T00:00:00Z' WHERE id=?`, blocked.ID)
	zero, pause := int64(0), true
	if _, err := f.e.ConfigurePullScheduling(t.Context(), f.scope(t, attemptProject, f.admin, true), "pause-candidate", 2, PullSchedulingRequest{ExpectedRevision: &zero, Paused: &pause, Reason: "Pause only this candidate"}); err != nil {
		t.Fatal(err)
	}
	driver := &controlledDriver{prepare: func(_ context.Context, o Operation, _ Configuration, _ Attempt) (Preparation, error) {
		if o.ID != healthy.ID {
			t.Errorf("paused candidate reached preparation: %s", o.ID)
		}
		return Preparation{}, sourceHold("fixture_stop")
	}}
	drivers := map[string]Driver{"test-capability": driver, "other-account": driver}
	if err := f.e.processNext(t.Context(), drivers); err != nil {
		t.Fatal(err)
	}
	got, err := readOperationBase(t.Context(), f.store.DB(), attemptProject, blocked.ID)
	if err != nil || got.State != "queued" || got.Revision != blocked.Revision || got.AttemptID != "" {
		t.Fatalf("pause consumed the original queued operation: %+v (%v)", got, err)
	}
	if driver.prepares.Load() != 1 || driver.calls.Load() != 0 {
		t.Fatal("independent candidate did not reach its single local preparation")
	}
}

func TestMalformedFrontFrameIsProjectLocalButFailedQueryIsNot(t *testing.T) {
	f := selectionFixtureWithQueue(t, []int64{2, 4})
	ctx := t.Context()
	admissionSQL(t, f, `INSERT INTO review_front_frames(project_id,channel,repository_id,configuration_revision,checked_at,source_observed_at,complete,source_reason,prefix_json) VALUES(?, 'hosted', 1, 1, '2026-01-01T00:00:00Z', '', 0, 'source_unavailable', 'not-json')`, attemptProject)
	_, _, err := readFrontFrame(ctx, f.store.DB(), attemptProject, "hosted")
	attemptCode(t, err, "storage_unavailable")
	if !automaticProjectRefused(err) {
		t.Fatalf("malformed retained data would stop the project scan: %v", err)
	}
	admissionSQL(t, f, `ALTER TABLE review_front_frames RENAME TO review_front_frame_fixture_failure`)
	_, _, err = readFrontFrame(ctx, f.store.DB(), attemptProject, "hosted")
	if err == nil || automaticProjectRefused(err) {
		t.Fatalf("shared SQL failure masked as a project-local refusal: %v", err)
	}
}

func TestAutomaticWriterDoesNotOverwritePreflightCandidates(t *testing.T) {
	f := selectionFixtureWithQueue(t, []int64{2, 4})
	zero, enabled := int64(0), true
	if _, err := f.e.ConfigureScheduling(t.Context(), selectionScope(t, f, attemptProject, f.writer, "write"), "enable-trace-isolation", SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &enabled}); err != nil {
		t.Fatal(err)
	}
	trace := &decisionTrace{}
	ctx := context.WithValue(t.Context(), decisionTraceKey{}, trace)
	readers := map[string]TargetReader{"test-capability": &refreshTestReader{}}
	var plan *automaticProjectPlan
	if err := f.e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		plan, err = f.e.planAutomaticProject(ctx, tx, attemptProject, "hosted", readers)
		return err
	}); err != nil || plan == nil || len(trace.candidates) != 2 {
		t.Fatalf("initial automatic plan invalid: plan=%v trace=%+v err=%v", plan, trace, err)
	}
	initial := encoded(SelectionDecision{Candidates: trace.candidates, Reason: trace.reason})
	revision := int64(1)
	config := Configuration{ExpectedRevision: &revision, CapabilityID: "test-capability", Mode: "independent", Queue: []int64{42}, Channels: []string{"cli", "hosted"}}
	if _, err := f.e.Configure(ctx, f.scope(t, attemptProject, f.admin, true), "switch-automatic-plan-queue", config); err != nil {
		t.Fatal(err)
	}
	worked, err := f.e.acceptAutomaticProject(ctx, attemptProject, "hosted", readers, plan)
	if worked || err != nil {
		t.Fatalf("writer accepted a changed basis: worked=%v err=%v", worked, err)
	}
	if got := encoded(SelectionDecision{Candidates: trace.candidates, Reason: trace.reason}); got != initial {
		t.Fatalf("preflight evidence was mixed with the writer snapshot: before=%s after=%s", initial, got)
	}
}

func TestPendingCLIQuotaBudgetsIsolateSlowAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scan := t.Context()
		budget, cancel := context.WithTimeout(scan, pendingCLIQuotaBudget)
		defer cancel()
		wait := func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return true, ctx.Err()
		}
		start := time.Now()
		if held, err := pendingCLIQuotaCheck(scan, budget, wait); held || err != nil || time.Since(start) != pendingCLIQuotaPerAccount {
			t.Fatalf("slow account: held=%t elapsed=%s err=%v", held, time.Since(start), err)
		}
		if held, err := pendingCLIQuotaCheck(scan, budget, func(ctx context.Context) (bool, error) {
			return true, ctx.Err() // A second account can prove a genuine hold.
		}); !held || err != nil {
			t.Fatalf("independent hold: held=%t err=%v", held, err)
		}
		for range 2 {
			if held, err := pendingCLIQuotaCheck(scan, budget, wait); held || err != nil {
				t.Fatalf("expired account: held=%t err=%v", held, err)
			}
		}
		if elapsed := time.Since(start); elapsed != pendingCLIQuotaBudget {
			t.Fatalf("quota scan budget widened to %s", elapsed)
		}
		if held, err := pendingCLIQuotaCheck(scan, budget, func(context.Context) (bool, error) {
			t.Fatal("account read after scan-wide budget elapsed")
			return true, nil
		}); held || err != nil {
			t.Fatalf("unexamined account: held=%t err=%v", held, err)
		}
	})
}
