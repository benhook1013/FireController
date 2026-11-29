package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

// ExecutionContext is trusted local admission state, not dispatch permission.
// Source identity, fresh allowance and workspace checks remain the driver's job.
type ExecutionContext struct {
	Operation        Operation
	Configuration    Configuration
	Policy           PolicyRecord
	RepositoryID     int64
	RoundsConfigured bool
}

func boundPolicy(ctx context.Context, tx *sql.Tx, operation Operation) (PolicyRecord, string, error) {
	if operation.PolicyRevision < 1 {
		return PolicyRecord{}, "policy_unbound", nil
	}
	policy, err := readPolicy(ctx, tx, operation.ProjectID)
	if err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Code == "reviews_policy_unconfigured" {
			return PolicyRecord{}, "policy_unconfigured", nil
		}
		return PolicyRecord{}, "", err
	}
	if slices.Contains(policy.Policy.PausedChannels, operation.Channel) {
		return policy, "policy_paused", nil
	}
	if policy.Revision != operation.PolicyRevision {
		return policy, "policy_changed", nil
	}
	return policy, "", nil
}

func policyAdmissionConflict() error {
	return core.Fail("review_conflict", "The bound project review policy is unavailable, changed or paused; request review again.", 409)
}

func (e *Engine) currentExecutionContext(ctx context.Context, tx *sql.Tx, operation Operation) (ExecutionContext, error) {
	return e.executionContext(ctx, tx, operation, false)
}

// A cooldown is retained negative evidence, not admission. Project or pull
// pause may delay its retry without discarding it; other authority checks still apply.
func (e *Engine) executionContext(ctx context.Context, tx *sql.Tx, operation Operation, retainCooldown bool) (ExecutionContext, error) {
	return e.executionContextForRetention(ctx, tx, operation, retainCooldown, false)
}

func (e *Engine) executionContextForRetention(ctx context.Context, tx *sql.Tx, operation Operation, retainCooldown, recoverCooldown bool) (ExecutionContext, error) {
	recoverCooldown = recoverCooldown && retainCooldown && operation.Channel == "hosted"
	acceptsNegativeHold := func(err error, code string) bool {
		var failure *core.Error
		return recoverCooldown && errors.As(err, &failure) && failure.Code == code
	}
	result := ExecutionContext{Operation: operation}
	if err := requirePullScheduling(ctx, tx, operation.ProjectID, operation.PullNumber); err != nil {
		var pause *core.Error
		if !retainCooldown || operation.Channel != "hosted" || !errors.As(err, &pause) || pause.Code != "pull_scheduling_paused" {
			return ExecutionContext{}, err
		}
	}
	if err := e.requireAutomaticOperation(ctx, tx, operation); err != nil {
		if !acceptsNegativeHold(err, "automation_authorization_changed") {
			return ExecutionContext{}, err
		}
		disabled, proofErr := provedHostedAutomaticDisableForCooldown(ctx, tx, operation)
		if proofErr != nil {
			return ExecutionContext{}, proofErr
		}
		if !disabled {
			return ExecutionContext{}, err
		}
	}
	if err := requireSourceObligationsClear(ctx, tx, operation.ProjectID, operation.PullNumber); err != nil {
		return ExecutionContext{}, err
	}
	configuration, revision, err := readConfiguration(ctx, tx, operation.ProjectID)
	if err != nil {
		return ExecutionContext{}, err
	}
	if retainCooldown {
		// Only ignore the current pause bit. The history validator still checks
		// every revision and rejects source or capability changes across pauses.
		configuration.Paused = false
	}
	compatible, err := compatibleQueuedConfiguration(ctx, tx, operation, configuration, revision)
	if err != nil {
		return ExecutionContext{}, err
	}
	if !compatible || e.validateConfiguration(configuration) != nil || !slices.Contains(configuration.Queue, operation.PullNumber) || !slices.Contains(configuration.Channels, operation.Channel) {
		return ExecutionContext{}, conflict()
	}
	capability := e.capabilities[configuration.CapabilityID]
	if operation.CapabilityFingerprint != capability.Fingerprint {
		return ExecutionContext{}, conflict()
	}
	allowed, err := actorAllowed(ctx, tx, operation.ProjectID, operation.ActorID, operation.WorkerID)
	if err != nil {
		return ExecutionContext{}, err
	}
	if !allowed {
		return ExecutionContext{}, core.Fail("forbidden", "The review actor or worker no longer has project access.", 403)
	}
	policy, reason, err := boundPolicy(ctx, tx, operation)
	if err != nil {
		return ExecutionContext{}, err
	}
	if reason != "" {
		return ExecutionContext{}, policyAdmissionConflict()
	}
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, operation.ProjectID).Scan(&result.RepositoryID); err != nil {
		return ExecutionContext{}, err
	}
	if result.RepositoryID < 1 {
		return ExecutionContext{}, conflict()
	}
	result.RoundsConfigured, err = admitRoundControl(ctx, tx, operation)
	if err != nil {
		return ExecutionContext{}, err
	}
	original, err := sourceConfiguration(ctx, tx, operation.ProjectID, operation.ConfigurationRevision)
	if err != nil {
		return ExecutionContext{}, err
	}
	result.Configuration, result.Policy = original, policy
	return result, nil
}

