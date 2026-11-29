package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
)

func (e *Engine) sampleAttemptTime() time.Time {
	now := time.Now
	if e.attemptNow != nil {
		now = e.attemptNow
	}
	return now()
}
func attemptTimingError() error {
	return core.Fail("storage_unavailable", "Stored review attempt timing is unavailable.", 500)
}
func attemptRecordedTime(value string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, value)
	return at, err == nil && !at.IsZero() && value == at.UTC().Format(time.RFC3339Nano)
}

// Validate retained local timing before choosing a new effective recording
// timestamp. Only the selected operation and indexed first/current transitions
// are read; malformed history is refused rather than silently rewritten.
func attemptRecordingStamp(ctx context.Context, tx *sql.Tx, o Operation, a *Attempt, now time.Time) (string, error) {
	created, createdOK := attemptRecordedTime(o.CreatedAt)
	updated, updatedOK := attemptRecordedTime(o.UpdatedAt)
	if !createdOK || !updatedOK || updated.Before(created) {
		return "", attemptTimingError()
	}
	minimum := updated
	if a != nil {
		var firstRevision int64
		var firstAt, currentAt, currentState string
		err := tx.QueryRowContext(ctx, `SELECT revision,created_at FROM review_execution_transitions WHERE attempt_id=? ORDER BY revision LIMIT 1`, a.ID).Scan(&firstRevision, &firstAt)
		if errors.Is(err, sql.ErrNoRows) {
			return "", attemptTimingError()
		}
		if err != nil {
			return "", err
		}
		err = tx.QueryRowContext(ctx, `SELECT state,created_at FROM review_execution_transitions WHERE attempt_id=? AND revision=?`, a.ID, a.Revision).Scan(&currentState, &currentAt)
		if errors.Is(err, sql.ErrNoRows) {
			return "", attemptTimingError()
		}
		if err != nil {
			return "", err
		}
		first, firstOK := attemptRecordedTime(firstAt)
		current, currentOK := attemptRecordedTime(currentAt)
		if firstRevision != 1 || currentState != a.State || !firstOK || !currentOK || first.Before(created) || current.Before(first) {
			return "", attemptTimingError()
		}
		if current.After(minimum) {
			minimum = current
		}
	}
	if now.Before(minimum) {
		now = minimum
	}
	return now.UTC().Format(time.RFC3339Nano), nil
}

// StartAttempt reserves both the external target and the provider account.
// It does no provider work; preparing has not authorized an external action.
func (e *Engine) StartAttempt(ctx context.Context, project, id string) (Attempt, error) {
	return e.startAttempt(ctx, project, id, 0, 0)
}

func (e *Engine) startAttempt(ctx context.Context, project, id string, draftReadyRevision int64, expectedRevision int64) (Attempt, error) {
	return e.startAttemptWithWitness(ctx, project, id, draftReadyRevision, expectedRevision, nil)
}

