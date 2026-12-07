package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"modernc.org/sqlite"
)

func TestSchemaMigrationAdmissionOutlivesOrdinaryWriteBudget(t *testing.T) {
	synctest.Test(t, testSchemaMigrationAdmissionOutlivesOrdinaryWriteBudget)
}

func testSchemaMigrationAdmissionOutlivesOrdinaryWriteBudget(t *testing.T) {
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	// One real Store admission slot models startup maintenance already in
	// progress. No expensive SQL or external database lock is required.
	s.admission <- struct{}{}
	var once sync.Once
	release := func() { once.Do(func() { <-s.admission }) }
	defer release()
	migration := make(chan error, 1)
	go func() {
		migration <- s.EnsureSchema(ctx, "deadline_probe", []string{
			"CREATE TABLE schema_deadline_probe(value TEXT NOT NULL)",
			"INSERT INTO schema_deadline_probe VALUES('committed')",
		})
	}()
	// The held admission slot makes the migration durably blocked.
	synctest.Wait()

	type outcome struct {
		err     error
		elapsed time.Duration
	}
	ordinary := make(chan outcome, 2)
	entered := make(chan struct{}, 2)
	go func() {
		start := time.Now()
		err := s.BackgroundWrite(ctx, func(context.Context, *sql.Tx) error {
			entered <- struct{}{}
			return nil
		})
		ordinary <- outcome{err, time.Since(start)}
	}()
	go func() {
		start := time.Now()
		_, err := s.Mutate(ctx, Scope{}, Mutation{Key: "deadline-probe", Operation: "probe", Target: "probe"}, func(context.Context, *sql.Tx) (any, error) {
			entered <- struct{}{}
			return nil, nil
		})
		ordinary <- outcome{err, time.Since(start)}
	}()
	for range 2 {
		select {
		case result := <-ordinary:
			var failure *Error
			if !errors.As(result.err, &failure) || failure.Code != "overloaded" {
				t.Fatalf("queued ordinary write did not retain its deadline: %v", result.err)
			}
			if result.elapsed != 2*time.Second {
				t.Fatalf("ordinary write deadline changed from two seconds: %v", result.elapsed)
			}
		case <-time.After(3500 * time.Millisecond):
			t.Fatal("ordinary write was given the startup migration budget")
		}
	}
	select {
	case <-entered:
		t.Fatal("an ordinary callback ran without admission")
	default:
	}
	time.Sleep(time.Millisecond) // step beyond the ordinary admission boundary
	synctest.Wait()
	select {
	case err := <-migration:
		t.Fatalf("startup migration exhausted the ordinary write budget: %v", err)
	default:
	}
	release()
	select {
	case err := <-migration:
		if err != nil {
			t.Fatalf("startup migration did not commit after admission: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("startup migration did not release admission and complete")
	}
	var value, version string
	if err := s.DB().QueryRow("SELECT value FROM schema_deadline_probe").Scan(&value); err != nil || value != "committed" {
		t.Fatalf("migration SQL was not committed: %q, %v", value, err)
	}
	if err := s.DB().QueryRow("SELECT value FROM metadata WHERE key='schema:deadline_probe'").Scan(&version); err != nil || version != "1" {
		t.Fatalf("migration version was not committed atomically: %q, %v", version, err)
	}
	if err := s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE schema_deadline_probe SET value='written after migration'")
		return err
	}); err != nil {
		t.Fatalf("successful startup migration did not release writer admission: %v", err)
	}
}

func TestSchemaMigrationOwnsUnsignaledParentDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(t.Context(), filepath.Join(t.TempDir(), "private"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.admission <- struct{}{}
		defer func() { <-s.admission }()
		start := time.Now()
		parent := unpublishedAdmissionDeadline{t.Context(), start.Add(time.Second)}
		err = s.EnsureSchemaWithCompatibility(parent, "deadline_probe", [][]string{{"SELECT 1"}},
			func(context.Context, *sql.Conn, int) error {
				t.Fatal("expired migration entered compatibility")
				return nil
			}, nil)
		browserCoreCode(t, err, "overloaded")
		if parent.Err() != nil || time.Since(start) != time.Second {
			t.Fatalf("migration did not enforce its own earlier timer: parent=%v elapsed=%v", parent.Err(), time.Since(start))
		}
	})
}

