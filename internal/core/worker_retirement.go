package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/strictjson"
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
	// SQLite storage can use two bytes per ASCII character in UTF-16.
	// The canonical bounds still apply to decoded text below, and invalid
	// sentinels preserve oversized rows so validation rejects them.
	rows, err := tx.QueryContext(ctx, `SELECT CASE WHEN typeof(r.retired_at)='text' AND octet_length(r.retired_at)<=30*octet_length('a') THEN r.retired_at ELSE '' END,CASE WHEN typeof(r.actor_id)='text' AND octet_length(r.actor_id)<=256*octet_length('a') THEN r.actor_id ELSE '' END,w.id IS NOT NULL FROM worker_retirements r LEFT JOIN workers w ON w.project_id=r.project_id AND w.id=r.worker_id`)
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
		if !workerExists || !validWorkerRetirementFact(at, actor) {
			return Fail("storage_unavailable", "Stored worker retirement facts are invalid.", 500)
		}
	}
	return rows.Err()
}

func validWorkerRetirementFact(at, actor string) bool {
	timestamp, err := time.Parse(time.RFC3339Nano, at)
	return err == nil && !timestamp.IsZero() && at == timestamp.UTC().Format(time.RFC3339Nano) &&
		actor != "" && len(actor) <= 256 && utf8.ValidString(actor) && strings.TrimSpace(actor) == actor && strings.IndexFunc(actor, unicode.IsControl) < 0
}

const retirementReceiptReadTimeout = 2 * time.Second

// WorkerRetirementReadContext bounds initial authorization and recovery reads
// without consuming the writer admission or transaction budgets.
func WorkerRetirementReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(retirementReceiptReadTimeout)
	if earlier, ok := ctx.Deadline(); ok && earlier.Before(deadline) {
		deadline = earlier
	}
	return context.WithDeadline(mutationDeadlineParent{ctx}, deadline)
}

// ReplayRetiredConnectorRetirement recovers only the already-committed
// receipt for a retirement performed by this native connector. The handler must not
// return the receipt before validating the empty request. This never grants a Scope or
// authorizes any new mutation under a retired worker binding.
func (s *Store) ReplayRetiredConnectorRetirement(r *http.Request, key string) (json.RawMessage, error) {
	return s.replayRetiredConnectorRetirement(r, key, s.authenticate)
}

func (s *Store) replayRetiredConnectorRetirement(r *http.Request, key string, authenticate func(*http.Request) (Scope, error)) (json.RawMessage, error) {
	if r.Method != http.MethodPost || len(r.Header.Values("X-FC-Browser-Session")) != 0 {
		return nil, invalidBearer()
	}
	// Recovery follows a failed authorization and must not wait indefinitely
	// for a reader. Authentication and exact receipt lookup share one budget.
	ctx, cancel := WorkerRetirementReadContext(r.Context())
	defer cancel()
	scope, err := authenticate(r.WithContext(ctx))
	if deadlineErr := mutationDeadlineError(ctx, time.Now()); deadlineErr != nil {
		return nil, storageError(deadlineErr)
	}
	if err != nil {
		return nil, err
	}
	target := r.PathValue("worker_id")
	if !scope.connector || scope.ProjectID == "" || scope.WorkerID == "" || target == "" {
		return nil, invalidBearer()
	}
	const operation = "workers.retire"
	fingerprint, err := mutationFingerprint(scope, Mutation{Operation: operation, Target: target, Key: key, Request: struct{}{}})
	if err != nil {
		return nil, err
	}
	// Current authority, a valid retired binding, and the exact receipt
	// share one read snapshot. The retirement's actor may differ from the
	// earlier receipt's principal and acting worker.
	var response, retiredAt, retiredBy string
	err = s.db.QueryRowContext(ctx, `SELECT `+workerReceiptResponseSQL+`,
		CASE WHEN typeof(r.retired_at)='text' AND octet_length(r.retired_at)<=30*octet_length('a') THEN r.retired_at ELSE '' END,
		CASE WHEN typeof(r.actor_id)='text' AND octet_length(r.actor_id)<=256*octet_length('a') THEN r.actor_id ELSE '' END
		FROM credentials c
		JOIN connector_credentials b ON b.credential_id=c.id AND b.project_id=? AND b.worker_id=?
		JOIN workers w ON w.project_id=b.project_id AND w.id=b.worker_id
		JOIN grants g ON g.credential_id=c.id AND g.project_id=b.project_id AND g.can_read=1 AND g.can_write=1
		JOIN worker_retirements r ON r.project_id=b.project_id AND r.worker_id=b.worker_id
		JOIN receipts x ON x.instance_id=? AND x.principal_id=c.principal_id AND x.project_id=b.project_id
			AND x.operation=? AND x.target=? AND x.key=? AND x.fingerprint=?
		WHERE c.token_sha256=? AND c.principal_id=? AND c.revoked=0 AND c.is_admin=0`,
		maxMutationReceiptResponseBytes, scope.ProjectID, scope.WorkerID, s.instanceID, operation, target, key, fingerprint, scope.tokenHash, scope.PrincipalID).Scan(&response, &retiredAt, &retiredBy)
	if deadlineErr := mutationDeadlineError(ctx, time.Now()); deadlineErr != nil {
		return nil, storageError(deadlineErr)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidBearer()
	}
	if err != nil {
		return nil, storageError(err)
	}
	if !validWorkerRetirementFact(retiredAt, retiredBy) {
		return nil, invalidBearer()
	}
	return recoverWorkerReceiptResponse(response, target, operation, nil)
}