func (e *Engine) startAttemptWithWitness(ctx context.Context, project, id string, draftReadyRevision int64, expectedRevision int64, witness *independentClaimWitness) (Attempt, error) {
	var result Attempt
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		o, err := readOperation(ctx, tx, project, id)
		if err != nil {
			return err
		}
		if o.State != "queued" || expectedRevision > 0 && o.Revision != expectedRevision {
			return conflict()
		}
		if err := rejectMissingRetryWait(ctx, tx, o); err != nil {
			return err
		}
		now := e.sampleExecutionTime()
		// A retained quota timer is scheduling state, not permission to create
		// another provider attempt before its recorded retry floor.
		if o.Wait != nil && (o.Wait.Paused || o.Wait.RetryNotBefore != "" && now.Before(mustWaitTime(o.Wait.RetryNotBefore))) {
			return nil
		}
		scheduling, err := readPullScheduling(ctx, tx, project, o.PullNumber)
		if err != nil {
			return err
		}
		if scheduling.Paused {
			return nil
		}
		if err := e.requireAutomaticOperation(ctx, tx, o); err != nil {
			var failure *core.Error
			if errors.As(err, &failure) && failure.Status == 403 {
				return nil
			}
			return err
		}
		at, err := attemptRecordingStamp(ctx, tx, o, nil, e.sampleAttemptTime())
		if err != nil {
			return err
		}
		c, revision, err := readConfiguration(ctx, tx, project)
		if err != nil {
			return err
		}
		if c.Paused {
			return nil
		}
		compatible, err := compatibleQueuedConfiguration(ctx, tx, o, c, revision)
		if err != nil {
			return err
		}
		if !compatible {
			return holdOperation(ctx, tx, o, "configuration_changed", at)
		}
		capability, ok := e.capabilities[c.CapabilityID]
		if !ok || e.validateConfiguration(c) != nil {
			return holdOperation(ctx, tx, o, "capability_unavailable", at)
		}
		if o.CapabilityFingerprint != capability.Fingerprint {
			return holdOperation(ctx, tx, o, "capability_changed", at)
		}
		if o.Channel == "cli" {
			due, err := cliAccountRetryDeadline(ctx, tx, capability, now)
			if err != nil {
				return err
			}
			if now.Before(due) {
				return nil
			}
		}
		allowed, err := actorAllowed(ctx, tx, project, o.ActorID, o.WorkerID)
		if err != nil {
			return err
		}
		if !allowed {
			return holdOperation(ctx, tx, o, "authorization_changed", at)
		}
		_, reason, err := boundPolicy(ctx, tx, o)
		if err != nil {
			return err
		}
		if reason != "" {
			return holdOperation(ctx, tx, o, reason, at)
		}
		if _, err := admitRoundControl(ctx, tx, o); err != nil {
			var refusal *core.Error
			if errors.As(err, &refusal) && roundControlRefusal(refusal.Code) {
				return holdOperation(ctx, tx, o, refusal.Code, at)
			}
			return err
		}
		if preferred, err := e.preferredCLIQueued(ctx, tx, o, c); err != nil {
			return err
		} else if preferred {
			return nil
		}
		var repositoryID int64
		if earlier, err := e.earlierQueuedReviewIntentWithWitness(ctx, tx, o, c, revision, nil, witness, false); err != nil {
			return err
		} else if earlier != nil {
			return nil
		}
		if o.Reason == cliDraftWait && o.Revision != draftReadyRevision {
			return nil
		}
		if o.Channel == "cli" {
			var dirty bool
			if err := tx.QueryRowContext(ctx, "SELECT "+comparisonDirtyExists, project, o.PullNumber, o.Channel).Scan(&dirty); err != nil {
				return err
			}
			if dirty {
				return &automaticProjectStateError{adjudicationStorageError()}
			}
		}
		if err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repositoryID); err != nil {
			return err
		}
		if e.publishAttempt != nil {
			if err := validateAttemptProjection(ctx, tx, o); err != nil {
				return err
			}
		}
		var busy int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM review_execution_reservations WHERE provider=? AND action_class=? AND ((account=? AND (action_class='cli' OR repository_id=?)) OR (repository_id=? AND pull_number=?))`, capability.Provider, o.Channel, capability.Account, repositoryID, repositoryID, o.PullNumber).Scan(&busy); err != nil {
			return err
		}
		if busy != 0 {
			return core.Fail("review_busy", "A review reservation is already occupied; no external action was started.", 409)
		}

		result = Attempt{ID: core.NewID("review_attempt"), OperationID: o.ID, ProjectID: project, Provider: capability.Provider, Account: capability.Account, State: "preparing", Revision: 1}
		if _, err = tx.ExecContext(ctx, `INSERT INTO review_execution_attempts(id,operation_id,project_id,provider,account,state,revision,anchor_json,intent,external_id) VALUES(?,?,?,?,?,'preparing',1,'null','','')`, result.ID, o.ID, project, result.Provider, result.Account); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO review_execution_reservations(provider,repository_id,pull_number,action_class,account,attempt_id) VALUES(?,?,?,?,?,?)`, result.Provider, repositoryID, o.PullNumber, o.Channel, result.Account, result.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE review_operations SET state='preparing',reason='',attempt_id=?,revision=revision+1,updated_at=? WHERE id=?`, result.ID, at, o.ID); err != nil {
			return err
		}
		if err = e.transitionRow(ctx, tx, result, "preparing", at); err != nil {
			return err
		}
		return core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.operation_updated", o.ID, o.Revision+1, struct{}{})
	})
	if err == nil {
		e.notifyOperation(id)
	}
	return result, err
}

func holdOperation(ctx context.Context, tx *sql.Tx, o Operation, reason, at string) error {
	_, err := tx.ExecContext(ctx, `UPDATE review_operations SET state='held',reason=?,revision=revision+1,updated_at=? WHERE id=?`, reason, at, o.ID)
	if err != nil {
		return err
	}
	return core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.operation_updated", o.ID, o.Revision+1, struct{}{})
}

func readAttempt(ctx context.Context, tx EvidenceQuery, project, id string) (Attempt, error) {
	var a Attempt
	var anchor string
	err := tx.QueryRowContext(ctx, `SELECT id,operation_id,project_id,provider,account,state,revision,anchor_json,intent,external_id FROM review_execution_attempts WHERE project_id=? AND id=?`, project, id).Scan(&a.ID, &a.OperationID, &a.ProjectID, &a.Provider, &a.Account, &a.State, &a.Revision, &anchor, &a.Intent, &a.ExternalID)
	if errors.Is(err, sql.ErrNoRows) {
		return a, core.Fail("not_found", "The review attempt is unavailable in this project.", 404)
	}
	if err == nil && json.Unmarshal([]byte(anchor), &a.Anchor) != nil {
		return a, newStoredUnavailable(storedReviewAdmission, "Stored review admission is unavailable.")
	}
	return a, err
}

// Admit persists the exact comparison and external intent before the adapter
// may post or start its command. The caller owns fresh queue/allowance proof.
func (e *Engine) Admit(ctx context.Context, project, id string, expectedRevision int64, anchor Anchor, intent string) (Attempt, error) {
	return e.admit(ctx, project, id, expectedRevision, anchor, intent, false)
}

type preparedCLIAdmissionRefusal struct{ error }

func (e *preparedCLIAdmissionRefusal) Unwrap() error { return e.error }

func (e *Engine) admit(ctx context.Context, project, id string, expectedRevision int64, anchor Anchor, intent string, settlePreparedCLI bool) (Attempt, error) {
	observed, err := time.Parse(time.RFC3339Nano, anchor.ObservedAt)
	if err != nil || time.Since(observed) > time.Minute || observed.After(time.Now().Add(5*time.Second)) || anchor.RepositoryID <= 0 || anchor.ParentPullNumber < 0 || anchor.ParentPullNumber > 2147483647 || !safeText(anchor.BaseRef, 256) || anchor.BaseRef == "" || !repository.MatchString(anchor.Repository) || !sha.MatchString(anchor.CandidateSHA) || !sha.MatchString(anchor.BaseSHA) || !sha.MatchString(anchor.ParentSHA) || !sha.MatchString(anchor.MergeBaseSHA) || !hash.MatchString(anchor.PatchSHA256) || !safeText(intent, 4096) {
		return Attempt{}, invalid()
	}
	var result Attempt
	var settlement *preparedCLISettlement
	err = e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		a, err := readAttempt(ctx, tx, project, id)
		if err != nil {
			return err
		}
		if a.Revision != expectedRevision || a.State != "preparing" {
			return conflict()
		}
		o, err := readOperation(ctx, tx, project, a.OperationID)
		if err != nil {
			return err
		}
		if anchor.PullNumber != o.PullNumber || anchor.CandidateSHA != o.HeadSHA {
			return conflict()
		}
		// Preparation may have overlapped a PR pause or a withdrawal of the
		// automatic intent's authority. Recheck in this admission transaction,
		// before recording a possibly issued action.
		if err := requirePullScheduling(ctx, tx, project, o.PullNumber); err != nil {
			return err
		}
		if err := e.requireAutomaticOperation(ctx, tx, o); err != nil {
			// Only a proved malformed selection-to-operation link can
			// release this unused preparation here. Other retained-state and
			// custody refusals keep their original classification.
			var binding *operationSelectionBindingStateError
			if errors.As(err, &binding) {
				return &schedulingStateError{err}
			}
			var schedulingHistory *schedulingHistoryUnavailable
			if settlePreparedCLI && o.Channel == "cli" && intent == "" && !schedulingRefused(err) && errors.As(err, &schedulingHistory) {
				settlement = &preparedCLISettlement{operation: o, attempt: a, anchor: anchor, refusal: err, kind: preparedCLIRefusalScheduling}
				result, err = e.recordPreparedCLISettlement(ctx, tx, settlement)
			}
			return err
		}
		if err := requireSourceObligationsClear(ctx, tx, project, o.PullNumber); err != nil {
			return err
		}
		var repositoryID int64
		if err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repositoryID); err != nil {
			return err
		}
		if repositoryID != anchor.RepositoryID {
			return conflict()
		}
		c, revision, err := readConfiguration(ctx, tx, project)
		if err != nil {
			return err
		}
		allowed, err := actorAllowed(ctx, tx, project, o.ActorID, o.WorkerID)
		if err != nil {
			return err
		}
		compatible, err := compatibleQueuedConfiguration(ctx, tx, o, c, revision, anchor.ParentPullNumber)
		if err != nil {
			return err
		}
		if !allowed || !compatible {
			return conflict()
		}
		capability, ok := e.capabilities[c.CapabilityID]
		if !ok || e.validateConfiguration(c) != nil || capability.Provider != a.Provider || capability.Account != a.Account || capability.Fingerprint != o.CapabilityFingerprint {
			return conflict()
		}
		_, reason, err := boundPolicy(ctx, tx, o)
		if err != nil {
			if settlePreparedCLI && o.Channel == "cli" && intent == "" && isStoredUnavailable(err, storedPolicyHistory) {
				settlement = &preparedCLISettlement{operation: o, attempt: a, anchor: anchor, refusal: err, kind: preparedCLIRefusalPolicy}
				result, err = e.recordPreparedCLISettlement(ctx, tx, settlement)
			}
			return err
		}
		if reason != "" {
			return policyAdmissionConflict()
		}
		if _, err := admitRoundControl(ctx, tx, o); err != nil {
			return err
		}
		state := "active"
		if o.Channel == "hosted" {
			state = "posting"
			if intent == "" {
				return invalid()
			}
		} else if intent != "" {
			return invalid()
		}
		at, err := attemptRecordingStamp(ctx, tx, o, &a, e.sampleAttemptTime())
		if err != nil {
			return err
		}
		a.State = state
		a.Revision++
		a.Anchor = &anchor
		a.Intent = intent
		if _, err = tx.ExecContext(ctx, `UPDATE review_execution_attempts SET state=?,revision=?,anchor_json=?,intent=? WHERE id=?`, a.State, a.Revision, encoded(anchor), intent, a.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE review_operations SET state=?,revision=revision+1,updated_at=? WHERE id=?`, state, at, o.ID); err != nil {
			return err
		}
		if err = e.transitionRow(ctx, tx, a, "admitted", at); err != nil {
			return err
		}
		if err = core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.operation_updated", o.ID, o.Revision+1, struct{}{}); err != nil {
			return err
		}
		result = a
		return nil
	})
	if err == nil {
		e.notifyOperation(result.OperationID)
	} else if settlement != nil {
		if settlement.sequence != 0 {
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			committed, _ := e.readPreparedCLISettlement(readCtx, settlement)
			cancel()
			if committed {
				e.notifyOperation(settlement.operation.ID)
				return settlement.result, nil
			}
		}
		if transientPreparedCLISettlement(err) || ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			// Finish only the bounded, readback-proved local settlement, even
			// when the admitting worker is stopped. This cannot admit work.
			retryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			result, err = e.retryPreparedCLISettlement(retryCtx, settlement)
			cancel()
			if err == nil {
				e.notifyOperation(result.OperationID)
				return result, nil
			}
		}
		// Guard or transaction failures must not enter generic admission
		// settlement, even if the caller is also shutting down.
		return Attempt{}, &preparedCLIAdmissionRefusal{err}
	}
	return result, err
}

