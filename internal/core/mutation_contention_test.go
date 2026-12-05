package core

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
	"testing"
	"testing/synctest"
	"time"
)

func TestMutationContentionLeavesFullBoundedTransactionBudget(t *testing.T) {
	synctest.Test(t, testMutationContentionLeavesFullBoundedTransactionBudget)
}

func testMutationContentionLeavesFullBoundedTransactionBudget(t *testing.T) {
	s, scope, _ := streamFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	backgroundDone := make(chan error, 1)
	go func() {
		backgroundDone <- s.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('contention-owner','saved')`); err != nil {
				return err
			}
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
	case err := <-backgroundDone:
		t.Fatal("background owner returned before entering", err)
	case <-time.After(writeTimeout + time.Second):
		t.Fatal("background owner did not enter")
	}
	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	mutation := Mutation{Operation: "contention.save", Target: "probe", Key: "retained-contention-key"}
	calls := 0
	apply := func(ctx context.Context, tx *sql.Tx) (any, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < 1200*time.Millisecond || time.Until(deadline) > writeTimeout {
			return nil, errors.New("queue waiting consumed the bounded transaction budget")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('contention-result','saved')`); err != nil {
			return nil, err
		}
		if err := AppendEvent(ctx, tx, scope, "contention.saved", "probe", 1, struct{}{}); err != nil {
			return nil, err
		}
		// Model finite local transaction work after a separate finite writer
		// wait. Neither phase may consume the other's execution allowance.
		select {
		case <-time.After(1200 * time.Millisecond):
			return map[string]string{"outcome": "saved"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	started := time.Now()
	admissionEntered := make(chan struct{})
	ctx := &admissionObservedContext{Context: t.Context(), entered: admissionEntered}
	go func() {
		body, err := s.Mutate(ctx, scope, mutation, apply)
		done <- result{body, err}
	}()
	select {
	case <-admissionEntered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("mutation did not enter writer admission")
	}
	synctest.Wait()
	time.Sleep(1200 * time.Millisecond)
	close(release)
	if err := <-backgroundDone; err != nil {
		t.Fatal("background owner failed", err)
	}
	first := <-done
	if first.err != nil || len(first.body) == 0 || time.Since(started) > 4*time.Second {
		t.Fatal("finite writer contention prevented ordinary mutation", first.err, time.Since(started))
	}
	replayed, err := s.Mutate(t.Context(), scope, mutation, apply)
	if err != nil || !bytes.Equal(first.body, replayed) || calls != 1 {
		t.Fatal("contention recovery duplicated a mutation", string(replayed), calls, err)
	}
	for _, effect := range []struct {
		name, query string
		args        []any
	}{
		{"background metadata", "SELECT count(*) FROM metadata WHERE key='contention-owner' AND value='saved'", nil},
		{"foreground metadata", "SELECT count(*) FROM metadata WHERE key='contention-result' AND value='saved'", nil},
		{"mutation receipt", "SELECT count(*) FROM receipts WHERE project_id=? AND operation=? AND target=? AND key=?", []any{scope.ProjectID, mutation.Operation, mutation.Target, mutation.Key}},
		{"mutation event", "SELECT count(*) FROM events WHERE project_id=? AND event_type='contention.saved' AND resource_id=?", []any{scope.ProjectID, mutation.Target}},
	} {
		var count int
		if err := s.DB().QueryRow(effect.query, effect.args...).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s: got %d rows, want 1 (error %v)", effect.name, count, err)
		}
	}
}

type admissionObservedContext struct {
	context.Context
	once    sync.Once
	entered chan struct{}
}

func (ctx *admissionObservedContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.entered) })
	return ctx.Context.Done()
}