// ReplayRetiredConnectorWorkerPause can only recover an existing native
// workers.pause receipt. A nil request is an existence preflight before
// reading the body; it never returns receipt contents or grants a Scope.
func (s *Store) ReplayRetiredConnectorWorkerPause(r *http.Request, key string, request any, expectedRevision *int64) (json.RawMessage, error) {
	return s.replayRetiredConnectorWorkerSetting(r, "workers.pause", key, request, expectedRevision)
}

// ReplayRetiredConnectorPrimaryJob can only recover an existing native focus
// receipt. A nil request checks existence without returning receipt contents.
func (s *Store) ReplayRetiredConnectorPrimaryJob(r *http.Request, key string, request any, expectedRevision *int64) (json.RawMessage, error) {
	return s.replayRetiredConnectorWorkerSetting(r, "workers.primary-job", key, request, expectedRevision)
}

func (s *Store) replayRetiredConnectorWorkerSetting(r *http.Request, operation, key string, request any, expectedRevision *int64) (json.RawMessage, error) {
	if r.Method != http.MethodPut || len(r.Header.Values("X-FC-Browser-Session")) != 0 ||
		!validIdempotencyKey(key) || r.PathValue("worker_id") == "" {
		return nil, invalidBearer()
	}
	ctx, cancel := WorkerRetirementReadContext(r.Context())
	defer cancel()
	scope, err := s.authenticate(r.WithContext(ctx))
	if deadlineErr := mutationDeadlineError(ctx, time.Now()); deadlineErr != nil {
		return nil, storageError(deadlineErr)
	}
	if err != nil {
		return nil, err
	}
	if !scope.connector || scope.ProjectID == "" || scope.WorkerID == "" {
		return nil, invalidBearer()
	}
	target := r.PathValue("worker_id")
	fingerprint := ""
	if request != nil {
		fingerprint, err = mutationFingerprint(scope, Mutation{Operation: operation, Target: target, Key: key, Request: request})
		if err != nil {
			return nil, err
		}
	}
	var response, retiredAt, retiredBy string
	err = s.db.QueryRowContext(ctx, `SELECT CASE WHEN ? THEN '' ELSE `+workerReceiptResponseSQL+` END,
		CASE WHEN typeof(r.retired_at)='text' AND octet_length(r.retired_at)<=30*octet_length('a') THEN r.retired_at ELSE '' END,
		CASE WHEN typeof(r.actor_id)='text' AND octet_length(r.actor_id)<=256*octet_length('a') THEN r.actor_id ELSE '' END
		FROM credentials c
		JOIN connector_credentials b ON b.credential_id=c.id AND b.project_id=? AND b.worker_id=?
		JOIN grants g ON g.credential_id=c.id AND g.project_id=b.project_id AND g.can_read=1 AND g.can_write=1
		JOIN worker_retirements r ON r.project_id=b.project_id AND r.worker_id=b.worker_id
		JOIN receipts x ON x.instance_id=? AND x.principal_id=c.principal_id AND x.project_id=b.project_id
			AND x.operation=? AND x.target=? AND x.key=? AND (? OR x.fingerprint=?)
		WHERE c.token_sha256=? AND c.principal_id=? AND c.revoked=0 AND c.is_admin=0`,
		request == nil, maxMutationReceiptResponseBytes, scope.ProjectID, scope.WorkerID, s.instanceID, operation, target, key,
		request == nil, fingerprint, scope.tokenHash, scope.PrincipalID).Scan(&response, &retiredAt, &retiredBy)
	if deadlineErr := mutationDeadlineError(ctx, time.Now()); deadlineErr != nil {
		return nil, storageError(deadlineErr)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidBearer()
	}
	if err != nil {
		return nil, storageError(err)
	}
	// Both the existence preflight and exact receipt lookup require
	// the same valid retirement fact as native retirement recovery.
	if !validWorkerRetirementFact(retiredAt, retiredBy) {
		return nil, invalidBearer()
	}
	if request == nil {
		return nil, nil
	}
	return recoverWorkerReceiptResponse(response, target, operation, expectedRevision)
}

// Match the producer's Mutate receipt cap. SQLite's octet_length measures
// storage bytes; the ASCII width allows valid receipts in UTF-16 stores.
const workerReceiptResponseSQL = `CASE WHEN typeof(x.response_json)='text'
	AND octet_length(x.response_json) BETWEEN 1 AND ?*octet_length('a') THEN x.response_json ELSE '' END`

// Retained responses are returned byte-for-byte once their current operation
// contract has been checked. The existence-only preflight never reads them.
func recoverWorkerReceiptResponse(response, target, operation string, expectedRevision *int64) (json.RawMessage, error) {
	var receipt struct {
		ID       string `json:"id"`
		Revision *int64 `json:"revision"`
		Outcome  string `json:"outcome"`
	}
	invalid := func() (json.RawMessage, error) {
		return nil, storageError(errors.New("invalid stored worker receipt response"))
	}
	if len(response) == 0 || len(response) > maxMutationReceiptResponseBytes {
		return invalid()
	}
	raw := json.RawMessage(response)
	if err := strictjson.Decode(raw, &receipt); err != nil || receipt.ID != target || receipt.Revision == nil || *receipt.Revision < 0 {
		return invalid()
	}
	switch operation {
	case "workers.retire":
		if *receipt.Revision != 2 || receipt.Outcome != "retired" && receipt.Outcome != "unchanged" {
			return invalid()
		}
	case "workers.pause", "workers.primary-job":
		// The receipt belongs to the original request, not the current setting.
		if expectedRevision == nil || *expectedRevision < 0 || *expectedRevision == math.MaxInt64 {
			return invalid()
		}
		want := *expectedRevision
		switch receipt.Outcome {
		case "updated":
			want++
		case "unchanged":
		default:
			return invalid()
		}
		if *receipt.Revision != want {
			return invalid()
		}
	default:
		return invalid()
	}
	return raw, nil
}
