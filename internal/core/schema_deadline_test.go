package core

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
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
					want := context.Canceled
					if deadline {
						want = context.DeadlineExceeded
					}
					if !errors.As(err, &failure) || failure.Code != "overloaded" || !errors.Is(ctx.Err(), want) {
						t.Fatalf("parent termination did not win: %v (context: %v)", err, ctx.Err())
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
