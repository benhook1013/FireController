package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"modernc.org/sqlite"
)

const maxMutationReceiptResponseBytes = 256 << 10

// ReceiptTimestamp encodes UTC receipt ages for bytewise SQLite comparison.
func ReceiptTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func (s *Store) Mutate(ctx context.Context, scope Scope, m Mutation, fn func(context.Context, *sql.Tx) (any, error)) (_ json.RawMessage, failure error) {
	started, stage := time.Now(), "validation"
	var admission time.Duration
	var cause error
	defer func() {
		failure = observeMutationOverload(failure, cause, stage, time.Since(started), admission)
	}()
	normalize := func(err error) error {
		cause = err
		return mutationError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, normalize(err)
	}
	fingerprint, err := mutationFingerprint(scope, m)
	if err != nil {
		return nil, err
	}
	parent := ctx
	stage = "writer_admission"
	waiting := time.Now()
	admissionDeadline := waiting.Add(writeTimeout)
	if deadline, ok := parent.Deadline(); ok && deadline.Before(admissionDeadline) {
		admissionDeadline = deadline
	}
	if !waiting.Before(admissionDeadline) {
		return nil, normalize(context.DeadlineExceeded)
	}
	// Wait independently of when the parent publishes cancellation. A parent
	// with an earlier deadline can cause WithTimeout to inherit its timer.
	timer := time.NewTimer(time.Until(admissionDeadline))
	defer timer.Stop()
	if now := time.Now(); !now.Before(admissionDeadline) {
		admission = now.Sub(waiting)
		if err := parent.Err(); err != nil {
			return nil, normalize(err)
		}
		return nil, normalize(context.DeadlineExceeded)
	}
	select {
	case s.admission <- struct{}{}:
		admission = time.Since(waiting)
		defer func() { <-s.admission }()
	case <-parent.Done():
		admission = time.Since(waiting)
		return nil, normalize(parent.Err())
	case <-timer.C:
		admission = time.Since(waiting)
		if err := parent.Err(); err != nil {
			return nil, normalize(err)
		}
		return nil, normalize(context.DeadlineExceeded)
	}
	// Simultaneous readiness must not turn expired admission into a fresh
	// transaction budget. The transaction has its own bound after admission.
	timer.Stop()
	if err := parent.Err(); err != nil {
		return nil, normalize(err)
	}
	admittedAt := time.Now()
	if !admittedAt.Before(admissionDeadline) {
		return nil, normalize(context.DeadlineExceeded)
	}
	// Both decisions use the same sample: scheduling between them cannot
	// extend the two-phase foreground write budget.
	workDeadline := admittedAt.Add(writeTimeout)
	if deadline, ok := parent.Deadline(); ok && deadline.Before(workDeadline) {
		workDeadline = deadline
	}
	ctx, cancel := context.WithDeadline(mutationDeadlineParent{parent}, workDeadline)
	defer cancel()
	changes := &eventChanges{topics: make(map[messageTopic]struct{})}
	ctx = context.WithValue(ctx, eventChangesKey{}, changes)
	stage = "begin"
	if err := mutationDeadlineError(ctx, time.Now()); err != nil {
		return nil, normalize(err)
	}
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return nil, normalize(err)
	}
	defer conn.Close()
	if err := mutationDeadlineError(ctx, time.Now()); err != nil {
		return nil, normalize(err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		if deadlineErr := mutationDeadlineError(ctx, time.Now()); deadlineErr != nil {
			return nil, normalize(deadlineErr)
		}
		return nil, normalize(err)
	}
	defer tx.Rollback()
	if err := mutationDeadlineError(ctx, time.Now()); err != nil {
		return nil, normalize(err)
	}
	changes.tx = tx
	stage = "reauthorize_replay"
	response, found, err := s.replay(ctx, tx, scope, m, fingerprint)
	now := time.Now()
	if deadlineErr := mutationDeadlineError(ctx, now); deadlineErr != nil {
		if recoverableRetiredConnectorRefusal(parent, now, scope, m, err, deadlineErr) {
			cause = err
			return nil, err
		}
		return nil, normalize(deadlineErr)
	}
	if err != nil || found {
		cause = err
		return response, err
	}
	stage = "apply"
	value, err := fn(ctx, tx)
	if deadlineErr := mutationDeadlineError(ctx, time.Now()); deadlineErr != nil {
		return nil, normalize(deadlineErr)
	}
	if err != nil {
		return nil, normalize(err)
	}
	stage = "encode_receipt"
	encoded, err := json.Marshal(value)
	if deadlineErr := mutationDeadlineError(ctx, time.Now()); deadlineErr != nil {
		return nil, normalize(deadlineErr)
	}
	if err != nil {
		return nil, Fail("internal_error", "The mutation receipt could not be encoded.", 500)
	}
	if len(encoded) > maxMutationReceiptResponseBytes {
		return nil, Fail("internal_error", "The mutation receipt exceeds its bounded size.", 500)
	}
	stage = "store_receipt"
	if _, err = tx.ExecContext(ctx, "INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json,created_at) VALUES(?,?,?,?,?,?,?,?,?)", s.instanceID, scope.PrincipalID, scope.ProjectID, m.Operation, m.Target, m.Key, fingerprint, string(encoded), ReceiptTimestamp(time.Now())); err != nil {
		return nil, normalize(err)
	}
	stage = "commit"
	if err := mutationDeadlineError(ctx, time.Now()); err != nil {
		return nil, normalize(err)
	}
	guard := mutationCommitGuard{ctx: ctx}
	if err = setMutationCommitHook(conn, guard.authorize); err != nil {
		return nil, normalize(err)
	}
	defer setMutationCommitHook(conn, nil)
	if err = tx.Commit(); err != nil {
		failure, cause = mutationCommitError(ctx, guard.veto, err)
		return nil, failure
	}
	s.notifyEvents(changes)
	return encoded, nil
}

