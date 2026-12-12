package core

import (
	"context"
	"fmt"
)

// EnsureIncrementalVacuum converts the database once before service startup.
// VACUUM must run outside a transaction, on the same exclusive writer
// connection as the setting; callers must not run it on a serving store.
func (s *Store) EnsureIncrementalVacuum(ctx context.Context) error {
	_, err := s.PrepareIncrementalVacuum(ctx, true)
	return err
}

// PrepareIncrementalVacuum returns false without changing a NONE database when
// a full rewrite has not been authorized. FULL already has the pointer maps;
// switching from FULL does not require a rebuild.
func (s *Store) PrepareIncrementalVacuum(ctx context.Context, allowRebuild bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, s.schemaMigrationTimeout)
	defer cancel()
	select {
	case s.admission <- struct{}{}:
		defer func() { <-s.admission }()
	case <-ctx.Done():
		return false, storageError(ctx.Err())
	}
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return false, storageError(err)
	}
	defer conn.Close()
	var mode int
	if err = conn.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode); err != nil {
		return false, storageError(err)
	}
	if mode == 2 {
		return true, nil
	}
	if mode == 0 && !allowRebuild {
		return false, nil
	}
	if _, err = conn.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
		return false, storageError(err)
	}
	// FULL already has the pointer maps that INCREMENTAL needs.
	// Only NONE needs to rebuild the database to install them.
	if mode == 0 {
		if _, err = conn.ExecContext(ctx, "VACUUM"); err != nil {
			return false, storageError(err)
		}
	}
	if err = conn.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode); err != nil {
		return false, storageError(err)
	}
	if mode != 2 {
		return false, storageError(fmt.Errorf("incremental auto_vacuum mode was not persisted: %d", mode))
	}
	// Migration readers may have cached the old database-header mode.
	// Startup has no serving readers; retire idle handles before serving.
	s.db.SetMaxIdleConns(0)
	s.db.SetMaxIdleConns(ReaderPoolSize)
	return true, nil
}