// Keep the original request queued when admission could not read its policy
// or automatic scheduling history and its prepared CLI attempt is provably unused.
func (e *Engine) settleCLIAdmissionRefusal(ctx context.Context, tx *sql.Tx, o Operation, a Attempt, anchor Anchor, refusal error) (Attempt, error) {
	if o.Channel != "cli" || o.State != "preparing" || o.AttemptID != a.ID ||
		a.State != "preparing" || a.Revision != 1 || a.Anchor != nil || a.Intent != "" || a.ExternalID != "" {
		return Attempt{}, refusal
	}
	record, err := readCLIAllowanceRecord(ctx, tx, o, a)
	if errors.Is(err, errAllowanceObservationAbsent) {
		return Attempt{}, refusal
	}
	if err != nil {
		return Attempt{}, err
	}
	if record.Observation.Remaining <= 0 || record.Observation.Anchor != anchor {
		return Attempt{}, refusal
	}
	unused, err := untouchedCLIReservation(ctx, tx, o, a, anchor.RepositoryID)
	if err != nil {
		return Attempt{}, err
	}
	if !unused {
		return Attempt{}, refusal
	}
	return e.advanceAttempt(ctx, tx, o, a, "held", "automatic_scheduling_unavailable", "")
}

func untouchedCLIReservation(ctx context.Context, tx *sql.Tx, o Operation, a Attempt, repositoryID int64) (bool, error) {
	var unused bool
	err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM review_execution_reservations WHERE attempt_id=? AND provider=? AND account=? AND repository_id=? AND pull_number=? AND action_class='cli')
		AND EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision=1 AND state='preparing' AND reason='preparing' AND external_id='')
		AND NOT EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision<>1)
		AND NOT EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=?)`,
		a.ID, a.Provider, a.Account, repositoryID, o.PullNumber, a.ID, a.ID, a.ID).Scan(&unused)
	return unused, err
}

const unusedCLISettlementEvent = "review.cli_unused_settlement"

type unusedCLISettlementRecord struct {
	OperationID   string `json:"operation_id"`
	ClaimRevision int64  `json:"claim_revision"`
}

// The driver has finished its exclusively owned preparation without authorizing review.
// Release only the original revision-1 reservation and retain the queued request.
type unusedCLISettlementAck struct {
	attempt  Attempt
	sequence int64
}

func (e *Engine) settleUnusedCLIPreparation(ctx context.Context, original Operation, captured Attempt) error {
	return e.settleUnusedCLIPreparationWithAck(ctx, original, captured, &unusedCLISettlementAck{})
}

func (e *Engine) settleUnusedCLIPreparationWithAck(ctx context.Context, original Operation, captured Attempt, ack *unusedCLISettlementAck) error {
	return e.settleUnusedCLIPreparationWithReason(ctx, original, captured, ack, "automatic_scheduling_unavailable")
}

func (e *Engine) settleUnusedCLIPreparationWithReason(ctx context.Context, original Operation, captured Attempt, ack *unusedCLISettlementAck, reason string) error {
	if reason != "automatic_scheduling_unavailable" && reason != "preparation_failed" {
		return conflict()
	}
	if ack.sequence != 0 {
		committed, err := e.probeUnusedCLISettlementReceipt(ctx, original, captured, ack.attempt, 0, reason)
		if err != nil {
			return err
		}
		if committed {
			e.notifyOperation(captured.OperationID)
			return nil
		}
		*ack = unusedCLISettlementAck{}
	}
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		a, err := readAttempt(ctx, tx, captured.ProjectID, captured.ID)
		if err != nil {
			return err
		}
		o, err := readOperation(ctx, tx, captured.ProjectID, captured.OperationID)
		if err != nil {
			return err
		}
		if a != captured || a.State != "preparing" || a.Revision != 1 || a.Anchor != nil || a.Intent != "" || a.ExternalID != "" ||
			!sameCLIClaim(original, o, a, original.Revision+1) || !sameCLIWait(original.Wait, o.Wait) {
			return conflict()
		}
		var repositoryID int64
		if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, o.ProjectID).Scan(&repositoryID); err != nil {
			return err
		}
		unused, err := untouchedCLIReservation(ctx, tx, o, a, repositoryID)
		if err != nil {
			return err
		}
		_, err = readCLIAllowanceRecord(ctx, tx, o, a)
		if !unused || err == nil {
			return conflict()
		}
		if !errors.Is(err, errAllowanceObservationAbsent) {
			return err
		}
		candidate, err := e.advanceAttempt(ctx, tx, o, a, "held", reason, "")
		if err != nil {
			return err
		}
		record := unusedCLISettlementRecord{OperationID: o.ID, ClaimRevision: o.Revision}
		if err := core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID},
			unusedCLISettlementEvent, a.ID, candidate.Revision, record); err != nil {
			return err
		}
		var receiptSequence int64
		if err := tx.QueryRowContext(ctx, `SELECT last_insert_rowid()`).Scan(&receiptSequence); err != nil {
			return err
		}
		if receiptSequence <= 0 {
			return conflict()
		}
		*ack = unusedCLISettlementAck{attempt: candidate, sequence: receiptSequence}
		return nil
	})
	// A nonzero proposal means the entire transaction callback completed;
	// only then can this caller have lost the acknowledgement of a commit.
	if err != nil && ack.sequence != 0 {
		// The settlement window may have expired after commit. Give
		// this exact read-only acknowledgement check its own short window.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		var committed bool
		if reason == "automatic_scheduling_unavailable" {
			committed = e.readUnusedCLISettlementReceipt(readCtx, original, captured, ack.attempt, ack.sequence)
		} else {
			committed = e.readUnusedCLISettlementReceiptWithReason(readCtx, original, captured, ack.attempt, ack.sequence, reason)
		}
		cancel()
		if committed {
			err = nil
		}
	}
	if err == nil {
		e.notifyOperation(captured.OperationID)
	}
	return err
}

// Reconcile the exact attempt-local settlement receipt without consulting the
// successor. This is acknowledgement only; it cannot grant new work.
func (e *Engine) readUnusedCLISettlementReceipt(ctx context.Context, original Operation, captured, proposed Attempt, sequence int64) bool {
	return e.readUnusedCLISettlementReceiptWithReason(ctx, original, captured, proposed, sequence, "automatic_scheduling_unavailable")
}

func (e *Engine) readUnusedCLISettlementReceiptWithReason(ctx context.Context, original Operation, captured, proposed Attempt, sequence int64, reason string) bool {
	if sequence <= 0 {
		return false
	}
	committed, _ := e.probeUnusedCLISettlementReceipt(ctx, original, captured, proposed, sequence, reason)
	return committed
}

// A rolled-back SQLite sequence can be reused. Match the old attempt's own
// event; absence permits the original CAS, not an unrelated event at that slot.
func scanCLISettlementEvent(ctx context.Context, tx *sql.Tx, project, attemptID, eventType, actor string, revision int64, record any, expectedSequence int64) (bool, error) {
	var storedActor, storedRevision, body, created any
	var count int64
	err := tx.QueryRowContext(ctx, `SELECT actor_id,revision,payload_json,created_at,count(*) OVER ()
		FROM (SELECT actor_id,revision,payload_json,created_at FROM events
		WHERE project_id=? AND resource_id=? AND event_type=? AND (?=0 OR sequence=?) LIMIT 2)`,
		project, attemptID, eventType, expectedSequence, expectedSequence).Scan(&storedActor, &storedRevision, &body, &created, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	stamp, ok := created.(string)
	if count != 1 || storedActor != actor || storedRevision != revision || body != encoded(record) || !ok || !roundTime(stamp) {
		return false, conflict()
	}
	return true, nil
}

func (e *Engine) probeUnusedCLISettlementReceipt(ctx context.Context, original Operation, captured, proposed Attempt, expectedSequence int64, reason string) (bool, error) {
	if original.ProjectID != captured.ProjectID || original.ID != captured.OperationID || original.Channel != "cli" ||
		captured.State != "preparing" || captured.Revision != 1 || captured.Anchor != nil || captured.Intent != "" || captured.ExternalID != "" {
		return false, conflict()
	}
	tx, err := e.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	record := unusedCLISettlementRecord{OperationID: original.ID, ClaimRevision: original.Revision + 1}
	exists, err := scanCLISettlementEvent(ctx, tx, captured.ProjectID, captured.ID, unusedCLISettlementEvent, original.ActorID, proposed.Revision, record, expectedSequence)
	if err != nil || !exists {
		return false, err
	}
	a, err := readAttempt(ctx, tx, captured.ProjectID, captured.ID)
	if err != nil {
		return false, err
	}
	if a != proposed || a.State != "held" || a.Revision != 2 || a.Anchor != nil || a.Intent != "" || a.ExternalID != "" {
		return false, conflict()
	}
	var exact bool
	err = tx.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM review_execution_transitions WHERE attempt_id=?)=2
		AND EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision=1 AND state='preparing' AND reason='preparing' AND external_id='')
		AND EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision=2 AND state='held' AND reason=? AND external_id='')
		AND NOT EXISTS(SELECT 1 FROM review_execution_reservations WHERE attempt_id=?)
		AND NOT EXISTS(SELECT 1 FROM review_cli_preflight WHERE attempt_id=?)
		AND NOT EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=?)`, a.ID, a.ID, a.ID, reason, a.ID, a.ID, a.ID).Scan(&exact)
	if err != nil {
		return false, err
	}
	if !exact {
		return false, conflict()
	}
	return true, nil
}

