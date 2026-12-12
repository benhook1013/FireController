package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

// RecordCLIProcessExit is a trusted native-runtime boundary, not a public
// settlement API. It frees only execution capacity. The reservation continues
// to exclude another run on this PR until its unresolved result is settled.
func (e *Engine) RecordCLIProcessExit(ctx context.Context, project, attemptID string, ended time.Time) error {
	if ended.IsZero() {
		return invalid()
	}
	return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		a, err := readAttempt(ctx, tx, project, attemptID)
		if err != nil {
			return err
		}
		o, err := readOperation(ctx, tx, project, a.OperationID)
		if err != nil {
			return err
		}
		if o.Channel != "cli" || o.AttemptID != a.ID || o.State != a.State || (a.State != "active" && a.State != "uncertain") || a.Anchor == nil || a.ExternalID != "" {
			return conflict()
		}
		var admitted string
		if err := tx.QueryRowContext(ctx, `SELECT created_at FROM review_execution_transitions WHERE attempt_id=? AND state='active' ORDER BY revision LIMIT 1`, a.ID).Scan(&admitted); err != nil {
			return err
		}
		at, err := time.Parse(time.RFC3339Nano, admitted)
		if err != nil || ended.Before(at) {
			return invalid()
		}
		if ended.After(e.sampleExecutionTime().Add(5 * time.Second)) {
			// A clock rollback does not invalidate an already retained
			// exit. Only accept the exact fact; never write a new future proof.
			var retained string
			err := tx.QueryRowContext(ctx, `SELECT execution_ended_at FROM review_execution_reservations WHERE attempt_id=? AND provider=? AND account=? AND action_class='cli' AND repository_id=? AND pull_number=?`, a.ID, a.Provider, a.Account, a.Anchor.RepositoryID, o.PullNumber).Scan(&retained)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if retained == ended.UTC().Format(time.RFC3339Nano) {
				return nil
			}
			return invalid()
		}
		result, err := tx.ExecContext(ctx, `UPDATE review_execution_reservations SET execution_ended_at=? WHERE attempt_id=? AND provider=? AND account=? AND action_class='cli' AND repository_id=? AND pull_number=? AND execution_ended_at=''`, ended.UTC().Format(time.RFC3339Nano), a.ID, a.Provider, a.Account, a.Anchor.RepositoryID, o.PullNumber)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			var retained string
			err = tx.QueryRowContext(ctx, `SELECT execution_ended_at FROM review_execution_reservations WHERE attempt_id=? AND provider=? AND account=? AND action_class='cli' AND repository_id=? AND pull_number=?`, a.ID, a.Provider, a.Account, a.Anchor.RepositoryID, o.PullNumber).Scan(&retained)
			if errors.Is(err, sql.ErrNoRows) {
				return conflict()
			}
			if err != nil {
				return err
			}
			proof, valid := hostedObservationTime(retained)
			if !valid || proof.Before(at) {
				return conflict()
			}
			return nil
		}
		if n != 1 {
			return conflict()
		}
		return core.AppendEvent(ctx, tx, core.Scope{ProjectID: project, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.cli_process_exited", a.ID, a.Revision, struct{}{})
	})
}