// A valid later settings event explicitly disabling automatic Hosted is
// negative scheduling evidence, not a new grant. Never reinterpret a missing,
// structurally inconsistent or merely unproved authorization as this case.
func provedHostedAutomaticDisableForCooldown(ctx context.Context, tx *sql.Tx, operation Operation) (bool, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM review_selections WHERE project_id=? AND operation_id=?`,
		operation.ProjectID, operation.ID).Scan(operationValue(&id))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r, err := readRun(ctx, tx, operation.ProjectID, id)
	if err != nil {
		return false, err
	}
	if r.Channel != "hosted" || r.State != "selected" || r.OperationID != operation.ID ||
		r.ActorID != operation.ActorID || r.WorkerID != operation.WorkerID {
		return false, nil
	}
	attribution, err := automaticSelectionBinding(ctx, tx, r)
	if err != nil || attribution.revision == 0 {
		return false, err
	}
	current, err := readScheduling(ctx, tx, operation.ProjectID)
	if err != nil {
		return false, err
	}
	if current.AutomaticHosted || current.Revision <= attribution.revision {
		return false, nil
	}
	if _, _, err := schedulingBasisRevisions(ctx, tx, current); err != nil {
		return false, err
	}
	return true, nil
}

// readAdmission uses one finite read-only snapshot without retaining credentials
// or changing any journal state. These methods are for trusted in-process use.
func (e *Engine) readAdmission(ctx context.Context, read func(context.Context, *sql.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := e.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err == nil {
		defer tx.Rollback()
		err = read(ctx, tx)
	}
	if ctx.Err() != nil {
		return core.Fail("overloaded", "Local review verification could not finish within its bounded request; retry the local check.", 503)
	}
	if err != nil {
		var failure *core.Error
		if errors.As(err, &failure) {
			return err
		}
		return core.NormalizeStorageError(err)
	}
	return nil
}

// ExecutionContext rechecks a preparing operation before expensive source work.
// It does not start or authorize a provider action.
func (e *Engine) ExecutionContext(ctx context.Context, project, operationID string) (ExecutionContext, error) {
	if !identifier.MatchString(project) || !identifier.MatchString(operationID) {
		return ExecutionContext{}, invalid()
	}
	// Retry only this local snapshot, before either driver starts provider
	// preparation. Keep a finite aggregate bound even without a caller deadline.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var result ExecutionContext
	err := retryRunSelectionLocal(ctx, func() error {
		return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			operation, err := readOperation(ctx, tx, project, operationID)
			if err != nil {
				return err
			}
			if operation.State != "preparing" {
				return conflict()
			}
			result, err = e.currentExecutionContext(ctx, tx, operation)
			return err
		})
	})
	if err != nil {
		return ExecutionContext{}, core.NormalizeStorageError(err)
	}
	return result, nil
}

// VerifyAction is the final local journal guard. It complements fresh source,
// allowance and workspace verification; it is not sufficient dispatch authority.
func (e *Engine) VerifyAction(ctx context.Context, project, attemptID string, expectedRevision int64, predecessors ...SourcePlan) error {
	if !identifier.MatchString(project) || !identifier.MatchString(attemptID) || expectedRevision < 1 {
		return invalid()
	}
	return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return e.verifyAction(ctx, tx, project, attemptID, expectedRevision, predecessors)
	})
}

// verifyAction shares one read snapshot with adapter-specific local proof.
func (e *Engine) verifyAction(ctx context.Context, tx *sql.Tx, project, attemptID string, expectedRevision int64, predecessors []SourcePlan) error {
	attempt, err := readAttempt(ctx, tx, project, attemptID)
	if err != nil {
		return err
	}
	if attempt.Revision != expectedRevision {
		return conflict()
	}
	operation, err := readOperation(ctx, tx, project, attempt.OperationID)
	if err != nil {
		return err
	}
	if operation.AttemptID != attempt.ID || operation.State != attempt.State || !(operation.Channel == "cli" && attempt.State == "active" || operation.Channel == "hosted" && attempt.State == "posting") {
		return conflict()
	}
	current, err := e.currentExecutionContext(ctx, tx, operation)
	if err != nil {
		return err
	}
	capability := e.capabilities[current.Configuration.CapabilityID]
	if attempt.Provider != capability.Provider || attempt.Account != capability.Account || attempt.Anchor == nil || !validEvidenceAnchor(*attempt.Anchor) || attempt.Anchor.RepositoryID != current.RepositoryID || attempt.Anchor.PullNumber != operation.PullNumber || attempt.Anchor.CandidateSHA != operation.HeadSHA {
		return conflict()
	}
	var reserved int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=? AND provider=? AND repository_id=? AND pull_number=? AND action_class=? AND account=?`, attempt.ID, attempt.Provider, current.RepositoryID, operation.PullNumber, operation.Channel, attempt.Account).Scan(&reserved); err != nil {
		return err
	}
	if reserved != 1 {
		return conflict()
	}
	if err := verifyPredecessors(ctx, tx, project, current, *attempt.Anchor, predecessors); err != nil {
		return err
	}
	state, err := channelProgress(ctx, tx, project, current.RepositoryID, operation.PullNumber, operation.Channel)
	if err != nil {
		return err
	}
	if state.Pending {
		return core.Fail("review_evidence_pending", "Resolve retained native evidence in the selected channel before starting another review.", 409)
	}
	if state.Covered && !current.RoundsConfigured {
		return &core.Error{Code: "review_held", Message: "The selected PR/channel already has completed native review progress.", Status: 409, Details: map[string]string{"reason": "target_already_covered"}}
	}
	return nil
}