// Reconcile only the exact guarded transaction whose acknowledgement was
// uncertain. The observations come from one snapshot and cannot grant work.
func (e *Engine) unusedCLISettlementCommitted(ctx context.Context, original Operation, captured, proposed Attempt) bool {
	tx, err := e.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false
	}
	defer tx.Rollback()
	a, err := readAttempt(ctx, tx, captured.ProjectID, captured.ID)
	if err != nil || a != proposed || a.State != "held" || a.Revision != captured.Revision+1 {
		return false
	}
	o, err := readOperation(ctx, tx, captured.ProjectID, captured.OperationID)
	if err != nil || !sameCLIWait(original.Wait, o.Wait) {
		return false
	}
	expectedRevision := original.Revision + 2
	switch {
	case o.State == "queued" && o.AttemptID == "" && o.Reason == "automatic_scheduling_unavailable":
		// The original settlement is still the current operation revision.
	case o.State == "preparing" && o.AttemptID != "" && o.AttemptID != a.ID && o.Reason == "":
		// An ordinary immediate successor can claim after the transaction
		// commits. Prove that claim without treating it as a new permit.
		successor, err := readAttempt(ctx, tx, o.ProjectID, o.AttemptID)
		if err != nil || successor.OperationID != o.ID || successor.State != "preparing" ||
			successor.Revision != 1 || successor.Anchor != nil || successor.Intent != "" ||
			successor.ExternalID != "" || successor.Provider != a.Provider || successor.Account != a.Account {
			return false
		}
		var repositoryID int64
		if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, o.ProjectID).Scan(&repositoryID); err != nil {
			return false
		}
		unused, err := untouchedCLIReservation(ctx, tx, o, successor, repositoryID)
		if err != nil || !unused {
			return false
		}
		expectedRevision++
	default:
		return false
	}
	// Compare the same immutable claim fields as the settlement writer.
	claimed := o
	claimed.State, claimed.AttemptID = "preparing", captured.ID
	if !sameCLIClaim(original, claimed, captured, expectedRevision) {
		return false
	}
	var exact bool
	err = tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision=? AND state='held' AND reason='automatic_scheduling_unavailable' AND external_id='')
		AND NOT EXISTS(SELECT 1 FROM review_execution_reservations WHERE attempt_id=?)
		AND NOT EXISTS(SELECT 1 FROM review_cli_preflight WHERE attempt_id=?)
		AND NOT EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=?)`,
		a.ID, a.Revision, a.ID, a.ID, a.ID).Scan(&exact)
	return err == nil && exact
}

func sameCLIClaim(original, current Operation, a Attempt, expectedRevision int64) bool {
	return original.Channel == "cli" && current.Channel == "cli" &&
		original.ProjectID == current.ProjectID && current.ProjectID == a.ProjectID &&
		original.ID == current.ID && current.ID == a.OperationID &&
		original.ActorID == current.ActorID && original.WorkerID == current.WorkerID &&
		original.ConfigurationRevision == current.ConfigurationRevision && original.PolicyRevision == current.PolicyRevision &&
		original.CapabilityFingerprint == current.CapabilityFingerprint && original.PullNumber == current.PullNumber &&
		original.HeadSHA == current.HeadSHA && original.AllowOutOfOrder == current.AllowOutOfOrder &&
		original.OverrideFileLimit == current.OverrideFileLimit && current.State == "preparing" && current.AttemptID == a.ID &&
		current.Revision == expectedRevision
}

func sameCLIWait(original, current *OperationWait) bool {
	if original == nil || current == nil {
		return original == current
	}
	return original.BaselineAttemptID == current.BaselineAttemptID &&
		original.RetryNotBefore == current.RetryNotBefore && original.Paused == current.Paused
}

func safeText(s string, max int) bool {
	if len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\t' && r != '\r' && r != '\n' {
			return false
		}
	}
	return true
}

func (e *Engine) transitionRow(ctx context.Context, tx *sql.Tx, a Attempt, reason, at string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO review_execution_transitions(attempt_id,revision,state,reason,external_id,created_at) VALUES(?,?,?,?,?,?)`, a.ID, a.Revision, a.State, reason, a.ExternalID, at)
	if err == nil && e.publishAttempt != nil {
		return e.publishAttempt(ctx, tx, a)
	}
	return err
}

