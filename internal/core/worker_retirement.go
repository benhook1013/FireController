package core

import (
	"context"
	"database/sql"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const workerRetirementsV1Table = `CREATE TABLE worker_retirements(project_id TEXT NOT NULL REFERENCES projects(id),worker_id TEXT NOT NULL,retired_at TEXT NOT NULL,actor_id TEXT NOT NULL,PRIMARY KEY(project_id,worker_id),FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id))`

func (s *Store) ensureWorkerRetirements(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, "worker_retirements", [][]string{{
		workerRetirementsV1Table,
	}}, checkAdministrationVersions, nil)
}

// CheckActiveWorker is for new coordination targets. CheckWorker and ordinary
// authorization intentionally retain access to historical worker identities.
func CheckActiveWorker(ctx context.Context, tx *sql.Tx, projectID, workerID string) error {
	if err := CheckWorker(ctx, tx, projectID, workerID); err != nil {
		return err
	}
	return checkWorkerNotRetired(ctx, tx, projectID, workerID)
}

func checkWorkerNotRetired(ctx context.Context, q querier, projectID, workerID string) error {
	var retired bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM worker_retirements WHERE project_id=? AND worker_id=?)`, projectID, workerID).Scan(&retired); err != nil {
		return storageError(err)
	}
	if retired {
		return Fail("worker_retired", "This worker is retired; select an active worker for new coordination work.", 409)
	}
	return nil
}

// RequireProjectManagementTx rechecks the actual authenticated management grant
// inside a mutation. Callers also pin the stronger scope before receipt replay.
func (s *Store) RequireProjectManagementTx(ctx context.Context, tx *sql.Tx, scope Scope) error {
	return s.authorize(ctx, tx, scope, "admin")
}

func ValidateWorkerRetirementsSnapshot(ctx context.Context, tx interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) error {
	// Canonical UTC RFC3339Nano uses at most 30 bytes (four-digit year,
	// nine fractional digits and Z). Bound bytes before values cross into Go;
	// invalid sentinels preserve oversized rows so validation rejects them.
	rows, err := tx.QueryContext(ctx, `SELECT CASE WHEN length(CAST(r.retired_at AS BLOB))<=30 THEN r.retired_at ELSE '' END,CASE WHEN length(CAST(r.actor_id AS BLOB))<=256 THEN r.actor_id ELSE '' END,w.id IS NOT NULL FROM worker_retirements r LEFT JOIN workers w ON w.project_id=r.project_id AND w.id=r.worker_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var at, actor string
		var workerExists bool
		if err := rows.Scan(&at, &actor, &workerExists); err != nil {
			return err
		}
		timestamp, err := time.Parse(time.RFC3339Nano, at)
		if err != nil || timestamp.IsZero() || at != timestamp.UTC().Format(time.RFC3339Nano) || !workerExists || actor == "" || len(actor) > 256 || !utf8.ValidString(actor) || strings.TrimSpace(actor) != actor || strings.IndexFunc(actor, unicode.IsControl) >= 0 {
			return Fail("storage_unavailable", "Stored worker retirement facts are invalid.", 500)
		}
	}
	return rows.Err()
}