func TestSchemaMigrationParentCancellationReleasesAdmission(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		name := "cancel"
		if deadline {
			name = "deadline"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := Open(context.Background(), filepath.Join(t.TempDir(), "private"))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				// Occupy the single real writer connection, so EnsureSchema takes
				// admission and waits without publishing any DDL or version metadata.
				conn, err := s.writer.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				ctx, cancel := context.WithCancel(context.Background())
				if deadline {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
				}
				defer cancel()
				statements := []string{"CREATE TABLE canceled_schema_probe(value TEXT)", "INSERT INTO canceled_schema_probe VALUES('retained')"}
				initialWaitCount := s.writer.Stats().WaitCount
				migration := make(chan error, 1)
				go func() {
					migration <- s.EnsureSchema(ctx, "canceled_probe", statements)
				}()
				// The synthetic clock cannot move during Wait. Verify the actual
				// database/sql pool wait, which occurs after admission, before
				// releasing the migration by either parent cancellation mechanism.
				synctest.Wait()
				if s.writer.Stats().WaitCount <= initialWaitCount || ctx.Err() != nil {
					t.Fatal("migration did not reach the writer connection wait before parent termination")
				}
				if len(s.admission) != cap(s.admission) {
					t.Fatal("migration released admission while waiting for the writer")
				}
				if deadline {
					time.Sleep(49 * time.Millisecond)
					synctest.Wait()
					select {
					case err := <-migration:
						t.Fatalf("migration returned before its parent deadline: %v", err)
					default:
					}
					time.Sleep(time.Millisecond)
				} else {
					cancel()
				}
				select {
				case err := <-migration:
					var failure *Error
					var overload *classifiedStorageOverload
					wantCause := classifyStorageOverload(context.Canceled)
					if deadline {
						// The migration timer can fire before the parent's timer.
						wantCause = classifyStorageOverload(context.DeadlineExceeded)
					}
					if !errors.As(err, &failure) || failure.Code != "overloaded" ||
						!errors.As(err, &overload) || overload.cause != wantCause {
						t.Fatalf("parent bound did not end the migration: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("startup migration ignored its earlier parent termination")
				}
				var published int
				if err := s.DB().QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='canceled_schema_probe'").Scan(&published); err != nil || published != 0 {
					t.Fatalf("canceled migration published DDL: %d, %v", published, err)
				}
				if err := s.DB().QueryRow("SELECT count(*) FROM metadata WHERE key='schema:canceled_probe'").Scan(&published); err != nil || published != 0 {
					t.Fatalf("canceled migration published its version: %d, %v", published, err)
				}
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
				retry, stop := context.WithTimeout(context.Background(), time.Second)
				defer stop()
				if err := s.EnsureSchema(retry, "canceled_probe", statements); err != nil {
					t.Fatalf("canceled migration retained admission or blocked a safe retry: %v", err)
				}
				var value, version string
				if err := s.DB().QueryRow("SELECT value FROM canceled_schema_probe").Scan(&value); err != nil || value != "retained" {
					t.Fatalf("retry did not commit its SQL: %q, %v", value, err)
				}
				if err := s.DB().QueryRow("SELECT value FROM metadata WHERE key='schema:canceled_probe'").Scan(&version); err != nil || version != "1" {
					t.Fatalf("retry did not commit its version: %q, %v", version, err)
				}
			})
		})
	}
}