// Advance records one guarded transition. Uncertain attempts retain both
// reservations; no retry, lease expiry or restart silently spends another run.
func (e *Engine) Advance(ctx context.Context, project, id string, expectedRevision int64, state, reason, externalID string) (Attempt, error) {
	if !identifier.MatchString(reason) || externalID != "" && !identifier.MatchString(externalID) {
		return Attempt{}, invalid()
	}
	var result Attempt
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		a, err := readAttempt(ctx, tx, project, id)
		if err != nil {
			return err
		}
		if a.Revision != expectedRevision || !allowedTransition(a.State, state) {
			return conflict()
		}
		if a.ExternalID != "" && externalID != "" && externalID != a.ExternalID {
			return conflict()
		}
		o, err := readOperation(ctx, tx, project, a.OperationID)
		if err != nil {
			return err
		}
		result, err = e.advanceAttempt(ctx, tx, o, a, state, reason, externalID)
		return err
	})
	if err == nil {
		e.notifyOperation(result.OperationID)
	}
	return result, err
}

// advanceAttempt records a transition for the attempt and operation already
// checked in this write transaction.
func (e *Engine) advanceAttempt(ctx context.Context, tx *sql.Tx, o Operation, a Attempt, state, reason, externalID string) (Attempt, error) {
	return e.advanceAttemptWithCLIPause(ctx, tx, o, a, state, reason, externalID, false)
}