func TestMutationContentionPreservesParentDeadlineAndCancellation(t *testing.T) {
	for _, stop := range []string{"expired", "cancelled-admission", "deadline-after-admission", "cancelled-apply"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, scope, _ := streamFixture(t)
				var ctx context.Context
				var cancel context.CancelFunc
				if stop == "expired" {
					ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				} else if stop == "cancelled-admission" || stop == "cancelled-apply" {
					ctx, cancel = context.WithCancel(t.Context())
				} else {
					ctx, cancel = context.WithTimeout(t.Context(), 1500*time.Millisecond)
				}
				defer cancel()
				if stop == "cancelled-admission" {
					s.admission <- struct{}{}
				}
				var admissionEntered chan struct{}
				if stop == "cancelled-admission" {
					admissionEntered = make(chan struct{})
					ctx = &admissionObservedContext{Context: ctx, entered: admissionEntered}
				}
				entered := make(chan struct{})
				var calls int
				done := make(chan error, 1)
				go func() {
					_, err := s.Mutate(ctx, scope, Mutation{Operation: "parent.save", Target: "probe", Key: "parent-bound"}, func(work context.Context, tx *sql.Tx) (any, error) {
						calls++
						parentDeadline, hasParentDeadline := ctx.Deadline()
						workDeadline, ok := work.Deadline()
						if !ok || hasParentDeadline && !workDeadline.Equal(parentDeadline) {
							return nil, errors.New("transaction extended its parent deadline")
						}
						if _, err := tx.ExecContext(work, `INSERT INTO metadata(key,value) VALUES('parent-result','must-roll-back')`); err != nil {
							return nil, err
						}
						close(entered)
						<-work.Done()
						return nil, work.Err()
					})
					done <- err
				}()
				switch stop {
				case "cancelled-admission":
					select {
					case <-admissionEntered:
						synctest.Wait()
						cancel()
					case err := <-done:
						t.Fatal("mutation returned before setting up writer admission", err)
					case <-time.After(time.Second):
						t.Fatal("mutation did not reach writer admission")
					}
				case "deadline-after-admission":
					select {
					case <-entered:
						// Fake time advances only after all goroutines are blocked.
						// Exceed the confirmed parent budget while apply is waiting.
						time.Sleep(1500 * time.Millisecond)
					case err := <-done:
						t.Fatal("mutation returned before entering apply", err)
					case <-time.After(writeTimeout + time.Second):
						t.Fatal("mutation did not enter apply before the watchdog")
					}
				case "cancelled-apply":
					select {
					case <-entered:
						cancel()
					case err := <-done:
						t.Fatal("mutation returned before entering apply", err)
					case <-time.After(writeTimeout + time.Second):
						t.Fatal("mutation did not enter apply before the watchdog")
					}
				}
				var err error
				select {
				case err = <-done:
				case <-time.After(writeTimeout + time.Second):
					t.Fatal("mutation result did not reach the watchdog")
				}
				if stop == "cancelled-admission" {
					<-s.admission
				}
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != "overloaded" {
					t.Fatal("parent boundary lost its classified refusal", err)
				}
				if stop == "cancelled-admission" {
					var observation *mutationOverload
					if !errors.As(err, &observation) || observation.stage != "writer_admission" || observation.cause != "canceled" {
						t.Fatal("mutation did not observe cancellation in writer admission", err)
					}
				}
				if stop == "deadline-after-admission" {
					synctest.Wait() // both independent deadline timers have had a chance to run
					var observation *mutationOverload
					if !errors.As(err, &observation) || observation.stage != "apply" || observation.cause != "deadline" || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
						t.Fatal("parent deadline was not observed in apply", err)
					}
				}
				if stop == "cancelled-apply" {
					var observation *mutationOverload
					if !errors.As(err, &observation) || observation.stage != "apply" || observation.cause != "canceled" {
						t.Fatal("explicit apply cancellation was not observed", err)
					}
				}
				if (stop == "expired" || stop == "cancelled-admission") && calls != 0 || (stop == "deadline-after-admission" || stop == "cancelled-apply") && calls != 1 {
					t.Fatal("parent cancellation ran or skipped wrong transaction phase", stop, calls)
				}
				var changes int
				if err := s.DB().QueryRow(`SELECT (SELECT count(*) FROM metadata WHERE key='parent-result')+(SELECT count(*) FROM receipts)`).Scan(&changes); err != nil || changes != 0 {
					t.Fatal("parent interruption committed partial effects", changes, err)
				}
			})
		})
	}
}