func TestSchemaMigrationTimeoutRollsBackDDLAndVersionAfterWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const domain = "timeout_after_writes"
		s, err := Open(t.Context(), filepath.Join(t.TempDir(), "private"), WithSchemaMigrationTimeout(50*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		migrations := [][]string{{"CREATE TABLE timeout_after_writes(value TEXT)", "INSERT INTO timeout_after_writes VALUES('written')"}}
		parent, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		started := time.Now()
		err = s.EnsureSchemaWithBackfill(parent, domain, migrations, func(ctx context.Context, conn *sql.Conn) error {
			var value, version string
			if err := conn.QueryRowContext(ctx, "SELECT value FROM timeout_after_writes").Scan(&value); err != nil || value != "written" {
				t.Fatalf("migration did not reach the staged write: %q %v", value, err)
			}
			if err := conn.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='schema:timeout_after_writes'").Scan(&version); err != nil || version != "1" {
				t.Fatalf("migration did not reach the staged version: %q %v", version, err)
			}
			<-ctx.Done()
			return ctx.Err()
		})
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "schema_migration_timeout" {
			t.Fatalf("migration did not report an exclusive startup timeout: %v", err)
		}
		if elapsed := time.Since(started); elapsed != 50*time.Millisecond {
			t.Fatalf("migration returned after %s, want the configured 50ms budget", elapsed)
		}
		var count int
		if err := s.DB().QueryRowContext(t.Context(), `SELECT
			(SELECT count(*) FROM sqlite_schema WHERE name='timeout_after_writes') +
			(SELECT count(*) FROM metadata WHERE key='schema:timeout_after_writes')`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("timed-out migration published DDL or its version: %d %v", count, err)
		}
		if err := s.EnsureSchema(t.Context(), domain, migrations...); err != nil {
			t.Fatalf("clean retry failed: %v", err)
		}
		var value, version string
		if err := s.DB().QueryRowContext(t.Context(), `SELECT value,
			(SELECT value FROM metadata WHERE key='schema:timeout_after_writes')
			FROM timeout_after_writes`).Scan(&value, &version); err != nil || value != "written" || version != "1" {
			t.Fatalf("retry did not commit its row and version: %q %q %v", value, version, err)
		}
	})
}
func TestBaseSchemaCommitHonorsCancellationBeforeCommit(t *testing.T) {
	s := schemaBackfillStore(t)
	ctx := t.Context()
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE; CREATE TABLE base_schema_commit_probe(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	var failure *Error
	if err := commitBaseSchema(cancelled, conn); !errors.As(err, &failure) || failure.Code != "overloaded" {
		t.Fatalf("base schema commit did not honor cancellation: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	var table bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='base_schema_commit_probe')").Scan(&table); err != nil || table {
		t.Fatalf("canceled base schema write was retained: exists=%t error=%v", table, err)
	}
}

func TestSchemaBackfillPreservesClassifiedCancellation(t *testing.T) {
	s := schemaBackfillStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := s.EnsureSchemaWithBackfill(ctx, "backfill_probe", schemaBackfillMigrations(), func(ctx context.Context, _ *sql.Conn) error {
		cancel()
		return storageError(ctx.Err())
	})
	var failure *Error
	var classified *classifiedStorageOverload
	if !errors.As(err, &failure) || failure.Code != "overloaded" ||
		!errors.As(err, &classified) || classified.cause != classifyStorageOverload(context.Canceled) {
		t.Fatalf("classified cancellation was lost: %v", err)
	}
	assertSchemaBackfillRolledBack(t, s, false)
}

type schemaCommitReturnConnector struct {
	driver        driver.Driver
	dsn           string
	beforeExec    func(context.Context, string) error
	afterCommit   func(context.Context) error
	afterBegin    func() error
	observeCommit func(int32)
}

func (c schemaCommitReturnConnector) Driver() driver.Driver { return c.driver }

func (c schemaCommitReturnConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return schemaCommitReturnConn{conn, conn.(driver.ExecerContext), conn.(driver.QueryerContext), conn.(sqlite.HookRegisterer), c.beforeExec, c.afterCommit, c.afterBegin, c.observeCommit}, nil
}

type schemaCommitReturnConn struct {
	driver.Conn
	driver.ExecerContext
	driver.QueryerContext
	sqlite.HookRegisterer
	beforeExec    func(context.Context, string) error
	afterCommit   func(context.Context) error
	afterBegin    func() error
	observeCommit func(int32)
}

func (c schemaCommitReturnConn) ExecContext(ctx context.Context, sql string, args []driver.NamedValue) (driver.Result, error) {
	if c.beforeExec != nil {
		if err := c.beforeExec(ctx, sql); err != nil {
			return nil, err
		}
	}
	result, err := c.ExecerContext.ExecContext(ctx, sql, args)
	if err == nil && sql == "BEGIN EXCLUSIVE" && c.afterBegin != nil {
		err = c.afterBegin()
	}
	if err == nil && sql == "COMMIT" && c.afterCommit != nil {
		err = c.afterCommit(ctx)
	}
	return result, err
}

func (c schemaCommitReturnConn) RegisterCommitHook(hook sqlite.CommitHookFn) {
	if hook == nil || c.observeCommit == nil {
		c.HookRegisterer.RegisterCommitHook(hook)
		return
	}
	c.HookRegisterer.RegisterCommitHook(func() int32 {
		decision := hook()
		c.observeCommit(decision)
		return decision
	})
}
func TestSchemaMigrationPreservesSuccessWhenDeadlineExpiresAfterCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := schemaBackfillStore(t)
		parent, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		var seq int
		var name, path string
		if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		original := s.writer
		t.Cleanup(func() { _ = original.Close() })
		commits := 0
		u := databaseURL(path)
		u.RawQuery = "_txlock=immediate&_pragma=foreign_keys(1)"
		s.writer = sql.OpenDB(schemaCommitReturnConnector{driver: original.Driver(), dsn: u.String(), afterCommit: func(driverCtx context.Context) error {
			commits++
			<-parent.Done()
			// A real SQLite COMMIT already succeeded. Its driver context
			// must still be live even though the parent budget is gone.
			if err := driverCtx.Err(); err != nil {
				t.Errorf("COMMIT used a canceled driver context: %v", err)
			}
			return nil
		}})
		s.writer.SetMaxOpenConns(1)
		if err := s.EnsureSchema(parent, "late_success", []string{"CREATE TABLE late_success(value TEXT)", "INSERT INTO late_success VALUES('committed')"}); err != nil {
			t.Fatalf("successful migration was reported as failed: %v", err)
		}
		if commits != 1 || !errors.Is(parent.Err(), context.DeadlineExceeded) {
			t.Fatalf("missing late-deadline observation: commits=%d parent=%v", commits, parent.Err())
		}
		var value, version string
		if err := s.DB().QueryRowContext(t.Context(), "SELECT value,(SELECT value FROM metadata WHERE key='schema:late_success') FROM late_success").Scan(&value, &version); err != nil || value != "committed" || version != "1" {
			t.Fatalf("migration data and version not both retained: %q %q %v", value, version, err)
		}
	})
}