func (e *Engine) advanceAttemptWithCLIPause(ctx context.Context, tx *sql.Tx, o Operation, a Attempt, state, reason, externalID string, cliBeforeStart bool) (Attempt, error) {
	at, err := attemptRecordingStamp(ctx, tx, o, &a, e.sampleAttemptTime())
	if err != nil {
		return Attempt{}, err
	}
	if externalID != "" {
		a.ExternalID = externalID
	}
	if a.State == "posting" && state == "active" && a.ExternalID == "" {
		return Attempt{}, invalid()
	}
	a.State = state
	a.Revision++
	if _, err = tx.ExecContext(ctx, `UPDATE review_execution_attempts SET state=?,revision=?,external_id=? WHERE id=?`, state, a.Revision, a.ExternalID, a.ID); err != nil {
		return Attempt{}, err
	}
	operationState, operationAttempt := state, o.AttemptID
	if cliBeforeStart {
		operationState, operationAttempt = "queued", ""
	}
	// Only an unused preparation may detach and retain the same queued intent.
	retainQueued := o.Channel == "cli" && reason == cliDraftWait || reason == "pull_scheduling_paused" || reason == "automation_authorization_changed" || reason == "automatic_scheduling_unavailable"
	if retainQueued && state == "held" && o.State == "preparing" && o.AttemptID == a.ID && a.Anchor == nil && a.Intent == "" && a.ExternalID == "" {
		operationState, operationAttempt = "queued", ""
	}
	if _, err = tx.ExecContext(ctx, `UPDATE review_operations SET state=?,revision=revision+1,reason=?,attempt_id=?,updated_at=? WHERE id=?`, operationState, reason, operationAttempt, at, a.OperationID); err != nil {
		return Attempt{}, err
	}
	if state != "posting" && state != "active" && state != "uncertain" {
		if _, err = tx.ExecContext(ctx, `DELETE FROM review_execution_reservations WHERE attempt_id=?`, a.ID); err != nil {
			return Attempt{}, err
		}
	}
	if err = e.transitionRow(ctx, tx, a, reason, at); err != nil {
		return Attempt{}, err
	}
	if err = core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.operation_updated", o.ID, o.Revision+1, struct{}{}); err != nil {
		return Attempt{}, err
	}
	if state == "completed" {
		if err = refreshComparisonProof(ctx, tx, a.ProjectID, a.OperationID); err != nil {
			return Attempt{}, err
		}
		if err = completeRoundControl(ctx, tx, a.ProjectID, a.OperationID); err != nil {
			return Attempt{}, err
		}
	}
	return a, nil
}