func TestMutationAdmissionRemainsBoundedWithoutExecutingCallback(t *testing.T) {
	synctest.Test(t, testMutationAdmissionRemainsBoundedWithoutExecutingCallback)
}

func testMutationAdmissionRemainsBoundedWithoutExecutingCallback(t *testing.T) {
	s, scope, _ := streamFixture(t)
	s.admission <- struct{}{}
	called := false
	started := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := s.Mutate(ctx, scope, Mutation{Operation: "admission.save", Target: "probe", Key: "bounded-admission"}, func(context.Context, *sql.Tx) (any, error) {
		called = true
		return struct{}{}, nil
	})
	<-s.admission
	var observation *mutationOverload
	if !errors.As(err, &observation) || observation.stage != "writer_admission" || observation.cause != "deadline" || ctx.Err() != nil || called || time.Since(started) != writeTimeout {
		t.Fatal("writer admission was unbounded or entered a transaction", called, time.Since(started), err)
	}
}

func TestMutationTransactionDeadlineRollsBackAndRetainsSameKeyRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const documentedWorkBudget = 2 * time.Second
		s, scope, _ := streamFixture(t)
		mutation := Mutation{Operation: "bounded.apply", Target: "probe", Key: "bounded-apply-key"}
		calls := 0
		apply := func(ctx context.Context, tx *sql.Tx) (any, error) {
			calls++
			if _, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('bounded-result','saved')`); err != nil {
				return nil, err
			}
			if err := AppendEvent(ctx, tx, scope, "bounded.saved", "probe", 1, struct{}{}); err != nil {
				return nil, err
			}
			return map[string]string{"outcome": "saved"}, nil
		}
		parent, cancel := context.WithTimeout(t.Context(), 3*documentedWorkBudget)
		defer cancel()
		watchdog := time.NewTimer(4 * documentedWorkBudget)
		defer watchdog.Stop()
		started := time.Now()
		_, err := s.Mutate(parent, scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
			value, err := apply(ctx, tx)
			if err != nil {
				return nil, err
			}
			select {
			case <-ctx.Done():
				if elapsed := time.Since(started); elapsed != documentedWorkBudget {
					t.Errorf("transaction woke at %v, want %v", elapsed, documentedWorkBudget)
				}
				return value, ctx.Err()
			case <-watchdog.C:
				return nil, errors.New("transaction callback did not receive a deadline")
			}
		})
		var observation *mutationOverload
		if !errors.As(err, &observation) || observation.stage != "apply" || observation.cause != "deadline" || parent.Err() != nil {
			t.Fatal("transaction deadline changed or consumed caller watchdog", err, parent.Err())
		}
		var committed int
		if err := s.DB().QueryRow(`SELECT (SELECT count(*) FROM metadata WHERE key='bounded-result')+(SELECT count(*) FROM receipts)+(SELECT count(*) FROM events)`).Scan(&committed); err != nil || committed != 0 {
			t.Fatal("timed out transaction partially committed", committed, err)
		}
		first, err := s.Mutate(t.Context(), scope, mutation, apply)
		if err != nil {
			t.Fatal("same-key recovery failed", err)
		}
		replayed, err := s.Mutate(t.Context(), scope, mutation, apply)
		if err != nil || !bytes.Equal(first, replayed) || calls != 2 {
			t.Fatal("recovery/replay duplicated effect", calls, err)
		}
	})
}

type unpublishedAdmissionDeadline struct {
	context.Context
	deadline time.Time
}

func (ctx unpublishedAdmissionDeadline) Deadline() (time.Time, bool) { return ctx.deadline, true }

func TestMutationAdmissionDeadlineWinsBeforeTimerCallback(t *testing.T) {
	s, scope, _ := streamFixture(t)
	ctx := unpublishedAdmissionDeadline{t.Context(), time.Now().Add(-time.Nanosecond)}
	if ctx.Err() != nil {
		t.Fatal("test requires cancellation not to have been published")
	}
	m := Mutation{Operation: "deadline.probe", Target: "probe", Key: "elapsed-admission"}
	calls := 0
	apply := func(context.Context, *sql.Tx) (any, error) {
		calls++
		return struct{}{}, nil
	}
	_, err := s.Mutate(ctx, scope, m, apply)
	var overload *mutationOverload
	if !errors.As(err, &overload) || overload.stage != "writer_admission" || overload.cause != "deadline" || calls != 0 {
		t.Fatalf("expired admission entered the mutation: calls=%d err=%v", calls, err)
	}
	var receipts int
	if err := s.DB().QueryRow("SELECT count(*) FROM receipts").Scan(&receipts); err != nil || receipts != 0 {
		t.Fatalf("expired admission wrote a receipt: count=%d err=%v", receipts, err)
	}
	if _, err := s.Mutate(t.Context(), scope, m, apply); err != nil || calls != 1 {
		t.Fatalf("valid retry could not acquire released admission: calls=%d err=%v", calls, err)
	}
}

type admissionCheckpointContext struct {
	unpublishedAdmissionDeadline
	afterAcquire func()
}

func (ctx *admissionCheckpointContext) Err() error {
	ctx.afterAcquire()
	return ctx.unpublishedAdmissionDeadline.Err()
}

func TestMutationAdmissionDeadlineWinsAfterSlotAcquired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		acquired := false
		deadline := time.Now().Add(20 * time.Millisecond)
		ctx := &admissionCheckpointContext{
			unpublishedAdmissionDeadline: unpublishedAdmissionDeadline{t.Context(), deadline},
			afterAcquire: func() {
				if !acquired && len(s.admission) == 1 {
					acquired = true
					time.Sleep(time.Until(deadline))
				}
			},
		}
		m := Mutation{Operation: "deadline.probe", Target: "probe", Key: "elapsed-after-acquire"}
		calls := 0
		apply := func(context.Context, *sql.Tx) (any, error) {
			calls++
			return struct{}{}, nil
		}
		_, err := s.Mutate(ctx, scope, m, apply)
		var overload *mutationOverload
		if !acquired || !errors.As(err, &overload) || overload.stage != "writer_admission" || overload.cause != "deadline" || calls != 0 {
			t.Fatalf("expiry after acquisition did not stop at writer admission: acquired=%v calls=%d err=%v", acquired, calls, err)
		}
		if _, err := s.Mutate(t.Context(), scope, m, apply); err != nil || calls != 1 {
			t.Fatalf("next mutation could not acquire the slot: calls=%d err=%v", calls, err)
		}
	})
}

func TestMutationAdmissionWaitsForUnsignaledParentDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		s.admission <- struct{}{}
		defer func() { <-s.admission }()
		for _, remaining := range []time.Duration{-time.Nanosecond, 50 * time.Millisecond} {
			start := time.Now()
			parent := unpublishedAdmissionDeadline{t.Context(), start.Add(remaining)}
			_, err := s.Mutate(parent, scope, Mutation{Operation: "deadline.probe", Target: "probe", Key: "occupied"}, func(context.Context, *sql.Tx) (any, error) {
				t.Fatal("expired admission opened a transaction")
				return nil, nil
			})
			var observation *mutationOverload
			if !errors.As(err, &observation) || observation.stage != "writer_admission" || observation.cause != "deadline" ||
				parent.Err() != nil || time.Since(start) != max(0, remaining) {
				t.Fatalf("unexpected elapsed unsignaled admission: %v, elapsed %v", err, time.Since(start))
			}
		}
	})
}

type delayedWorkDeadlineContext struct {
	context.Context
	calls int
}

func (ctx *delayedWorkDeadlineContext) Deadline() (time.Time, bool) {
	ctx.calls++
	if ctx.calls == 2 {
		// Model being descheduled between writer admission and attempting
		// the transaction, after the local work deadline has been fixed.
		time.Sleep(writeTimeout + time.Nanosecond)
	}
	return time.Time{}, false
}

func TestMutationWorkDeadlineExpiredBeforeBegin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		ctx := &delayedWorkDeadlineContext{Context: t.Context()}
		m := Mutation{Operation: "deadline.probe", Target: "probe", Key: "elapsed-before-begin"}
		calls := 0
		apply := func(context.Context, *sql.Tx) (any, error) {
			calls++
			return struct{}{}, nil
		}
		_, err := s.Mutate(ctx, scope, m, apply)
		var overload *mutationOverload
		if !errors.As(err, &overload) || overload.stage != "writer_admission" || overload.cause != "deadline" || calls != 0 {
			t.Fatalf("expired work reached BeginTx: calls=%d err=%v", calls, err)
		}
		var receipts int
		if err := s.DB().QueryRow("SELECT count(*) FROM receipts").Scan(&receipts); err != nil || receipts != 0 {
			t.Fatalf("expired work wrote a receipt: count=%d err=%v", receipts, err)
		}
		if _, err := s.Mutate(t.Context(), scope, m, apply); err != nil || calls != 1 {
			t.Fatalf("valid retry did not enter the released writer slot: calls=%d err=%v", calls, err)
		}
	})
}

// This synthetic parent exposes a deadline whose timer has not published
// cancellation. Mutate must enforce it independently.
type unsignaledApplyDeadline struct {
	context.Context
	expires time.Time
}

func (ctx unsignaledApplyDeadline) Deadline() (time.Time, bool) { return ctx.expires, true }

func TestMutationApplySignalsUnpublishedParentDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		deadline := time.Now().Add(writeTimeout / 2)
		parent := unsignaledApplyDeadline{Context: t.Context(), expires: deadline}
		mutation := Mutation{Operation: "bounded.apply", Target: "probe", Key: "deadline-pending-publication"}
		apply := func(ctx context.Context, tx *sql.Tx) (any, error) {
			_, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('unpublished-apply','saved')`)
			return "saved", err
		}
		_, err := s.Mutate(parent, scope, mutation, func(ctx context.Context, tx *sql.Tx) (any, error) {
			value, err := apply(ctx, tx)
			if err != nil {
				return nil, err
			}
			inherited, ok := ctx.Deadline()
			if !ok || !inherited.Equal(deadline) {
				t.Errorf("transaction deadline is not the earlier parent deadline: %v", inherited)
			}
			select {
			case <-ctx.Done():
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) || parent.Err() != nil {
					t.Errorf("transaction did not enforce the unpublished parent deadline: %v / %v", ctx.Err(), parent.Err())
				}
			case <-time.After(time.Until(deadline) + time.Millisecond):
				t.Error("transaction did not wake a waiting callback at the deadline")
			}
			return value, nil
		})
		var observation *mutationOverload
		if !errors.As(err, &observation) || observation.stage != "apply" || observation.cause != "deadline" {
			t.Fatalf("apply did not reject the elapsed unpublished deadline: %v", err)
		}
		var committed int
		if err := s.DB().QueryRow(`SELECT (SELECT count(*) FROM metadata WHERE key='unpublished-apply')+(SELECT count(*) FROM receipts)`).Scan(&committed); err != nil || committed != 0 {
			t.Fatalf("late apply committed state: rows=%d err=%v", committed, err)
		}
		if _, err := s.Mutate(t.Context(), scope, mutation, apply); err != nil {
			t.Fatalf("rolled-back mutation could not retry under its original key: %v", err)
		}
	})
}

