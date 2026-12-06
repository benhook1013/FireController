package core

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"modernc.org/sqlite"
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

func TestMutationCommitGuardAppliesAtSQLiteDecision(t *testing.T) {
	for _, name := range []string{"deadline before decision", "deadline after decision"} {
		t.Run(name, func(t *testing.T) {
			s, scope, _ := streamFixture(t)
			conn, err := s.writer.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// Keep the cancellation signal independent so the test controls the
			// ordering at SQLite's decision without relying on the timer goroutine.
			ctx := &unpublishedAdmissionDeadline{t.Context(), time.Now().Add(time.Hour)}
			guard := mutationCommitGuard{ctx: ctx}
			calls := 0
			if err := setMutationCommitHook(conn, func() int32 {
				calls++
				if name == "deadline before decision" {
					// The application clock can expire before the timer publishes
					// cancellation, even after database/sql started COMMIT.
					ctx.deadline = time.Now()
				}
				decision := guard.authorize()
				if name == "deadline after decision" {
					ctx.deadline = time.Now()
				}
				return decision
			}); err != nil {
				t.Fatal(err)
			}
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err = tx.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES('guarded-commit','saved')"); err != nil {
				t.Fatal(err)
			}
			err = tx.Commit()
			if calls != 1 {
				t.Fatalf("SQLite commit did not consult the deadline once: calls=%d, err=%v", calls, err)
			}
			if name == "deadline before decision" {
				if err == nil || !errors.Is(guard.veto, context.DeadlineExceeded) || ctx.Err() != nil {
					t.Fatalf("expired commit was not rolled back independently of cancellation: veto=%v, err=%v, ctx=%v", guard.veto, err, ctx.Err())
				}
			} else if err != nil || guard.veto != nil || ctx.Err() != nil || time.Now().Before(ctx.deadline) {
				t.Fatalf("permitted commit did not finish successfully: veto=%v, err=%v, ctx=%v", guard.veto, err, ctx.Err())
			}
			if err := setMutationCommitHook(conn, nil); err != nil {
				t.Fatal(err)
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			want := 0
			if name == "deadline after decision" {
				want = 1
			}
			var count int
			if err := s.DB().QueryRow("SELECT count(*) FROM metadata WHERE key='guarded-commit'").Scan(&count); err != nil || count != want {
				t.Fatalf("incorrect durable outcome: got=%d want=%d err=%v", count, want, err)
			}
			mutation := Mutation{Operation: "deadline.probe", Target: "probe", Key: "after-commit-guard"}
			if _, err := s.Mutate(t.Context(), scope, mutation, func(context.Context, *sql.Tx) (any, error) { return struct{}{}, nil }); err != nil || calls != 1 {
				t.Fatalf("foreground mutation after guarded decision: calls=%d err=%v", calls, err)
			}
			if err := s.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES('guard-reuse','saved')")
				return err
			}); err != nil {
				t.Fatalf("foreground commit guard leaked into background writer reuse: %v", err)
			}
		})
	}
}

// Delay the first real SQLite commit only after database/sql has accepted
// Commit. This leaves the application deadline hook responsible for deciding
// whether the durable effect may commit.
type delayedMutationConnector struct {
	driver       driver.Driver
	dsn          string
	beforeCommit func()
}

func (c delayedMutationConnector) Driver() driver.Driver { return c.driver }

func (c delayedMutationConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return delayedMutationConn{conn, conn.(driver.ExecerContext), conn.(driver.QueryerContext), conn.(driver.ConnBeginTx), conn.(sqlite.HookRegisterer), c.beforeCommit}, nil
}

type delayedMutationConn struct {
	driver.Conn
	driver.ExecerContext
	driver.QueryerContext
	driver.ConnBeginTx
	sqlite.HookRegisterer
	beforeCommit func()
}

func (c delayedMutationConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.ConnBeginTx.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return delayedMutationTx{tx, c.beforeCommit}, nil
}

type delayedMutationTx struct {
	driver.Tx
	beforeCommit func()
}

func (tx delayedMutationTx) Commit() error {
	tx.beforeCommit()
	return tx.Tx.Commit()
}

func TestMutateVetoesExpiredSQLiteCommitAndReusesKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scope, _ := streamFixture(t)
		var seq int
		var name, path string
		if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		original := s.writer
		t.Cleanup(func() { _ = original.Close() })
		u := databaseURL(path)
		u.RawQuery = "_txlock=immediate&_pragma=foreign_keys(1)"
		commits := 0
		var deadline time.Time
		s.writer = sql.OpenDB(delayedMutationConnector{original.Driver(), u.String(), func() {
			commits++
			if commits == 1 {
				time.Sleep(time.Until(deadline))
			}
		}})
		s.writer.SetMaxOpenConns(1)

		m := Mutation{Operation: "deadline.probe", Target: "probe", Key: "late-commit"}
		calls := 0
		apply := func(ctx context.Context, tx *sql.Tx) (any, error) {
			calls++
			deadline, _ = ctx.Deadline()
			_, err := tx.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES('mutation-commit','saved')")
			return struct{}{}, err
		}
		_, err := s.Mutate(t.Context(), scope, m, apply)
		var overload *mutationOverload
		if !errors.As(err, &overload) || overload.stage != "commit" || overload.cause != "deadline" || commits != 1 {
			t.Fatalf("expired commit escaped the SQLite decision guard: commits=%d err=%v", commits, err)
		}
		var effects, receipts int
		inspect := func() {
			t.Helper()
			if err := s.DB().QueryRow("SELECT (SELECT count(*) FROM metadata WHERE key='mutation-commit'), (SELECT count(*) FROM receipts)").Scan(&effects, &receipts); err != nil {
				t.Fatal(err)
			}
		}
		inspect()
		if effects != 0 || receipts != 0 {
			t.Fatalf("veto committed effect=%d receipt=%d", effects, receipts)
		}
		first, err := s.Mutate(t.Context(), scope, m, apply)
		if err != nil {
			t.Fatal(err)
		}
		replayed, err := s.Mutate(t.Context(), scope, m, apply)
		inspect()
		if err != nil || !bytes.Equal(first, replayed) || calls != 2 || commits != 2 || effects != 1 || receipts != 1 {
			t.Fatalf("same-key retry did not commit/replay exactly once: calls=%d commits=%d effects=%d receipts=%d err=%v", calls, commits, effects, receipts, err)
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
		if !errors.As(err, &overload) || overload.stage != "begin" || overload.cause != "deadline" || calls != 0 {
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
