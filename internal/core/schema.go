package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strconv"
	"time"

	"modernc.org/sqlite"
)

// DefaultSchemaMigrationTimeout bounds each startup domain migration, which can
// rewrite retained history before serving. Live writes retain a separate budget.
const DefaultSchemaMigrationTimeout = 30 * time.Second

// ValidateSchemaMigrationTimeout lets operators reject invalid configuration
// before filesystem access. Each domain gets its own positive, bounded budget.
func ValidateSchemaMigrationTimeout(timeout time.Duration) error {
	if timeout <= 0 || timeout > 24*time.Hour {
		return Fail("configuration_invalid", "Use a positive --schema-migration-timeout of at most 24h.", 500)
	}
	return nil
}

// EnsureSchema applies ordered, repository-owned domain migrations at exclusive
// startup, before serving. Each statement group advances one schema version.
// Previously unversioned domains begin at version zero. Never use client input.
func (s *Store) EnsureSchema(ctx context.Context, domain string, migrations ...[]string) error {
	return s.EnsureSchemaWithBackfill(ctx, domain, migrations, nil)
}

// EnsureSchemaWithBackfill applies the same exclusive startup migrations as
// EnsureSchema, then runs backfill on that connection before committing. The
// callback runs only when at least one migration is required and shares the
// migration deadline and atomic rollback, including schema version metadata.
// Work must honor the context and use bounded batches, with no filesystem, network or
// provider calls, and must not commit or roll back the connection itself.
func (s *Store) EnsureSchemaWithBackfill(ctx context.Context, domain string, migrations [][]string, backfill func(context.Context, *sql.Conn) error) error {
	return s.EnsureSchemaWithCompatibility(ctx, domain, migrations, nil, backfill)
}

