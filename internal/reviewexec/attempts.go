package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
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

// StartAttempt reserves the external target and the channel's account scope:
// CLI is account-wide; Hosted is per repository on that account.
// It does no provider work; preparing has not authorized an external action.
func (e *Engine) StartAttempt(ctx context.Context, project, id string) (Attempt, error) {
	return e.startAttempt(ctx, project, id, 0)
}

func (e *Engine) startAttempt(ctx context.Context, project, id string, draftReadyRevision int64) (Attempt, error) {
	var result Attempt
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		o, err := readOperation(ctx, tx, project, id)
		if err != nil {
			return err
		}
		if o.State != "queued" {
			return conflict()
		}
		scheduling, err := readPullScheduling(ctx, tx, project, o.PullNumber)
		if err != nil {
			return err
		}
		if scheduling.Paused {
			return nil
		}
		if err := e.requireAutomaticOperation(ctx, tx, o); err != nil {
			// A consumed continuation is never returned to the pool. Permanent
			// invalidation after selection must settle its queued child instead
			// of turning every supervisor pass into the same refusal.
			if reason := continuationRefusalReason(err); reason != "" {
				var linked bool
				if lookupErr := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_continuations WHERE project_id=? AND child_operation=?)`, project, o.ID).Scan(&linked); lookupErr != nil {
					return lookupErr
				}
				if linked {
					return e.holdOperation(ctx, tx, o, reason, stamp())
				}
			}
			var failure *core.Error
			if errors.As(err, &failure) && failure.Status == 403 {
				return nil
			}
			return err
		}
		if err := requireExternalHostedSettled(ctx, tx, project, o.PullNumber, o.Channel); err != nil {
			var refusal *core.Error
			if errors.As(err, &refusal) && refusal.Code == "external_hosted_pending" {
				return e.holdOperation(ctx, tx, o, refusal.Code, stamp())
			}
			return err
		}
		now := e.sampleExecutionTime()
		ready, err := intentWaitElapsed(ctx, tx, o, now)
		if err != nil {
			return err
		}
		if !ready {
			return nil
		}
		if o.Wait != nil && (o.Wait.Paused) {
			return nil
		}
		if o.Wait != nil && o.Wait.SourceRetry != nil && e.sampleExecutionTime().Before(mustWaitTime(o.Wait.SourceRetry.RetryNotBefore)) {
			return nil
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
			return e.holdOperation(ctx, tx, o, "configuration_changed", at)
		}
		capability, ok := e.capabilities[c.CapabilityID]
		if !ok || e.validateConfiguration(c) != nil {
			return e.holdOperation(ctx, tx, o, "capability_unavailable", at)
		}
		if !capability.matchesOperation(o.Channel, o.CapabilityFingerprint) {
			return e.holdOperation(ctx, tx, o, "capability_changed", at)
		}
		pooled := capability.cliPooled(o.Channel)
		if !pooled && o.Wait != nil && now.Before(mustWaitTime(o.Wait.RetryNotBefore)) {
			return nil
		}
		if ready, err := e.sourceCandidateDue(ctx, tx, o, c); err != nil {
			return err
		} else if !ready {
			return nil
		}
		if waiting, err := e.cancelledHostedCooldownPending(ctx, tx, o, c, now); err != nil {
			return err
		} else if waiting {
			return nil
		}
		if o.Channel == "cli" {
			account, retryAt, err := e.availableCLIAccount(ctx, tx, capability, pooled, now, project)
			if err != nil {
				return err
			}
			if account == "" {
				if !retryAt.IsZero() {
					return nil
				}
				return core.Fail("review_busy", "A review reservation is already occupied; no external action was started.", 409)
			}
			capability.Account = account
		}
		allowed, err := actorAllowed(ctx, tx, project, o.ActorID, o.WorkerID)
		if err != nil {
			return err
		}
		if !allowed {
			return e.holdOperation(ctx, tx, o, "authorization_changed", at)
		}
		_, reason, err := boundPolicy(ctx, tx, o)
		if err != nil {
			return err
		}
		if reason != "" {
			return e.holdOperation(ctx, tx, o, reason, at)
		}
		if _, err := admitRoundControl(ctx, tx, o); err != nil {
			var refusal *core.Error
			if errors.As(err, &refusal) && (refusal.Code == "review_held" || roundControlRefusal(refusal.Code)) {
				return e.holdOperation(ctx, tx, o, preparationReason(err), at)
			}
			return err
		}
		if o.Reason == cliDraftWait && o.Revision != draftReadyRevision {
			return nil
		}
		var repositoryID int64
		if earlier, err := e.earlierQueuedReviewIntent(ctx, tx, o, c, revision); err != nil {
			return err
		} else if earlier != nil {
			return nil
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
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM review_execution_reservations WHERE provider=? AND action_class=? AND ((account=? AND execution_ended_at='' AND action_class='hosted' AND repository_id=? AND NOT `+hostedConfirmedRunningSQL("review_execution_reservations.attempt_id")+`) OR (repository_id=? AND pull_number=?))`, capability.Provider, o.Channel, capability.Account, repositoryID, repositoryID, o.PullNumber).Scan(&busy); err != nil {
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
	observed, err := time.Parse(time.RFC3339Nano, anchor.ObservedAt)
	if err != nil || time.Since(observed) > time.Minute || observed.After(time.Now().Add(5*time.Second)) || anchor.RepositoryID <= 0 || anchor.ParentPullNumber < 0 || anchor.ParentPullNumber > 2147483647 || !safeText(anchor.BaseRef, 256) || anchor.BaseRef == "" || !repository.MatchString(anchor.Repository) || !sha.MatchString(anchor.CandidateSHA) || !sha.MatchString(anchor.BaseSHA) || !sha.MatchString(anchor.ParentSHA) || !sha.MatchString(anchor.MergeBaseSHA) || !hash.MatchString(anchor.PatchSHA256) || !safeText(intent, 4096) {
		return Attempt{}, invalid()
	}
	var result Attempt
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
			return err
		}
		if err := e.requireHostedContinuationAnchor(ctx, tx, o, anchor); err != nil {
			return err
		}
		if err := requireSourceObligationsClear(ctx, tx, project, o.PullNumber); err != nil {
			return err
		}
		var repositoryID int64
		if err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repositoryID); err != nil {
			return err
		}
		if err := requireExternalHostedSettled(ctx, tx, project, o.PullNumber, o.Channel); err != nil {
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
		if !ok || e.validateConfiguration(c) != nil || !capability.matchesAttempt(o, a) {
			return conflict()
		}
		policy, reason, err := boundPolicy(ctx, tx, o)
		if err != nil {
			return err
		}
		if reason != "" {
			return policyAdmissionConflict()
		}
		if err := checkIncomingRoutesForReview(ctx, tx, project, o.PullNumber, policy.Policy); err != nil {
			return err
		}
		if _, err := admitRoundControl(ctx, tx, o); err != nil {
			return err
		}
		if o.Channel == "cli" {
			if err := e.requireCLIAdmissionCapacity(ctx, tx, o, a); err != nil {
				return err
			}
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
	}
	return result, err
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

func (e *Engine) transitionRow(ctx context.Context, tx *sql.Tx, a Attempt, reason, at string, refusal ...*SourceRefusal) error {
	var facts *SourceRefusal
	if len(refusal) > 0 {
		facts = refusal[0]
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO review_execution_transitions(attempt_id,revision,state,reason,external_id,created_at,source_refusal_json) VALUES(?,?,?,?,?,?,?)`, a.ID, a.Revision, a.State, reason, a.ExternalID, at, sourceRefusalJSON(facts))
	if err == nil && e.publishAttempt != nil {
		return e.publishAttempt(ctx, tx, a)
	}
	return err
}

// Advance records one guarded transition. Uncertain attempts retain both
// reservations; no retry, lease expiry or restart silently spends another run.
func (e *Engine) Advance(ctx context.Context, project, id string, expectedRevision int64, state, reason, externalID string) (Attempt, error) {
	return e.advanceWithSourceRefusal(ctx, project, id, expectedRevision, state, reason, externalID, nil)
}

func (e *Engine) advanceWithSourceRefusal(ctx context.Context, project, id string, expectedRevision int64, state, reason, externalID string, refusal *SourceRefusal) (Attempt, error) {
	return e.advanceGuarded(ctx, project, id, expectedRevision, state, reason, externalID, refusal, nil)
}

type attemptAdvanceGuard func(context.Context, *sql.Tx, Attempt, Operation) error

func (e *Engine) advanceGuarded(ctx context.Context, project, id string, expectedRevision int64, state, reason, externalID string, refusal *SourceRefusal, guard attemptAdvanceGuard) (Attempt, error) {
	if reason == HostedFinishedIncompleteReason && (state != "failed" || guard == nil) || reason == CLIUsablePartialReason && state != "failed" {
		return Attempt{}, invalid()
	}
	if !identifier.MatchString(reason) || externalID != "" && !identifier.MatchString(externalID) || reason == sourceGateReason && (guard == nil || state != "held" || externalID != "") {
		return Attempt{}, invalid()
	}
	var result Attempt
	checkpointQueued := false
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
		if !validSourceRefusal(refusal, state, reason, o.PullNumber) || reason == CLIUsablePartialReason && o.Channel != "cli" {
			return invalid()
		}
		if guard != nil {
			if err := guard(ctx, tx, a, o); err != nil {
				return err
			}
		}
		at, err := attemptRecordingStamp(ctx, tx, o, &a, e.sampleAttemptTime())
		if err != nil {
			return err
		}
		if externalID != "" {
			a.ExternalID = externalID
		}
		if a.State == "posting" && state == "active" && a.ExternalID == "" {
			return invalid()
		}
		a.State = state
		a.Revision++
		if _, err = tx.ExecContext(ctx, `UPDATE review_execution_attempts SET state=?,revision=?,external_id=? WHERE id=?`, state, a.Revision, a.ExternalID, a.ID); err != nil {
			return err
		}
		operationState, operationAttempt := state, o.AttemptID
		retainQueued := o.Channel == "cli" && (reason == cliDraftWait || reason == CLICapacityBusyReason) || reason == "pull_scheduling_paused" || reason == "automation_authorization_changed" || reason == sourceGateReason
		if retainQueued && state == "held" && o.State == "preparing" && o.AttemptID == a.ID && a.Anchor == nil && a.Intent == "" && a.ExternalID == "" {
			operationState, operationAttempt = "queued", ""
		}
		if _, err = tx.ExecContext(ctx, `UPDATE review_operations SET state=?,revision=revision+1,reason=?,attempt_id=?,updated_at=? WHERE id=?`, operationState, reason, operationAttempt, at, a.OperationID); err != nil {
			return err
		}
		if state != "posting" && state != "active" && state != "uncertain" {
			if _, err = tx.ExecContext(ctx, `DELETE FROM review_execution_reservations WHERE attempt_id=?`, a.ID); err != nil {
				return err
			}
		}
		if err = e.transitionRow(ctx, tx, a, reason, at, refusal); err != nil {
			return err
		}
		settled := o
		settled.State, settled.Reason = operationState, reason
		partialNotice, err := e.publishPartialFindingsNotice(ctx, tx, settled, a.Provider, state)
		if err != nil {
			return err
		}
		if e.publishQueue != nil && operationState == state && !partialNotice {
			if err = publishStoppedOperationNotice(ctx, tx, o, state, reason, false); err != nil {
				return err
			}
		}
		if o.Channel == "hosted" && state == "uncertain" && reason == "hosted_finished_inventory_unproven" {
			if err = e.publishCaptureAttentionNotice(ctx, tx, o, a); err != nil {
				return err
			}
		}
		if state == "completed" || state == "failed" && reason == CLIUsablePartialReason {
			checkpointQueued, err = e.finalizeSettledAdjudication(ctx, tx, settled, a, at)
			if err != nil {
				return err
			}
		}
		if state == "completed" {
			if err = refreshComparisonProof(ctx, tx, project, a.OperationID); err != nil {
				return err
			}
			if err = completeRoundControl(ctx, tx, project, a.OperationID); err != nil {
				return err
			}
			if err = e.publishCompletionNotice(ctx, tx, o, a.Provider); err != nil {
				return err
			}
		}
		if err = core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.operation_updated", o.ID, o.Revision+1, struct{}{}); err != nil {
			return err
		}
		result = a
		return nil
	})
	if err == nil {
		e.notifyOperation(result.OperationID)
		if checkpointQueued {
			e.wakeCheckpoints()
		}
	}
	return result, err
}

// Only an actionable, finished-but-unverified Hosted result enters this path.
// Original operation/reason identity makes recovery and observer reentry quiet.
func (e *Engine) publishCaptureAttentionNotice(ctx context.Context, tx *sql.Tx, operation Operation, attempt Attempt) error {
	if e.publishQueue == nil {
		return nil
	}
	if attempt.Anchor == nil || attempt.ProjectID != operation.ProjectID || attempt.Anchor.PullNumber != operation.PullNumber {
		return adjudicationStorageError()
	}
	label, link, ok := completedReviewContext(attempt.Provider, attempt.Anchor.Repository, operation.PullNumber)
	if !ok {
		return adjudicationStorageError()
	}
	const reason = "hosted_finished_inventory_unproven"
	body := fmt.Sprintf("%s Hosted capture needs attention for PR #%d.\nThe provider has finished, but the complete findings inventory could not be verified. The review remains unresolved.\nGitHub: %s\nOperation: %s\nReason: %s", label, operation.PullNumber, link, operation.ID, reason)
	scope := core.Scope{ProjectID: operation.ProjectID, PrincipalID: operation.ActorID, WorkerID: operation.WorkerID}
	attention := inbox.Attention{PullNumber: operation.PullNumber, Lane: operation.Channel, Kind: inbox.AttentionCapture, OperationID: operation.ID}
	return reviews.PublishFollowerNotice(ctx, tx, scope, operation.PullNumber, "review-capture-attention:"+operation.ID+":"+reason, body, attention)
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

func interruptedAllowanceUnavailable(err error) bool {
	if errors.Is(err, sql.ErrNoRows) || storedAllowanceUnavailable(err) {
		return true
	}
	return isStoredUnavailable(err, storedHostedObservation)
}

// RecoverInterrupted runs once before a new supervisor accepts work. It never
// restarts a possibly dispatched action. Hosted recovery uses its retained
// marker; confirmed Hosted work hands off to its observer without changing
// provider state. Interrupted CLI work remains uncertain until evidence settles it.
func (e *Engine) RecoverInterrupted(ctx context.Context) error {
	skipped, err := e.reconcilePreparingDrivers(ctx, nil)
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	return e.recoverInterrupted(ctx, skipped)
}

func (e *Engine) recoverInterrupted(ctx context.Context, skipped map[string]bool) error {
	return e.recoverInterruptedSelected(ctx, skipped, nil)
}

// Startup exclusions preserve preparations whose original replay driver is absent.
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
		now := e.sampleAttemptTime()
		if len(ids) == 0 {
			return e.endRestartedCLIExecutions(ctx, tx, now)
		}
		for _, x := range ids {
			if skipped[x.id] || selected != nil && !selected[x.id] {
				continue
			}
			a, err := readAttempt(ctx, tx, x.project, x.id)
			if err != nil {
				return err
			}
			if selected != nil && a.State != "preparing" {
				continue
			}
			o, err := readOperation(ctx, tx, x.project, a.OperationID)
			if err != nil {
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
			interruptedPreparation := a.State == "preparing" && a.Anchor == nil && a.Intent == "" && a.ExternalID == ""
			state, reason := "uncertain", "supervisor_interrupted"
			if a.State == "active" && o.Channel == "hosted" {
				confirmed, err := confirmedHostedRestart(ctx, tx, a, o)
				if err != nil {
					return err
				}
				if confirmed {
					// This is local observer ownership, not another provider action.
					// A retained handoff already selects the same observer on restart.
					if o.Reason == "supervisor_resumed" || o.Reason == "trigger_recovered" {
						continue
					}
					state, reason = "active", "supervisor_resumed"
				}
			}
			if a.State == "preparing" {
				state = "cancelled"
			}
			a.State = state
			a.Revision++
			if _, err = tx.ExecContext(ctx, `UPDATE review_execution_attempts SET state=?,revision=? WHERE id=?`, state, a.Revision, a.ID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE review_operations SET state=?,reason=?,revision=revision+1,updated_at=? WHERE id=?`, state, reason, at, a.OperationID); err != nil {
				return err
			}
			if state == "cancelled" {
				if _, err = tx.ExecContext(ctx, `DELETE FROM review_execution_reservations WHERE attempt_id=?`, a.ID); err != nil {
					return err
				}
			}
			if err = e.transitionRow(ctx, tx, a, reason, at); err != nil {
				return err
			}
			if e.publishQueue != nil && interruptedPreparation {
				if err = publishStoppedOperationNotice(ctx, tx, o, state, reason, true); err != nil {
					return err
				}
			}
			if err = core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.operation_updated", o.ID, o.Revision+1, struct{}{}); err != nil {
				return err
			}
			changed = append(changed, a.OperationID)
		}
		return e.endRestartedCLIExecutions(ctx, tx, now)
	})
	if err == nil {
		for _, id := range changed {
			e.notifyOperation(id)
		}
	}
	return err
}

