package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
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

const retirementReceiptReadTimeout = 2 * time.Second

// ReplayRetiredConnectorSelfRetirement recovers only the already-committed
// receipt for a native connector's own retirement. The handler must not
// return the receipt before validating the empty request. This never grants a Scope or
// authorizes any new mutation under a retired worker binding.
func (s *Store) ReplayRetiredConnectorSelfRetirement(r *http.Request, key string) (json.RawMessage, error) {
	if r.Method != http.MethodPost || len(r.Header.Values("X-FC-Browser-Session")) != 0 {
		return nil, invalidBearer()
	}
	// Recovery follows a failed authorization and must not wait indefinitely
	// for a reader. Authentication and exact receipt lookup share one budget.
	ctx, cancel := context.WithTimeout(r.Context(), retirementReceiptReadTimeout)
	defer cancel()
	scope, err := s.authenticate(r.WithContext(ctx))
	if ctx.Err() != nil {
		return nil, storageError(ctx.Err())
	}
	if err != nil {
		return nil, err
	}
	if !scope.connector || scope.ProjectID == "" || scope.WorkerID == "" || r.PathValue("worker_id") != scope.WorkerID {
		return nil, invalidBearer()
	}
	const operation = "workers.retire"
	fingerprint, err := mutationFingerprint(scope, Mutation{Operation: operation, Target: scope.WorkerID, Key: key, Request: struct{}{}})
	if err != nil {
		return nil, err
	}
	// All current authority and exact receipt provenance share one read
	// snapshot. The retained retirement must have been performed by this
	// principal, not merely observed after another principal retired it.
	var response string
	err = s.db.QueryRowContext(ctx, `SELECT x.response_json
		FROM credentials c
		JOIN connector_credentials b ON b.credential_id=c.id AND b.project_id=? AND b.worker_id=?
		JOIN workers w ON w.project_id=b.project_id AND w.id=b.worker_id
		JOIN grants g ON g.credential_id=c.id AND g.project_id=b.project_id AND g.can_read=1 AND g.can_write=1
		JOIN worker_retirements r ON r.project_id=b.project_id AND r.worker_id=b.worker_id AND r.actor_id=c.principal_id
		JOIN receipts x ON x.instance_id=? AND x.principal_id=c.principal_id AND x.project_id=b.project_id
			AND x.operation=? AND x.target=b.worker_id AND x.key=? AND x.fingerprint=?
		WHERE c.token_sha256=? AND c.principal_id=? AND c.revoked=0 AND c.is_admin=0`,
		scope.ProjectID, scope.WorkerID, s.instanceID, operation, key, fingerprint, scope.tokenHash, scope.PrincipalID).Scan(&response)
	if ctx.Err() != nil {
		return nil, storageError(ctx.Err())
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidBearer()
	}
	if err != nil {
		return nil, storageError(err)
	}
	return json.RawMessage(response), nil
}