type mutationTestLog chan string

func (out mutationTestLog) Write(b []byte) (int, error) {
	select {
	case out <- string(b):
	default:
	}
	return len(b), nil
}

func assertMutationOverloadLog(t *testing.T, err, expected error, stage, cause string) {
	t.Helper()
	var failure *Error
	var observation *mutationOverload
	if !errors.As(err, &failure) || failure.Code != "overloaded" || failure.Status != http.StatusServiceUnavailable || !errors.As(err, &observation) {
		t.Fatal("original overload class or private metadata lost", err)
	}
	output := make(mutationTestLog, cap(mutationOverloadLogs)+2)
	prior := mutationOverloadLogger.Writer()
	mutationOverloadLogger.SetOutput(output)
	defer mutationOverloadLogger.SetOutput(prior)
	drain := func(marker string) []string {
		t.Helper()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case mutationOverloadLogs <- marker:
		case <-timer.C:
			t.Fatal("diagnostic drain could not be queued")
		}
		var lines []string
		for {
			select {
			case line := <-output:
				line = strings.TrimSpace(line)
				if line == marker {
					return lines
				}
				lines = append(lines, line)
			case <-timer.C:
				t.Fatal("diagnostic drain did not complete")
			}
		}
	}
	barrier := "mutation diagnostic drain " + NewID("test")
	drain(barrier + " before")
	w := httptest.NewRecorder()
	WriteError(w, fmt.Errorf("PRIVATE wrapper SQL: %w", err))
	// A normal classified error must produce the same response without a
	// second diagnostic. Read every line queued between both markers.
	plain := httptest.NewRecorder()
	plain.Header().Set("X-Request-ID", w.Header().Get("X-Request-ID"))
	WriteError(plain, expected)
	matches := drain(barrier + " after")
	if len(matches) != 1 {
		t.Fatalf("got %d diagnostics for one wrapped refusal", len(matches))
	}
	lines := matches[0]
	var entry map[string]any
	if json.Unmarshal([]byte(lines), &entry) != nil || len(entry) != 6 || entry["event"] != "mutation_overloaded" || entry["request_id"] != w.Header().Get("X-Request-ID") || entry["stage"] != stage || entry["cause"] != cause || strings.Contains(lines, "PRIVATE") || strings.Contains(lines, "private") {
		t.Fatal("unsafe, missing or duplicate structured overload log", lines)
	}
	elapsed, ok := entry["elapsed_ms"].(float64)
	admission, okAdmission := entry["admission_ms"].(float64)
	if !ok || !okAdmission || elapsed < 0 || admission < 0 || admission > elapsed || stage == "writer_admission" && admission < 1 {
		t.Fatal("invalid elapsed/admission timing", entry)
	}
	// The public response is byte-for-byte the original classified error. Only
	// the private wrapper produces a log, and no metadata enters JSON/headers.
	if w.Code != http.StatusServiceUnavailable || w.Code != plain.Code || w.Body.String() != plain.Body.String() || fmt.Sprint(w.Header()) != fmt.Sprint(plain.Header()) {
		t.Fatal("instrumentation changed response or logged an ordinary refusal")
	}
}