// verifyPredecessors uses the final action's existing SQL snapshot. Fresh
// provider facts are supplied by the driver; no provider work occurs here.
func verifyPredecessors(ctx context.Context, tx *sql.Tx, project string, current ExecutionContext, target Anchor, predecessors []SourcePlan) error {
	if current.Configuration.Mode == "independent" {
		if len(predecessors) != 0 {
			return invalid()
		}
		return nil
	}
	// Resolve source with the retained configuration, but require every actual
	// ancestor to remain enrolled in this final action's current snapshot.
	configuration, revision, err := readConfiguration(ctx, tx, project)
	if err != nil {
		return err
	}
	if !slices.Contains(configuration.Queue, current.Operation.PullNumber) || len(predecessors) > 100 {
		return invalid()
	}
	parents := []int64{target.ParentPullNumber}
	for _, plan := range predecessors {
		parents = append(parents, plan.Pull.Number)
	}
	compatible, err := compatibleQueuedConfiguration(ctx, tx, current.Operation, configuration, revision, parents...)
	if err != nil {
		return err
	}
	if !compatible {
		return invalid()
	}
	number, head, branch := target.ParentPullNumber, target.ParentSHA, target.BaseRef
	seen := map[int64]bool{current.Operation.PullNumber: true}
	for _, plan := range predecessors {
		if number == 0 || seen[number] || !slices.Contains(current.Configuration.Queue, number) || !slices.Contains(configuration.Queue, number) || plan.Pull.Number != number || plan.Pull.HeadSHA != head || plan.Pull.HeadRef != branch {
			return invalid()
		}
		seen[number] = true
		observed, err := time.Parse(time.RFC3339Nano, plan.ObservedAt)
		if err != nil || observed.IsZero() || plan.Repository.ID != current.RepositoryID || !repository.MatchString(plan.Repository.FullName) || plan.Repository.DefaultBranch == "" || !safeText(plan.Repository.DefaultBranch, 256) || !sameTarget(plan.Pull, current.RepositoryID, number) || !validCoverageSource(plan) || plan.Pull.Merged {
			return invalid()
		}
		if err := requireSourceObligationsClear(ctx, tx, project, number); err != nil {
			return err
		}
		state, err := channelProgress(ctx, tx, project, current.RepositoryID, number, current.Operation.Channel)
		if err != nil {
			return err
		}
		if state.Pending || state.RoundsConfigured && !state.RoundsComplete || !state.RoundsConfigured && !state.Covered {
			return sourceHold("predecessor_unfinished")
		}
		number, head, branch = plan.ParentPullNumber, plan.ParentSHA, plan.Pull.BaseRef
	}
	if number != 0 {
		return invalid()
	}
	return nil
}