// Use the real SQLite hook after the driver has accepted COMMIT. Delaying
// the clock or canceling before the forwarding seam cannot be caught by
// the pre-COMMIT check alone.
func TestBaseSchemaCommitVetoesUnpublishedDeadlineAtSQLiteDecision(t *testing.T) {
	s := schemaBackfillStore(t)
	defer s.Close()
	clock := &unpublishedAdmissionDeadline{t.Context(), time.Now().Add(time.Hour)}
	var seq int
	var name, path string
	if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	original := s.writer
	defer original.Close()
	u := databaseURL(path)
	u.RawQuery = "_txlock=immediate&_pragma=foreign_keys(1)"
	var vetoes int
	s.writer = sql.OpenDB(schemaCommitReturnConnector{
		driver: original.Driver(), dsn: u.String(),
		beforeExec: func(_ context.Context, sql string) error {
			if sql == "COMMIT" {
				clock.deadline = time.Now()
			}
			return nil
		},
		observeCommit: func(decision int32) {
			if decision != 0 {
				vetoes++
			}
		},
	})
	conn, err := s.writer.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN EXCLUSIVE; CREATE TABLE unpublished_schema_commit(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	err = commitBaseSchema(clock, conn)
	var refused *schemaCommitRefusal
	if !errors.As(err, &refused) || !refused.rolledBack || !errors.Is(refused.cause, context.DeadlineExceeded) || clock.Err() != nil || vetoes != 1 {
		t.Fatalf("did not veto the native commit with deadline signal unpublished: %v vetoes=%d", err, vetoes)
	}
	var present bool
	if err := s.DB().QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='unpublished_schema_commit')").Scan(&present); err != nil || present {
		t.Fatal("veto did not roll back", present, err)
	}
}