func allowedTransition(from, to string) bool {
	switch from {
	case "preparing":
		return to == "held" || to == "failed" || to == "cancelled" || to == "rate_limited"
	case "posting":
		return to == "active" || to == "uncertain" || to == "failed" || to == "rate_limited"
	case "active":
		return to == "completed" || to == "failed" || to == "cancelled" || to == "rate_limited" || to == "uncertain"
	case "uncertain":
		return to == "active" || to == "completed" || to == "failed" || to == "cancelled" || to == "rate_limited"
	}
	return false
}

// Optional allowance evidence can preserve a proven unused wait, but corrupt
// evidence must not prevent safe cancellation of undispatched preparation.
// Actual database and context failures still abort the recovery transaction.
func interruptedAllowanceUnavailable(err error) bool {
	if errors.Is(err, sql.ErrNoRows) || storedAllowanceUnavailable(err) {
		return true
	}
	return isStoredUnavailable(err, storedHostedObservation)
}

// RecoverInterrupted runs once before a new supervisor accepts work. It never
// restarts a possibly dispatched action. Hosted recovery uses its retained
// marker; interrupted CLI work remains uncertain until evidence settles it.
func (e *Engine) RecoverInterrupted(ctx context.Context) error {
	// The daemon also reaches this entry point when no drivers are configured.
	// Preserve replayable Hosted preparation just as the supervisor startup does.
	skipped, err := e.reconcilePreparingDrivers(ctx, nil)
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	return e.recoverInterrupted(ctx, skipped)
}

