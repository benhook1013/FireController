package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"
)

var errReadBudgetExceeded = errors.New("store read budget elapsed")

type readAdmissionOverload struct{ error }

func (e *readAdmissionOverload) Unwrap() error { return e.error }

// IsReadAdmissionOverload identifies a Read transaction-admission deadline that
// the store budget caused. Authorization, query, and caller failures do not match.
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
	preview := permission == "write"
	deadline := time.Now().Add(2 * time.Second)
	var cause error = errReadBudgetExceeded
	if callerDeadline, ok := ctx.Deadline(); ok && !deadline.Before(callerDeadline) {
		deadline = callerDeadline
		cause = nil // an earlier or equal deadline belongs to the caller
	}
	if preview {
		// Own the earlier timer even when the caller delays publishing
		// cancellation, while preserving the caller's values and Done signal.
		ctx = mutationDeadlineParent{ctx}
	}
	ctx, cancel := context.WithDeadlineCause(ctx, deadline, cause)
	defer cancel()
	if preview {
		if err := mutationDeadlineError(ctx, time.Now()); err != nil {
			return storageError(err)
		}
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		s.readerPool.observe(s.db, time.Now)
		return readAdmissionError(ctx, err)
	}
	defer conn.Close()
	if preview || scope.automation != nil {
		// SQLite's ReadOnly transaction option selects deferred BEGIN, but
		// does not prohibit writes. Guard the exact pooled connection for
		// the lifetime of the preview or automation preflight, then restore it
		// after rollback. Authorization still checks current write authority.
		defer restorePreviewConnection(conn)
		_, setupErr := conn.ExecContext(ctx, "PRAGMA query_only=ON")
		if setupErr == nil && preview {
			// Setup may have returned successfully after the deadline.
			setupErr = mutationDeadlineError(ctx, time.Now())
		}
		if setupErr != nil {
			s.readerPool.observe(s.db, time.Now)
			return storageError(setupErr)
		}
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	s.readerPool.observe(s.db, time.Now)
	if err != nil {
		// Guarded write previews are already past pool admission. Keep failures
		// while starting the preview distinct from a retryable Read refusal.
		if preview {
			return storageError(err)
		}
		return readAdmissionError(ctx, err)
	}
	defer tx.Rollback()
	if preview {
		// A successful driver BEGIN can return after the owned budget.
		if err := mutationDeadlineError(ctx, time.Now()); err != nil {
			return storageError(err)
		}
	}
	if scope.admin {
		permission = "admin"
	}
	err = s.authorize(ctx, tx, scope, permission)
	cancellation := ctx.Err()
	if preview {
		cancellation = mutationDeadlineError(ctx, time.Now())
	}
	if cancellation != nil {
		return storageError(cancellation)
	}
	if err != nil {
		return err
	}
	err = fn(ctx, tx)
	cancellation = ctx.Err()
	if preview {
		cancellation = mutationDeadlineError(ctx, time.Now())
	}
	if cancellation != nil {
		return storageError(cancellation)
	}
	if err != nil {
		return mutationError(ctx, err)
	}
	return nil
}

func readAdmissionError(ctx context.Context, err error) error {
	// The first cancellation cause is stable even if the caller expires
	// before this goroutine runs again. Keep the public deadline error.
	if errors.Is(err, context.DeadlineExceeded) && context.Cause(ctx) == errReadBudgetExceeded {
		return &readAdmissionOverload{storageError(err)}
	}
	return storageError(err)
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