func TestSchemaMigrationReportsNativeDeadlineVetoAsConfirmedRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := schemaBackfillStore(t)
		defer s.Close()
		parent, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		var seq int
		var name, path string
		if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		original := s.writer
		defer original.Close()
		u := databaseURL(path)
		u.RawQuery = "_txlock=immediate&_pragma=foreign_keys(1)"
		var commits, vetoes, rollbacks int
		s.writer = sql.OpenDB(schemaCommitReturnConnector{
			driver: original.Driver(), dsn: u.String(),
			beforeExec: func(_ context.Context, sql string) error {
				switch sql {
				case "COMMIT":
					commits++
					if commits == 1 {
						<-parent.Done()
					}
				case "ROLLBACK":
					rollbacks++
				}
				return nil
			},
			observeCommit: func(decision int32) {
				if decision != 0 {
					vetoes++
				}
			},
		})
		s.writer.SetMaxOpenConns(1)
		statements := []string{"CREATE TABLE confirmed_veto(id INTEGER)"}
		err := s.EnsureSchema(parent, "confirmed_veto", statements)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "schema_migration_timeout" || !strings.Contains(failure.Message, "was rolled back") || vetoes != 1 || rollbacks != 0 {
			t.Fatalf("failed to classify native rollback: %v vetoes=%d explicit rollbacks=%d", err, vetoes, rollbacks)
		}
		var count int
		query := `SELECT (SELECT count(*) FROM sqlite_schema WHERE name='confirmed_veto')+
 (SELECT count(*) FROM metadata WHERE key='schema:confirmed_veto')`
		if err := s.DB().QueryRow(query).Scan(&count); err != nil || count != 0 {
			t.Fatal("forbidden commit persisted staged schema or stamp", count, err)
		}
		if err := s.EnsureSchema(t.Context(), "confirmed_veto", statements); err != nil {
			t.Fatal("clean retry on same writer failed", err)
		}
		if err := s.DB().QueryRow(query).Scan(&count); err != nil || count != 2 || commits != 2 || vetoes != 1 {
			t.Fatal("retry did not publish exactly once", count, commits, vetoes, err)
		}
	})
}

func TestSchemaMigrationTimeoutRecognizesNativeTransactionRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const domain = "native_rollback"
		s := schemaBackfillStore(t)
		defer s.Close()

		parent, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		migrations := [][]string{{"CREATE TABLE native_rollback(id INTEGER UNIQUE ON CONFLICT ROLLBACK)", "INSERT INTO native_rollback VALUES(1)"}}
		err := s.EnsureSchemaWithBackfill(parent, domain, migrations, func(ctx context.Context, conn *sql.Conn) error {
			// A local constraint refusal exercises the same SQLite rollback
			// hook without depending on when an interrupt reaches a statement.
			if _, err := conn.ExecContext(ctx, "INSERT INTO native_rollback VALUES(1)"); err == nil {
				t.Fatal("native rollback fixture did not hit its constraint")
			}
			<-ctx.Done()
			return ctx.Err()
		})
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "schema_migration_timeout" || !strings.Contains(failure.Message, "was rolled back") {
			t.Fatalf("migration did not confirm SQLite's rollback: %v", err)
		}
		var count int
		query := `SELECT (SELECT count(*) FROM sqlite_schema WHERE name='native_rollback')+
			(SELECT count(*) FROM metadata WHERE key='schema:native_rollback')`
		if err := s.DB().QueryRow(query).Scan(&count); err != nil || count != 0 {
			t.Fatal("native rollback persisted staged schema or stamp", count, err)
		}
		if err := s.EnsureSchema(t.Context(), domain, migrations...); err != nil {
			t.Fatal("clean retry on same writer failed", err)
		}
	})
}

type schemaBeginFailureConnector struct {
	schemaCommitReturnConnector
	connections *int
}

func (c schemaBeginFailureConnector) Connect(ctx context.Context) (driver.Conn, error) {
	(*c.connections)++
	return c.schemaCommitReturnConnector.Connect(ctx)
}

func TestSchemaMigrationDiscardsConnectionOnInterruptedBegin(t *testing.T) {
	s := schemaBackfillStore(t)
	var seq int
	var name, path string
	if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	original := s.writer
	defer original.Close()
	u := databaseURL(path)
	u.RawQuery = "_txlock=immediate&_pragma=foreign_keys(1)"
	var attempts, connections int
	s.writer = sql.OpenDB(schemaBeginFailureConnector{
		schemaCommitReturnConnector: schemaCommitReturnConnector{
			driver: original.Driver(), dsn: u.String(),
			afterBegin: func() error {
				attempts++
				if attempts == 1 {
					// The native BEGIN already acquired the exclusive transaction.
					return context.Canceled
				}
				return nil
			},
		},
		connections: &connections,
	})
	s.writer.SetMaxOpenConns(1)
	definition := []string{"CREATE TABLE schema_safe_retry(value TEXT)"}
	var refusal *Error
	if err := s.EnsureSchema(t.Context(), "safe_retry", definition); !errors.As(err, &refusal) || refusal.Code != "overloaded" {
		t.Fatalf("first BEGIN did not retain its cancellation classification: %v", err)
	}
	if err := s.EnsureSchema(t.Context(), "safe_retry", definition); err != nil || attempts != 2 || connections != 2 {
		t.Fatalf("uncertain connection was not replaced: %v, attempts=%d connections=%d", err, attempts, connections)
	}
}

