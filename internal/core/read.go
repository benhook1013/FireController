package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"
)

type readAdmissionOverload struct{ error }

func (e *readAdmissionOverload) Unwrap() error { return e.error }

// IsReadAdmissionOverload identifies a Read transaction-admission deadline while
// its caller is still live. Authorization, query, and caller failures do not match.
func IsReadAdmissionOverload(err error) bool {
	var admission *readAdmissionOverload
	return errors.As(err, &admission)
}

// Read authorizes and reads one consistent database snapshot. Callbacks must
// finish local queries without waiting on clients or external work.
func (s *Store) Read(ctx context.Context, scope Scope, fn func(context.Context, *sql.Tx) error) error {
	return s.read(ctx, scope, "read", fn)
}

// ReadForWrite previews a project mutation without writing or reserving anything.
// It rechecks project write authority (or a stronger scope requirement) in the
// same snapshot used by the preview.
func (s *Store) ReadForWrite(ctx context.Context, scope Scope, fn func(context.Context, *sql.Tx) error) error {
	if scope.ProjectID == "" {
		return Fail("validation_failed", "A project identity is required.", 400)
	}
	return s.read(ctx, scope, "write", fn)
}

func (s *Store) read(ctx context.Context, scope Scope, permission string, fn func(context.Context, *sql.Tx) error) error {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var tx *sql.Tx
	var err error
	if permission == "write" {
		// SQLite's ReadOnly transaction option selects deferred BEGIN, but
		// does not prohibit writes. Guard the exact pooled connection for
		// the lifetime of the write preview, then restore it after rollback.
		var conn *sql.Conn
		conn, err = s.db.Conn(ctx)
		if err == nil {
			defer conn.Close()
			defer restorePreviewConnection(conn)
			if _, err = conn.ExecContext(ctx, "PRAGMA query_only=ON"); err == nil {
				tx, err = conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			}
		}
	} else {
		tx, err = s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	}
	s.readerPool.observe(s.db, time.Now())
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil {
			return &readAdmissionOverload{storageError(err)}
		}
		return storageError(err)
	}
	defer tx.Rollback()
	if scope.admin {
		permission = "admin"
	}
	if err = s.authorize(ctx, tx, scope, permission); err != nil {
		return err
	}
	err = fn(ctx, tx)
	if ctx.Err() != nil {
		return storageError(ctx.Err())
	}
	if err != nil {
		return mutationError(ctx, err)
	}
	return nil
}

func restorePreviewConnection(conn *sql.Conn) {
	// Request cancellation must not return a changed connection to the
	// shared pool. Discard it if bounded cleanup cannot reset it.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only=OFF"); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}
