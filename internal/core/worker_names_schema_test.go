package core

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const predecessorWorkerTable = `CREATE TABLE "workers"` + predecessorWorkerColumns

const predecessorWorkerColumns = `(project_id TEXT NOT NULL REFERENCES projects(id),id TEXT NOT NULL,name TEXT NOT NULL,PRIMARY KEY(project_id,id),UNIQUE(project_id,name))`

func TestWorkerNameMigrationPreservesReferences(t *testing.T) {
	for _, tc := range []struct {
		name, corrupt, want string
	}{
		{name: "preserves history"},
		{
			name: "known relationship",
			corrupt: workerRetirementsV1Table + `; INSERT INTO metadata VALUES('schema:worker_retirements','1');
				INSERT INTO worker_retirements
				VALUES('project-a','private-missing-worker','2026-12-01T00:00:00Z','fixture-actor')`,
			want: "table=worker_retirements, parent=workers",
		},
		{
			name: "unknown relationship",
			corrupt: `ALTER TABLE worker_reference RENAME TO "private fixture table";
				UPDATE "private fixture table" SET worker_id='private-missing-worker'`,
			want: "table=unknown, parent=workers",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "firecontroller.sqlite")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			// Build an actual v5 worker table with the old autoindex. The
			// test-only dependent table exercises the SQLite cascade hazard.
			uri := databaseURL(path)
			uri.RawQuery = "mode=rw"
			db, err := sql.Open("sqlite", uri.String())
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range schema {
				if statement == workersV6NameIndex {
					continue
				}
				if statement == workersV6Table {
					statement = predecessorWorkerTable
				}
				if _, err := db.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			for _, statement := range ConnectorCredentialSchemaSQL() {
				if _, err := db.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(`INSERT INTO metadata VALUES ('instance_id','instance-test'),('signing_key',?);
				INSERT INTO projects VALUES('project-a','A',1,'owner/a');
				INSERT INTO workers VALUES('project-a','worker-old','Gameplay');
				INSERT INTO credentials VALUES('connector-old','principal-old','fixture-token-hash',0,0);
				INSERT INTO grants VALUES('connector-old','project-a',1,0);
				INSERT INTO connector_credentials VALUES('connector-old','project-a','worker-old');
				CREATE TABLE worker_reference(project_id TEXT, worker_id TEXT, FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id) ON DELETE CASCADE);
				INSERT INTO worker_reference VALUES('project-a','worker-old');
				CREATE TRIGGER verify_worker_reference BEFORE INSERT ON worker_reference
					WHEN NOT EXISTS (SELECT 1 FROM workers WHERE id=NEW.worker_id)
					BEGIN SELECT RAISE(ABORT,'missing worker'); END;
				PRAGMA user_version=5`, strings.Repeat("ab", 32)); err != nil {
				t.Fatal(err)
			}
			if tc.corrupt != "" {
				if _, err := db.Exec(tc.corrupt); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := Open(t.Context(), dir)
			if tc.corrupt != "" {
				if err == nil {
					store.Close()
					t.Fatal("migration accepted a reference with no worker")
				}
				var schemaErr *Error
				if !errors.As(err, &schemaErr) || schemaErr.Code != "schema_invalid" || schemaErr.Status != 500 ||
					schemaErr.Message != "Worker name migration would leave an invalid retained reference. ("+tc.want+")" {
					t.Fatalf("expected worker migration foreign-key refusal, got %v", err)
				}
				db, err = sql.Open("sqlite", uri.String())
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				var version int
				var name string
				if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 5 {
					t.Fatalf("failed migration changed schema version: %d %v", version, err)
				}
				if err := db.QueryRow(`SELECT name FROM workers WHERE id='worker-old'`).Scan(&name); err != nil || name != "Gameplay" {
					t.Fatalf("failed migration changed original worker: %q %v", name, err)
				}
				var definition string
				if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='workers'`).Scan(&definition); err != nil || definition != predecessorWorkerTable {
					t.Fatalf("failed migration changed original v5 schema: %q %v", definition, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			var id, name string
			if err := store.DB().QueryRow(`SELECT r.worker_id,w.name FROM worker_reference r JOIN workers w ON (w.project_id,w.id)=(r.project_id,r.worker_id)`).Scan(&id, &name); err != nil || id != "worker-old" || name != "Gameplay" {
				t.Fatalf("retained worker or reference changed: %q %q %v", id, name, err)
			}
			if err := store.DB().QueryRow(`SELECT c.worker_id,w.name FROM connector_credentials c JOIN workers w ON (w.project_id,w.id)=(c.project_id,c.worker_id) WHERE c.credential_id='connector-old'`).Scan(&id, &name); err != nil || id != "worker-old" || name != "Gameplay" {
				t.Fatalf("existing v5 connector binding no longer resolves: %q %q %v", id, name, err)
			}
			var version, foreignKeys int
			if err := store.writer.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 6 {
				t.Fatalf("wrong upgraded schema version: %d %v", version, err)
			}
			if err := store.writer.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
				t.Fatalf("writer foreign keys were not restored: %d %v", foreignKeys, err)
			}
			if _, err := store.writer.Exec(`INSERT INTO worker_retirements VALUES('project-a','worker-old','2026-11-01T00:00:00Z','synthetic-actor')`); err != nil {
				t.Fatal(err)
			}
			if _, err := store.writer.Exec(`INSERT INTO workers VALUES('project-a','worker-new','Gameplay')`); err != nil {
				t.Fatalf("obsolete worker name uniqueness survived migration: %v", err)
			}
			if _, err := store.writer.Exec(`INSERT INTO worker_reference VALUES('project-a','missing')`); err == nil || !strings.Contains(err.Error(), "missing worker") {
				t.Fatalf("dependent trigger stopped referencing workers: %v", err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			var retained int
			if err := reopened.DB().QueryRow(`SELECT count(*) FROM workers WHERE project_id='project-a' AND name='Gameplay' AND id IN ('worker-old','worker-new')`).Scan(&retained); err != nil || retained != 2 {
				t.Fatalf("restart did not preserve both worker identities: %d %v", retained, err)
			}
		})
	}
}

func TestWorkerSchemaV6RejectsObsoleteUniqueNameIndexOnStartup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	store, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec("CREATE UNIQUE INDEX obsolete_worker_names ON workers(project_id,name)"); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), dir)
	if reopened != nil {
		reopened.Close()
	}
	browserCoreCode(t, err, "schema_invalid")
}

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
