package core

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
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

// EnsureSchema applies a domain's schema upgrades at exclusive startup, before
// serving. A new database gets the whole schema from baselineSchema, so a
// domain starts at its baseline version; steps are upgrades written after that
// baseline, each advancing one version. Never use client input.
func (s *Store) EnsureSchema(ctx context.Context, domain string, steps ...[]string) (resultErr error) {
	base, known := baselineDomainVersions[domain]
	if !known {
		return Fail("schema_invalid", "A domain schema requires a baseline version.", 500)
	}
	ctx, cancel := context.WithTimeout(ctx, s.schemaMigrationTimeout)
	defer cancel()
	select {
	case s.admission <- struct{}{}:
		defer func() { <-s.admission }()
	case <-ctx.Done():
		return storageError(ctx.Err())
	}
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return storageError(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		return storageError(err)
	}
	committed := false
	defer func() {
		if !committed {
			_, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK")
			// Once exclusive startup work began, an expired deadline needs
			// operator investigation before another startup attempt.
			if resultErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				message := "Startup schema migration exceeded its deadline and was rolled back; operator investigation is required before restarting."
				if rollbackErr != nil {
					message = "Startup schema migration exceeded its deadline and rollback could not be confirmed; operator investigation is required before restarting."
				}
				resultErr = Fail("schema_migration_timeout", message, 500)
			}
		}
	}()
	key := "schema:" + domain
	var raw string
	if err = conn.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", key).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return Fail("schema_unsupported", "The database is missing a domain schema; use a database created by this service.", 500)
	} else if err != nil {
		return storageError(err)
	}
	version, err := strconv.Atoi(raw)
	if err != nil || strconv.Itoa(version) != raw {
		return Fail("schema_invalid", "Domain schema version metadata is invalid.", 500)
	}
	if version < base {
		return Fail("schema_unsupported", "A domain schema is older than this service supports.", 500)
	}
	if version > base+len(steps) {
		return Fail("schema_unsupported", "A domain schema is newer than this service; use a compatible binary.", 500)
	}
	for _, step := range steps[version-base:] {
		for _, statement := range step {
			if _, err = conn.ExecContext(ctx, statement); err != nil {
				return storageError(err)
			}
		}
		version++
		if _, err = conn.ExecContext(ctx, "UPDATE metadata SET value=? WHERE key=?", strconv.Itoa(version), key); err != nil {
			return storageError(err)
		}
	}
	if _, err = conn.ExecContext(ctx, "COMMIT"); err != nil {
		return storageError(err)
	}
	committed = true
	return nil
}