// EnsureSchemaWithCompatibility runs a repository-owned predecessor check before
// pending migrations, inside the same exclusive transaction and deadline. The
// callback receives the retained numeric version and may repair only recognized
// historical layouts. It must not change version metadata, commit, roll back,
// or perform external I/O. It also runs for current versions to reject ambiguous
// layouts rather than silently treating their version stamp as sufficient proof.
func (s *Store) EnsureSchemaWithCompatibility(ctx context.Context, domain string, migrations [][]string, compatibility func(context.Context, *sql.Conn, int) error, backfill func(context.Context, *sql.Conn) error) (resultErr error) {
	if domain == "" || len(migrations) == 0 {
		return Fail("schema_invalid", "A domain schema requires an identity and migrations.", 500)
	}
	deadline := time.Now().Add(s.schemaMigrationTimeout)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	// Own the earlier timer even if the parent has not signaled cancellation.
	ctx, cancel := context.WithDeadline(mutationDeadlineParent{ctx}, deadline)
	defer cancel()
	select {
	case s.admission <- struct{}{}:
		defer func() { <-s.admission }()
	case <-ctx.Done():
		return storageError(ctx.Err())
	}
	if err := mutationDeadlineError(ctx, time.Now()); err != nil {
		return storageError(err)
	}
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return storageError(err)
	}
	defer conn.Close()
	// SQLite may roll back the whole transaction itself when an interrupted
	// write aborts. Observe that on this connection instead of assuming that
	// an explicit ROLLBACK error leaves the transaction outcome unknown.
	nativeRollback := false
	if err = setSchemaRollbackHook(conn, func() { nativeRollback = true }); err != nil {
		return err
	}
	defer setSchemaRollbackHook(conn, nil)
	if err = mutationDeadlineError(ctx, time.Now()); err != nil {
		return storageError(err)
	}
	if _, err = conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// The driver can report cancellation after SQLite executed BEGIN.
			// Closing an untracked sql.Conn alone would return it to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		return storageError(err)
	}
	committed := false
	defer func() {
		if !committed {
			var refusal *schemaCommitRefusal
			timedOut := classifyStorageOverload(resultErr) == "deadline"
			knownRollback := nativeRollback
			if errors.As(resultErr, &refusal) {
				timedOut = errors.Is(refusal.cause, context.DeadlineExceeded)
				knownRollback = knownRollback || refusal.rolledBack
			}
			var rollbackErr error
			if !knownRollback {
				_, rollbackErr = conn.ExecContext(context.Background(), "ROLLBACK")
				if rollbackErr != nil && !nativeRollback {
					// The SQL transaction is not owned by database/sql. Do not
					// put this connection back in the pool without rollback proof.
					_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				}
			}
			// Admission and lock contention retain the ordinary overload error.
			// Once exclusive startup work began, an expired deadline instead
			// needs operator investigation before another startup attempt.
			// Classify the failed operation, not the clock during cleanup:
			// a compatibility refusal remains actionable after expiry.
			if timedOut {
				message := "Startup schema migration exceeded its deadline and was rolled back; operator investigation is required before restarting."
				if rollbackErr != nil && !nativeRollback {
					message = "Startup schema migration exceeded its deadline and rollback could not be confirmed; operator investigation is required before restarting."
				}
				resultErr = Fail("schema_migration_timeout", message, 500)
			}
		}
	}()
	// Repository-owned callbacks may handle a statement refusal themselves.
	// Once SQLite has rolled back, no further schema work can use this
	// connection's original transaction, even if the callback returned nil.
	checkTransaction := func() error {
		if !nativeRollback {
			return nil
		}
		if err := mutationDeadlineError(ctx, time.Now()); err != nil {
			return storageError(err)
		}
		return Fail("storage_unavailable", "SQLite rolled back the startup schema transaction before it could commit.", 500)
	}
	key := "schema:" + domain
	version, err := readDomainSchemaVersion(ctx, conn, key, len(migrations))
	if err != nil {
		return err
	}
	if compatibility != nil {
		if err = mutationDeadlineError(ctx, time.Now()); err != nil {
			return storageError(err)
		}
		if err = compatibility(ctx, conn, version); err != nil {
			return NormalizeStorageError(err)
		}
	}
	if err = checkTransaction(); err != nil {
		return err
	}
	needsBackfill := version < len(migrations)
	for _, migration := range migrations[version:] {
		for _, statement := range migration {
			if _, err = conn.ExecContext(ctx, statement); err != nil {
				return storageError(err)
			}
		}
		version++
		if _, err = conn.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, strconv.Itoa(version)); err != nil {
			return storageError(err)
		}
	}
	if needsBackfill && backfill != nil {
		if err = backfill(ctx, conn); err != nil {
			return NormalizeStorageError(err)
		}
	}
	if err = checkTransaction(); err != nil {
		return err
	}
	if err = commitBaseSchema(ctx, conn); err != nil {
		return err
	}
	committed = true
	return nil
}

// readDomainSchemaVersion checks a retained version in the transaction where
// the caller will use it. A missing stamp denotes an uninstalled domain.
func readDomainSchemaVersion(ctx context.Context, conn *sql.Conn, key string, maximum int) (int, error) {
	var raw string
	err := conn.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, storageError(err)
	}
	version, err := strconv.Atoi(raw)
	if err != nil || version < 1 || strconv.Itoa(version) != raw {
		return 0, Fail("schema_invalid", "Domain schema version metadata is invalid.", 500)
	}
	if version > maximum {
		return 0, Fail("schema_unsupported", "A domain schema is newer than this service; use a compatible binary.", 500)
	}
	return version, nil
}

func setSchemaRollbackHook(conn *sql.Conn, hook sqlite.RollbackHookFn) error {
	return conn.Raw(func(raw any) error {
		register, ok := raw.(sqlite.HookRegisterer)
		if !ok {
			return Fail("storage_unavailable", "The database cannot observe the schema rollback.", 500)
		}
		register.RegisterRollbackHook(hook)
		return nil
	})
}