// endRestartedCLIExecutions records the restart as proof that every uncertain
// CLI process of a previous instance ended. It frees account capacity only; the
// PR reservation stays until the result is recovered or restart-settled.
func (e *Engine) endRestartedCLIExecutions(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if !e.restartEndsCLI {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE review_execution_reservations SET execution_ended_at=? WHERE action_class='cli' AND execution_ended_at='' AND attempt_id IN (SELECT a.id FROM review_execution_attempts a JOIN review_operations o ON o.attempt_id=a.id AND o.id=a.operation_id WHERE a.state='uncertain' AND o.channel='cli')`, now.UTC().Format(time.RFC3339Nano))
	return err
}

// confirmedHostedRestart proves only that the original external trigger was
// recorded and still owns its reservation. No current policy, capability or
// provider liveness is inferred: already-issued work must remain observable.
func confirmedHostedRestart(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) (bool, error) {
	unproven := func(err error) (bool, error) {
		var failure *core.Error
		if errors.As(err, &failure) && (failure.Code == "review_conflict" || failure.Code == "storage_unavailable" || failure.Code == "review_settlement_unavailable") {
			return false, nil
		}
		return false, err
	}
	if _, _, err := readHostedPostingAttempt(ctx, tx, a.ProjectID, a.ID); err != nil {
		return unproven(err)
	}
	if _, err := readHostedAdmissionTime(ctx, tx, a, o); err != nil {
		return unproven(err)
	}
	if err := validateConfirmedHostedSettlement(ctx, tx, a, o); err != nil {
		return unproven(err)
	}
	var state, reason, external string
	if err := tx.QueryRowContext(ctx, `SELECT state,reason,external_id FROM review_execution_transitions WHERE attempt_id=? AND revision=?`, a.ID, a.Revision).Scan(&state, &reason, &external); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if state != "active" || reason != o.Reason || external != a.ExternalID {
		return false, nil
	}
	switch reason {
	case "trigger_recorded", "trigger_posted", "trigger_recovered", "supervisor_resumed":
	default:
		return false, nil
	}
	var provider, account, channel string
	var repository, pull int64
	if err := tx.QueryRowContext(ctx, `SELECT provider,account,action_class,repository_id,pull_number FROM review_execution_reservations WHERE attempt_id=?`, a.ID).Scan(&provider, &account, &channel, &repository, &pull); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return provider == a.Provider && account == a.Account && channel == o.Channel && repository == a.Anchor.RepositoryID && pull == a.Anchor.PullNumber, nil
}