func TestMutationOverloadAdmissionAndApplyTimingPreserveRollbackAndReplay(t *testing.T) {
	s, scope, _ := streamFixture(t)
	m := Mutation{Operation: "PRIVATE-operation", Target: "PRIVATE-target", Key: "PRIVATE-key", Request: map[string]string{"input": "PRIVATE-input"}}
	var calls int
	apply := func(ctx context.Context, tx *sql.Tx) (any, error) {
		calls++
		if _, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('mutation-diagnostic-probe','PRIVATE-body')`); err != nil {
			return nil, err
		}
		if err := AppendEvent(ctx, tx, scope, "diagnostic.probe", "PRIVATE-resource", 1, map[string]string{"value": "PRIVATE-body"}); err != nil {
			return nil, err
		}
		return map[string]string{"outcome": "saved"}, nil
	}
	// Fake time cannot advance while Mutate is still runnable. Wait for it
	// to block behind the occupied writer token before expiring its deadline.
	var admissionErr error
	synctest.Test(t, func(t *testing.T) {
		// Both select channels must belong to the bubble for the wait to be durable.
		original := s.admission
		s.admission = make(chan struct{}, cap(original))
		s.admission <- struct{}{}
		defer func() { s.admission = original }()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := s.Mutate(ctx, scope, m, apply)
			done <- err
		}()
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		admissionErr = <-done
	})
	assertMutationOverloadLog(t, admissionErr, NormalizeStorageError(context.DeadlineExceeded), "writer_admission", "deadline")
	if calls != 0 {
		t.Fatal("callback ran without writer admission")
	}
	ctx, cancel := context.WithCancel(t.Context())
	_, err := s.Mutate(ctx, scope, m, func(ctx context.Context, tx *sql.Tx) (any, error) {
		value, err := apply(ctx, tx)
		if err != nil {
			return nil, err
		}
		cancel()
		return value, ctx.Err()
	})
	cancel()
	assertMutationOverloadLog(t, err, NormalizeStorageError(context.Canceled), "apply", "canceled")
	var changes int
	if err := s.DB().QueryRow(`SELECT (SELECT count(*) FROM metadata WHERE key='mutation-diagnostic-probe')+(SELECT count(*) FROM receipts)+(SELECT count(*) FROM events)`).Scan(&changes); err != nil || changes != 0 || calls != 1 {
		t.Fatal("timed-out transaction partially committed", changes, calls, err)
	}
	first, err := s.Mutate(t.Context(), scope, m, apply)
	if err != nil {
		t.Fatal("same-key recovery failed", err)
	}
	replayed, err := s.Mutate(t.Context(), scope, m, apply)
	if err != nil || !bytes.Equal(first, replayed) || calls != 2 {
		t.Fatal("exact replay changed effect or callback count", string(replayed), calls, err)
	}
	var metadata, receipts, events int
	if err := s.DB().QueryRow(`SELECT (SELECT count(*) FROM metadata WHERE key='mutation-diagnostic-probe'),(SELECT count(*) FROM receipts),(SELECT count(*) FROM events)`).Scan(&metadata, &receipts, &events); err != nil || metadata != 1 || receipts != 1 || events != 1 {
		t.Fatal("recovery/replay changed committed effects", metadata, receipts, events, err)
	}
}

func TestMutationOverloadReportsReturnedCancellationOverRawBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	raw := storageTestCode(5)
	returned := mutationError(ctx, raw)
	err := observeMutationOverload(returned, raw, "apply", time.Second, 0)
	assertMutationOverloadLog(t, err, NormalizeStorageError(context.Canceled), "apply", "canceled")
}

func TestMutationOverloadKeepsProvenBusyAndUnknownCauseDistinct(t *testing.T) {
	s, scope, _ := streamFixture(t)
	for _, tc := range []struct {
		name, cause string
		failure     error
	}{
		{"busy", "sqlite_busy", storageTestCode(5)},
		{"normalized-busy", "sqlite_busy", NormalizeStorageError(storageTestCode(5))},
		{"canceled", "canceled", context.Canceled},
		{"domain", "unknown", Fail("overloaded", "A bounded domain refusal.", 503)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "PRIVATE-operation", Target: "PRIVATE-target", Key: "PRIVATE-" + tc.name}, func(context.Context, *sql.Tx) (any, error) {
				return nil, tc.failure
			})
			assertMutationOverloadLog(t, err, NormalizeStorageError(tc.failure), "apply", tc.cause)
		})
	}
	for _, failure := range []error{Fail("forbidden", "Current access refused.", 403), errors.New("PRIVATE SQL token")} {
		_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "probe", Target: "probe", Key: "not-overloaded"}, func(context.Context, *sql.Tx) (any, error) { return nil, failure })
		var observation *mutationOverload
		if err != failure || errors.As(err, &observation) {
			t.Fatal("non-overload was replaced or annotated", err)
		}
	}
}

type blockedMutationLog struct{ entered, release, written chan struct{} }

func (out blockedMutationLog) Write(b []byte) (int, error) {
	select {
	case out.entered <- struct{}{}:
	default:
	}
	<-out.release
	select {
	case out.written <- struct{}{}:
	default:
	}
	return len(b), nil
}

type requestBoundMutationLog struct {
	entered, written chan string
	release          chan struct{}
	expected         map[string]bool
}

func (out requestBoundMutationLog) Write(b []byte) (int, error) {
	var entry struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(b, &entry) != nil || !out.expected[entry.RequestID] {
		return len(b), nil
	}
	select {
	case out.entered <- entry.RequestID:
	default:
	}
	<-out.release
	select {
	case out.written <- entry.RequestID:
	default:
	}
	return len(b), nil
}

func TestMutationOverloadResponseDoesNotWaitForLogSink(t *testing.T) {
	firstID, secondID, drainID := NewID("request"), NewID("request"), NewID("request")
	out := requestBoundMutationLog{
		entered: make(chan string, 2), written: make(chan string, 2),
		release: make(chan struct{}), expected: map[string]bool{firstID: true, secondID: true, drainID: true},
	}
	prior := mutationOverloadLogger.Writer()
	mutationOverloadLogger.SetOutput(out)
	var release sync.Once
	unblock := func() { release.Do(func() { close(out.release) }) }
	defer func() { unblock(); mutationOverloadLogger.SetOutput(prior) }()
	err := observeMutationOverload(Fail("overloaded", "Paused synthetic sink.", 503), context.Canceled, "apply", time.Second, 0)
	requests := make(chan int, 2)
	call := func(id string) {
		w := httptest.NewRecorder()
		w.Header().Set("X-Request-ID", id)
		WriteError(w, err)
		requests <- w.Code
	}
	go call(firstID)
	select {
	case id := <-out.entered:
		if id != firstID {
			t.Fatal("unexpected diagnostic reached sink", id)
		}
	case <-time.After(time.Second):
		t.Fatal("first request diagnostic did not reach sink")
	}
	// The first log entry is already dequeued and holds the sink. Fill
	// every available slot before exercising one more HTTP error response.
	for range cap(mutationOverloadLogs) {
		select {
		case mutationOverloadLogs <- "synthetic diagnostic queue fill":
		default:
			t.Fatal("diagnostic queue was not initially empty")
		}
	}
	go call(secondID)
	for range 2 {
		select {
		case status := <-requests:
			if status != http.StatusServiceUnavailable {
				t.Fatal(status)
			}
		case <-time.After(time.Second):
			t.Fatal("503 waited for the stalled diagnostic sink")
		}
	}
	unblock()
	barrier, errJSON := json.Marshal(map[string]string{"request_id": drainID})
	if errJSON != nil {
		t.Fatal(errJSON)
	}
	select {
	case mutationOverloadLogs <- string(barrier):
	case <-time.After(time.Second):
		t.Fatal("diagnostic queue did not drain")
	}
	pending := map[string]bool{firstID: true, drainID: true}
	for len(pending) > 0 {
		select {
		case id := <-out.written:
			if !pending[id] {
				t.Fatal("duplicate diagnostic drained through test sink", id)
			}
			delete(pending, id)
		case <-time.After(time.Second):
			t.Fatal("request diagnostics did not drain through test sink", pending)
		}
	}
}