// Startup exclusions preserve only preparations whose original replay driver is
// absent. They do not release reservations or authorize replacement work.
func (e *Engine) recoverInterrupted(ctx context.Context, skipped map[string]bool) error {
	return e.recoverInterruptedSelected(ctx, skipped, nil)
}

func (e *Engine) recoverInterruptedSelected(ctx context.Context, skipped, selected map[string]bool) error {
	var changed []string
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT project_id,id FROM review_execution_attempts WHERE state IN ('preparing','posting','active') ORDER BY id`)
		if err != nil {
			return err
		}
		type identity struct{ project, id string }
		var ids []identity
		for rows.Next() {
			var x identity
			if err = rows.Scan(&x.project, &x.id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, x)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		now := e.sampleAttemptTime()
		for _, x := range ids {
			if skipped[x.id] || selected != nil && !selected[x.id] {
				continue
			}
			a, err := readAttempt(ctx, tx, x.project, x.id)
			if err != nil {
				if isStoredUnavailable(err, storedReviewAdmission) {
					slog.WarnContext(ctx, "Interrupted attempt authority unavailable", "attempt_id", x.id, "project_id", x.project)
					continue
				}
				return err
			}
			if selected != nil && a.State != "preparing" {
				continue
			}
			o, err := readOperation(ctx, tx, x.project, a.OperationID)
			if err != nil {
				// Corrupt authority stays reserved; it cannot prevent unrelated
				// projects from recovering or authorize a replacement attempt.
				if isStoredUnavailable(err, storedOperationIdentity) || isRetainedOperationDecodeError(err) || isWaitUnavailable(err) {
					slog.WarnContext(ctx, "Interrupted operation authority unavailable", "operation_id", a.OperationID, "attempt_id", a.ID)
					continue
				}
				return err
			}
			if a.State == "preparing" && o.Channel == "hosted" {
				requeued, err := e.recoverUnqueriedHostedRetry(ctx, tx, o, a)
				if err != nil {
					return err
				}
				if requeued {
					changed = append(changed, o.ID)
					continue
				}
				record, readErr := readHostedAllowanceRecord(ctx, tx, o, a)
				if readErr != nil && !interruptedAllowanceUnavailable(readErr) {
					return readErr
				}
				if readErr == nil && record.Input.Observation.State == "cooldown_observed" && record.Input.Observation.RetryNotBefore.After(e.sampleExecutionTime()) {
					_, scheduleErr := e.scheduleHostedCooldown(ctx, tx, x.project, x.id, a.Revision)
					if scheduleErr == nil {
						changed = append(changed, a.OperationID)
						continue
					}
					var refusal *core.Error
					if !errors.As(scheduleErr, &refusal) || refusal.Code != "review_cooldown_elapsed" {
						return scheduleErr
					}
				}
			}
			if a.State == "preparing" && o.Channel == "cli" {
				record, readErr := readCLIAllowanceRecord(ctx, tx, o, a)
				if readErr != nil && !interruptedAllowanceUnavailable(readErr) {
					return readErr
				}
				if readErr == nil && record.Observation.Remaining == 0 {
					if _, err := e.scheduleCLICooldown(ctx, tx, x.project, x.id, a.Revision); err != nil {
						return err
					}
					changed = append(changed, a.OperationID)
					continue
				}
			}
			at, err := attemptRecordingStamp(ctx, tx, o, &a, now)
			if err != nil {
				return err
			}
			state := "uncertain"
			if a.State == "preparing" {
				state = "cancelled"
			}
			a.State = state
			a.Revision++
			if _, err = tx.ExecContext(ctx, `UPDATE review_execution_attempts SET state=?,revision=? WHERE id=?`, state, a.Revision, a.ID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE review_operations SET state=?,reason='supervisor_interrupted',revision=revision+1,updated_at=? WHERE id=?`, state, at, a.OperationID); err != nil {
				return err
			}
			if state == "cancelled" {
				if _, err = tx.ExecContext(ctx, `DELETE FROM review_execution_reservations WHERE attempt_id=?`, a.ID); err != nil {
					return err
				}
			}
			if err = e.transitionRow(ctx, tx, a, "supervisor_interrupted", at); err != nil {
				return err
			}
			if err = core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.operation_updated", o.ID, o.Revision+1, struct{}{}); err != nil {
				return err
			}
			changed = append(changed, a.OperationID)
		}
		return nil
	})
	if err == nil {
		for _, id := range changed {
			e.notifyOperation(id)
		}
	}
	return err
}

func (e *Engine) holdOperation(ctx context.Context, tx *sql.Tx, o Operation, reason, at string) error {
	return holdOperation(ctx, tx, o, reason, at)
}