// A recorded veto is the durable decision, not a later cancellation from
// the parent or a generic SQLite commit error. Keep it for diagnostics.
func mutationCommitError(ctx context.Context, veto, err error) (failure, cause error) {
	if veto != nil {
		return storageError(veto), veto
	}
	return mutationError(ctx, err), err
}

type mutationCommitGuard struct {
	ctx  context.Context
	veto error
}

// SQLite invokes this synchronously at its commit decision. A veto rolls back
// the transaction. Once allowed, do not re-check the deadline on success.
func (g *mutationCommitGuard) authorize() int32 {
	g.veto = mutationDeadlineError(g.ctx, time.Now())
	if g.veto != nil {
		return 1
	}
	return 0
}

func setMutationCommitHook(conn *sql.Conn, hook sqlite.CommitHookFn) error {
	return conn.Raw(func(raw any) error {
		register, ok := raw.(sqlite.HookRegisterer)
		if !ok {
			return Fail("storage_unavailable", "The database cannot guard the mutation commit.", 500)
		}
		register.RegisterCommitHook(hook)
		return nil
	})
}

// Present cancellation and values unchanged, but let the transaction own its
// timer even when the caller advertises a deadline without signaling it yet.
type mutationDeadlineParent struct{ context.Context }

func (mutationDeadlineParent) Deadline() (time.Time, bool) { return time.Time{}, false }

// The timer callback may not have published cancellation when admission wins.
func mutationDeadlineError(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !now.Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// The transaction deadline is authoritative even when the driver reports an
// interrupt or database/sql has already completed its cancellation rollback.
// Without cancellation, genuine storage failures retain their failure class.
func mutationError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return storageError(ctx.Err())
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) || errors.Is(err, sql.ErrTxDone) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return storageError(err)
	}
	return err
}