func TestSchemaMigrationDiscardsConnectionWhenRollbackUnconfirmed(t *testing.T) {
	s := schemaBackfillStore(t)
	var seq int
	var name, path string
	if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	original := s.writer
	defer original.Close()
	u := databaseURL(path)
	u.RawQuery = "_txlock=immediate&_pragma=foreign_keys(1)"
	var connections, rollbacks int
	s.writer = sql.OpenDB(schemaBeginFailureConnector{
		schemaCommitReturnConnector: schemaCommitReturnConnector{
			driver: original.Driver(), dsn: u.String(),
			beforeExec: func(_ context.Context, statement string) error {
				if statement == "ROLLBACK" {
					rollbacks++
					return errors.New("synthetic connection refused rollback")
				}
				return nil
			},
		},
		connections: &connections,
	})
	s.writer.SetMaxOpenConns(1)
	const domain = "rollback_retry"
	definition := [][]string{{"CREATE TABLE rollback_retry(value TEXT)"}}
	staged := Fail("test_refusal", "Stop startup before commit.", 500)
	err := s.EnsureSchemaWithBackfill(t.Context(), domain, definition, func(context.Context, *sql.Conn) error {
		return staged
	})
	if !errors.Is(err, staged) || rollbacks != 1 {
		t.Fatalf("startup did not preserve the triggering failure: %v, rollbacks=%d", err, rollbacks)
	}
	// Inspect the protected database before retrying: disposing the connection
	// must leave neither the staged DDL nor its version stamp visible.
	var count int
	query := `SELECT (SELECT count(*) FROM sqlite_schema WHERE name='rollback_retry')+
		(SELECT count(*) FROM metadata WHERE key='schema:rollback_retry')`
	if err := s.DB().QueryRow(query).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed migration published schema or stamp: count=%d err=%v", count, err)
	}
	if err := s.EnsureSchema(t.Context(), domain, definition...); err != nil || connections != 2 {
		t.Fatalf("clean retry did not use a replacement connection: %v, connections=%d", err, connections)
	}
	if err := s.DB().QueryRow(query).Scan(&count); err != nil || count != 2 {
		t.Fatalf("successful migration did not publish schema and stamp: count=%d err=%v", count, err)
	}
}

func TestPostCommitWALProbeReportsInterruptedStartupWithoutLosingSchema(t *testing.T) {
	ctx := t.Context()
	uri := databaseURL(filepath.Join(t.TempDir(), "startup.sqlite"))
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE; CREATE TABLE schema_probe (id INTEGER); PRAGMA user_version=6"); err != nil {
		t.Fatal(err)
	}
	if err := commitBaseSchema(ctx, conn); err != nil {
		t.Fatal(err)
	}

	for _, interrupted := range []struct {
		ctx  context.Context
		kind string
	}{
		{func() context.Context { c, cancel := context.WithCancel(ctx); cancel(); return c }(), "canceled"},
		{func() context.Context { c, cancel := context.WithTimeout(ctx, 0); cancel(); return c }(), "deadline"},
		{previewAdvertisedDeadline{Context: ctx, deadline: time.Now().Add(-time.Second)}, "deadline"},
	} {
		err = enableDurableWALAfterBaseCommit(interrupted.ctx, conn)
		var failure *classifiedStorageOverload
		if !errors.As(err, &failure) || failure.cause != interrupted.kind || !strings.Contains(err.Error(), "was committed, but startup was interrupted") {
			t.Fatalf("%s: got %v; want committed-but-interrupted startup", interrupted.kind, err)
		}
	}
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 6 {
		t.Fatalf("committed schema version = %d, %v", version, err)
	}
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("cancelled WAL probe changed journal mode: %q, %v", mode, err)
	}
	if err := enableDurableWALAfterBaseCommit(ctx, conn); err != nil {
		t.Fatalf("retry WAL probe: %v", err)
	}
}

func TestPostCommitWALProbePreservesGenuineStorageFailure(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = enableDurableWALAfterBaseCommit(ctx, conn)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "storage_unavailable" ||
		!strings.Contains(err.Error(), "cannot enable durable WAL storage") {
		t.Fatalf("got %v; want genuine WAL failure", err)
	}
}