func mutationFingerprint(scope Scope, m Mutation) (string, error) {
	if !validIdempotencyKey(m.Key) || m.Operation == "" || m.Target == "" {
		return "", Fail("validation_failed", "A bounded Idempotency-Key, operation and target are required.", 400)
	}
	data, err := json.Marshal(struct {
		Request any
		Worker  string
	}{m.Request, scope.WorkerID})
	if err != nil {
		return "", Fail("validation_failed", "The mutation request cannot be encoded.", 400)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// recoverableRetiredConnectorRefusal preserves the denial that lets the HTTP handler
// attempt a separate, bounded lookup of its exact retained worker receipt.
// It does not return a receipt or admit any further work in this transaction.
func recoverableRetiredConnectorRefusal(parent context.Context, now time.Time, scope Scope, m Mutation, replayErr, deadlineErr error) bool {
	var denied *Error
	recoverableTarget := m.Operation == "workers.retire" && m.Target != "" && IsRetiredConnectorBindingRefusal(replayErr) ||
		m.Operation == "workers.pause" && m.Target != "" ||
		m.Operation == "workers.primary-job" && m.Target != "" && IsRetiredConnectorBindingRefusal(replayErr)
	return scope.connector && scope.WorkerID != "" && recoverableTarget &&
		errors.Is(deadlineErr, context.DeadlineExceeded) &&
		mutationDeadlineError(parent, now) == nil &&
		errors.As(replayErr, &denied) && denied.Code == "unauthorized"
}

// Replay checks current access and a retained receipt in one read transaction.
// It avoids a provider lookup on exact retries; new mutations still use Mutate.
func (s *Store) Replay(ctx context.Context, scope Scope, m Mutation) (json.RawMessage, bool, error) {
	fingerprint, err := mutationFingerprint(scope, m)
	if err != nil {
		return nil, false, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, storageError(err)
	}
	defer tx.Rollback()
	return s.replay(ctx, tx, scope, m, fingerprint)
}

func (s *Store) replay(ctx context.Context, tx *sql.Tx, scope Scope, m Mutation, fingerprint string) (json.RawMessage, bool, error) {
	permission := "write"
	if scope.admin {
		permission = "admin"
	}
	if err := s.authorize(ctx, tx, scope, permission); err != nil {
		return nil, false, err
	}
	var oldFingerprint, response string
	err := tx.QueryRowContext(ctx, "SELECT fingerprint,response_json FROM receipts WHERE instance_id=? AND principal_id=? AND project_id=? AND operation=? AND target=? AND key=?", s.instanceID, scope.PrincipalID, scope.ProjectID, m.Operation, m.Target, m.Key).Scan(&oldFingerprint, &response)
	if err == nil {
		if oldFingerprint != fingerprint {
			if m.LegacyReplayRequest != nil {
				m.Request = m.LegacyReplayRequest
				legacy, err := mutationFingerprint(scope, m)
				if err != nil {
					return nil, false, err
				}
				if oldFingerprint == legacy {
					if m.LegacyReplayCheck != nil {
						if err := m.LegacyReplayCheck(json.RawMessage(response)); err != nil {
							return nil, false, err
						}
					}
					return json.RawMessage(response), true, nil
				}
			}
			return nil, false, Fail("idempotency_conflict", "The mutation key was already used for a different request.", 409)
		}
		return json.RawMessage(response), true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, storageError(err)
	}
	return nil, false, nil
}

func AppendEvent(ctx context.Context, tx *sql.Tx, scope Scope, eventType, resourceID string, revision int64, payload any) error {
	_, err := appendEvent(ctx, tx, scope, eventType, resourceID, revision, payload)
	return err
}

// AppendEventSequence appends the event and returns the SQLite-assigned sequence
// for a same-transaction durable reference.
func AppendEventSequence(ctx context.Context, tx *sql.Tx, scope Scope, eventType, resourceID string, revision int64, payload any) (int64, error) {
	result, err := appendEvent(ctx, tx, scope, eventType, resourceID, revision, payload)
	if err != nil {
		return 0, err
	}
	sequence, err := result.LastInsertId()
	if err != nil {
		return 0, storageError(err)
	}
	return sequence, nil
}

// MaxEventPayloadBytes bounds the UTF-8 JSON stored by event producers.
const MaxEventPayloadBytes = 4096

func appendEvent(ctx context.Context, tx *sql.Tx, scope Scope, eventType, resourceID string, revision int64, payload any) (sql.Result, error) {
	data, err := json.Marshal(payload)
	if err != nil || len(data) > MaxEventPayloadBytes {
		return nil, Fail("validation_failed", "Event metadata must be compact JSON.", 400)
	}
	result, err := tx.ExecContext(ctx, "INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at) VALUES(?,?,?,?,?,?,?)", scope.ProjectID, eventType, resourceID, revision, scope.PrincipalID, string(data), time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, storageError(err)
	}
	if changes, ok := ctx.Value(eventChangesKey{}).(*eventChanges); ok {
		if eventType == "credentials.revoked" {
			changes.revoked = true
		}
		if projectEventType(eventType) {
			changes.topics[messageTopic{project: scope.ProjectID, feed: projectFeed}] = struct{}{}
		}
		assignment := eventType == "job.assigned" || eventType == "job.unassigned"
		if assignment || eventType == inboxResyncEvent || eventType == "message.sent" || eventType == "message.seen" || eventType == "message.acknowledged" {
			var keys map[string]json.RawMessage
			var worker string
			if json.Unmarshal(data, &keys) == nil && json.Unmarshal(keys["recipient_worker_id"], &worker) == nil && worker != "" {
				target := Scope{ProjectID: scope.ProjectID, WorkerID: worker}
				changes.topics[messageNotificationTopic(target, true, true)] = struct{}{}
				if !assignment {
					changes.topics[messageNotificationTopic(target, false, true)] = struct{}{}
				}
				// This mirrors the default replay filter: an origin-marked
				// event cannot have a visible effect on a legacy subscriber.
				if origin, exists := keys["origin_kind"]; !exists || string(origin) == "null" {
					changes.topics[messageNotificationTopic(target, true, false)] = struct{}{}
					if !assignment {
						changes.topics[messageNotificationTopic(target, false, false)] = struct{}{}
					}
				}
			}
		}
	}
	return result, nil
}

func PageLimit(r *http.Request) (int, error) {
	values, present := r.URL.Query()["limit"]
	if !present {
		return 20, nil
	}
	if len(values) != 1 {
		return 0, Fail("validation_failed", "Select one page limit between 1 and 100.", 400)
	}
	n, err := strconv.Atoi(values[0])
	if err != nil || n < 1 || n > 100 {
		return 0, Fail("validation_failed", "Select one page limit between 1 and 100.", 400)
	}
	return n, nil
}
