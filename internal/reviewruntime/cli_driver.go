package reviewruntime

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewprocess"
	"github.com/benhook1013/FireController/internal/reviewworkspace"
)

// CLIDriver composes one trusted operator capability. Runtime ownership of its
// concrete manager, runner, engine and store is established by the caller.
type CLIDriver struct {
	store       *core.Store
	engine      *reviewexec.Engine
	capability  OperatorCapability
	manager     *reviewworkspace.Manager
	captures    *CaptureStore
	exhaustions *CLIExhaustionStore
	reader      reviewexec.TargetReader
	fetch       func(context.Context, int64, string, string, string, string) error
	verify      func(context.Context, reviewworkspace.Workspace) error
	retireUsage func(reviewworkspace.Workspace, reviewprocess.Usage) bool
	usage       func(context.Context, reviewworkspace.Workspace, string, string) (reviewprocess.Usage, error)
	review      func(context.Context, reviewworkspace.Workspace, func(context.Context) error) (reviewprocess.Capture, error)
	mu          sync.Mutex
	prepared    map[string]*cliPrepared
	settling    map[string]struct{}
}

func (*CLIDriver) String() string     { return "CLIDriver{private}" }
func (d *CLIDriver) GoString() string { return d.String() }

type cliPrepared struct {
	operation     reviewexec.Operation
	configuration reviewexec.Configuration
	plan          reviewexec.SourcePlan
	workspace     reviewworkspace.Workspace
	anchor        reviewexec.Anchor
	expires       time.Time
}

var _ reviewexec.Driver = (*CLIDriver)(nil)

func NewCLIDriver(store *core.Store, engine *reviewexec.Engine, capability OperatorCapability, manager *reviewworkspace.Manager, captures *CaptureStore, reader reviewexec.TargetReader, runner *reviewprocess.Runner) (*CLIDriver, error) {
	if store == nil || engine == nil || manager == nil || captures == nil || reader == nil || reflect.ValueOf(reader).Kind() == reflect.Pointer && reflect.ValueOf(reader).IsNil() || runner == nil || !validIdentifier(capability.ID) || !validIdentifier(capability.Account) || !validOrganization(capability.Organization) || !validExecutable(capability.GitExecutable) || !validExecutable(capability.CLIExecutable) || !slices.Contains(capability.Channels, "cli") || len(capability.Channels) > 2 || len(capability.AuthenticationEnvironment) > 7 || len(capability.GitHubCredential()) > maxCredentialTokenBytes || containsWhitespaceOrControl(capability.GitHubCredential()) {
		return nil, configurationError()
	}
	capability.Channels = slices.Clone(capability.Channels)
	environment := make(map[string]string, len(capability.AuthenticationEnvironment))
	for key, value := range capability.AuthenticationEnvironment {
		if !allowedAuthenticationEnvironment[key] || !validAbsolutePath(value) {
			return nil, configurationError()
		}
		environment[key] = value
	}
	capability.AuthenticationEnvironment = environment
	seen := map[string]bool{}
	for _, channel := range capability.Channels {
		if channel != "cli" && channel != "hosted" || seen[channel] {
			return nil, configurationError()
		}
		seen[channel] = true
	}
	if !engine.MatchesCapability(reviewexec.Capability{ID: capability.ID, Provider: "coderabbit", Account: capability.Account, Channels: capability.Channels, Fingerprint: capability.Fingerprint}) {
		return nil, configurationError()
	}
	fingerprint, err := capabilityFingerprint(capability)
	if err != nil || capability.Fingerprint != fingerprint {
		return nil, configurationError()
	}
	exhaustions, err := NewCLIExhaustionStore(filepath.Join(filepath.Dir(captures.root), "cli-exhaustion-captures"), filepath.Dir(captures.root))
	if err != nil {
		return nil, err
	}
	return &CLIDriver{store: store, engine: engine, capability: capability, manager: manager, captures: captures, exhaustions: exhaustions, reader: reader, fetch: manager.Fetch, verify: manager.Verify, usage: runner.Usage, retireUsage: runner.RetireUsagePermit, review: runner.ReviewWithStartGuard, prepared: map[string]*cliPrepared{}, settling: map[string]struct{}{}}, nil
}

// A successful preflight can be held by admission before Dispatch. Expire only
// its short-lived in-memory permit context; source/artifact state is retained.
func (d *CLIDriver) purgePrepared() {
	now := time.Now()
	for id, prepared := range d.prepared {
		if prepared != nil && !now.Before(prepared.expires) {
			delete(d.prepared, id)
		}
	}
}

func (d *CLIDriver) Prepare(ctx context.Context, operation reviewexec.Operation, configuration reviewexec.Configuration, attempt reviewexec.Attempt) (preparation reviewexec.Preparation, failure error) {
	if configuration.CapabilityID != d.capability.ID || operation.Channel != "cli" || attempt.Provider != "coderabbit" || attempt.Account != d.capability.Account || attempt.ProjectID != operation.ProjectID || attempt.OperationID != operation.ID || attempt.State != "preparing" || attempt.Revision != 1 {
		return preparation, &reviewexec.PreparationRecoveryError{Err: reviewHold("execution_binding_changed")}
	}
	d.mu.Lock()
	d.purgePrepared()
	_, exists := d.prepared[attempt.ID]
	_, settling := d.settling[attempt.ID]
	if !exists && !settling {
		d.prepared[attempt.ID] = nil
	}
	d.mu.Unlock()
	if exists || settling {
		return preparation, &reviewexec.PreparationRecoveryError{Err: reviewHold("preparation_duplicate")}
	}
	releaseSettlement := func() {
		d.mu.Lock()
		delete(d.settling, attempt.ID)
		d.mu.Unlock()
	}
	usageStarted := false
	defer func() {
		if failure == nil {
			return
		}
		if !usageStarted {
			failure = reviewexec.CLIRefusalBeforeUsage(failure, releaseSettlement)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.prepared, attempt.ID)
		var handoff *reviewexec.CLIPreparationHandoff
		if errors.As(failure, &handoff) {
			// Keep out duplicate Prepare calls while the supervisor records
			// the bounded local handoff. This entry is never a dispatch permit.
			d.settling[attempt.ID] = struct{}{}
		}
	}()
	current, err := d.engine.ExecutionContext(ctx, operation.ProjectID, operation.ID)
	if err != nil {
		return preparation, err
	}
	if !sameOperation(operation, current.Operation) || !reflect.DeepEqual(configuration, current.Configuration) || attempt.ID != current.Operation.AttemptID {
		return preparation, &reviewexec.PreparationRecoveryError{Err: reviewHold("execution_binding_changed")}
	}
	reads := newSourceReads(d.reader)
	plan, _, err := resolveReviewSource(ctx, d.engine, reads, current.RepositoryID, current.Configuration, current.Operation)
	if err != nil {
		return preparation, err
	}
	if !operation.MatchesIndependentSourcePlan(plan) {
		return preparation, reviewHold("target_changed")
	}
	workspace, changedFiles, err := prepareReviewWorkspace(ctx, d.fetch, d.verify, d.manager, d.capability.GitHubCredential(), current, plan, attempt.ID)
	if err != nil {
		return preparation, err
	}
	anchor := reviewexec.Anchor{RepositoryID: current.RepositoryID, Repository: plan.Repository.FullName, PullNumber: plan.Pull.Number, CandidateSHA: plan.Pull.HeadSHA, BaseSHA: plan.Pull.BaseSHA, ParentSHA: plan.ParentSHA, ParentPullNumber: plan.ParentPullNumber, BaseRef: plan.Pull.BaseRef, MergeBaseSHA: workspace.MergeBaseSHA, PatchSHA256: workspace.PatchSHA256, ObservedAt: plan.ObservedAt}
	baseline, err := d.engine.RetryBaseline(ctx, operation.ProjectID, operation.ID)
	if err != nil {
		if retryableHostedRetention(err) || ctx.Err() != nil {
			return preparation, &reviewexec.PreparationRecoveryError{Err: err}
		}
		return preparation, err
	}
	if baseline != nil && !sameHostedRetryComparison(*baseline, anchor) {
		return preparation, reviewHold("source_changed")
	}
	usageStarted = true
	usage, err := d.usage(ctx, workspace, plan.Repository.FullName, d.capability.Organization)
	if err != nil {
		var failure *reviewprocess.Error
		if errors.As(err, &failure) && failure.Code == "rate_limited" {
			if usage.Remaining != 0 {
				return preparation, reviewHold("allowance_unavailable")
			}
			// A negative observation never grants dispatch permission.
			observation := reviewexec.CLIAllowanceObservation{Anchor: anchor, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Remaining: usage.Remaining, Limit: usage.Limit, FullCapacityInMS: usage.FullCapacityInMS, RollingWindowMS: usage.RollingWindowMS, ChangedFiles: changedFiles}
			recovery := reviewexec.CLIExhaustionRecovery{Operation: current.Operation, Attempt: attempt, Observation: observation}
			// Invalid provider values are not a recoverable storage failure: no
			// private source has been retained and no dispatch is authorized.
			if err := reviewexec.ValidateCLIExhaustionRecovery(recovery); err != nil {
				return preparation, reviewHold("allowance_unavailable")
			}
			retentionCtx, retentionCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			retainErr := retryCLIExhaustionSave(retentionCtx, waitPreparation, func() error { return d.exhaustions.Save(retentionCtx, recovery) })
			retentionCancel()
			if retainErr != nil {
				return preparation, &reviewexec.PreparationRecoveryError{Err: retainErr}
			}
			if err := retryAllowanceRetention(ctx, waitPreparation, func() error {
				return core.NormalizeStorageError(d.engine.RecordCLIExhaustion(ctx, operation.ProjectID, attempt.ID, attempt.Revision, observation))
			}); err != nil {
				if retryableHostedRetention(err) || ctx.Err() != nil || reviewexec.CLIExhaustionAuthorityRefused(err) {
					return preparation, reviewexec.RetainedCLIExhaustionHandoff(err, d.exhaustions, releaseSettlement)
				}
				var refusal *core.Error
				if reviewexec.CLIProjectHistoryRefused(err) || errors.As(err, &refusal) && refusal.Code == "review_conflict" {
					return preparation, &reviewexec.PreparationRecoveryError{Err: err}
				}
				if errors.As(err, &refusal) && refusal.Code == "review_held" {
					return preparation, err
				}
				return preparation, reviewHold("allowance_unavailable")
			}
			return preparation, reviewHold("allowance_exhausted")
		}
		return preparation, reviewHold("allowance_unavailable")
	}
	observation := reviewexec.CLIAllowanceObservation{Anchor: anchor, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), Remaining: usage.Remaining, Limit: usage.Limit, FullCapacityInMS: usage.FullCapacityInMS, RollingWindowMS: usage.RollingWindowMS, ChangedFiles: changedFiles}
	if err := d.engine.RecordCLIAllowance(ctx, operation.ProjectID, attempt.ID, attempt.Revision, observation); err != nil {
		return preparation, reviewexec.CLIPreflightUnusedHandoff(err, func() bool {
			return d.retireUsage != nil && d.retireUsage(workspace, usage)
		}, releaseSettlement)
	}
	if err := publishPreparedAttempt(ctx, d.engine, operation.ProjectID, attempt.ID, plan); err != nil {
		if reviewexec.CLIProjectHistoryRefused(err) {
			return preparation, reviewexec.CLIRecordedPreflightHandoff(err, observation, func() bool {
				return d.retireUsage != nil && d.retireUsage(workspace, usage)
			}, releaseSettlement)
		}
		return preparation, err
	}
	d.mu.Lock()
	d.prepared[attempt.ID] = &cliPrepared{operation: current.Operation, configuration: current.Configuration, plan: plan, workspace: workspace, anchor: anchor, expires: time.Now().Add(60 * time.Second)}
	d.mu.Unlock()
	return reviewexec.Preparation{Anchor: anchor}, nil
}

func (d *CLIDriver) Dispatch(ctx context.Context, operation reviewexec.Operation, attempt reviewexec.Attempt, _ func(context.Context, string) error) (reviewexec.Result, error) {
	d.mu.Lock()
	d.purgePrepared()
	prepared := d.prepared[attempt.ID]
	if prepared != nil {
		delete(d.prepared, attempt.ID)
	}
	d.mu.Unlock()
	failed := func(reason string) (reviewexec.Result, error) {
		return reviewexec.Result{State: "failed", Reason: reason}, nil
	}
	if prepared == nil {
		return failed("preparation_missing")
	}
	if !sameOperation(operation, prepared.operation) || attempt.ProjectID != operation.ProjectID || attempt.OperationID != operation.ID || attempt.Provider != "coderabbit" || attempt.Account != d.capability.Account || attempt.State != "active" || attempt.Anchor == nil || *attempt.Anchor != prepared.anchor {
		return failed("execution_binding_changed")
	}
	reads := newSourceReads(d.reader)
	if err := reviewexec.RecheckSource(ctx, reads, prepared.anchor.RepositoryID, prepared.configuration, operationRequest(operation), prepared.plan); err != nil {
		return failed("source_changed")
	}
	_, predecessors, err := resolveReviewSource(ctx, d.engine, reads, prepared.anchor.RepositoryID, prepared.configuration, operation)
	if err != nil {
		return failed("source_admission_changed")
	}
	if err := d.verify(ctx, prepared.workspace); err != nil {
		return failed("workspace_changed")
	}
	refusal, err := d.engine.VerifyCLIAction(ctx, operation.ProjectID, attempt.ID, attempt.Revision, predecessors...)
	if err != nil {
		return failed("admission_changed")
	}
	if refusal.HasCLIStartRefusal() {
		return refusal, nil
	}
	started := time.Now().UTC()
	var guardedRefusal reviewexec.Result
	var guardFailed bool
	capture, executionErr := d.review(ctx, prepared.workspace, func(local context.Context) error {
		var err error
		guardedRefusal, err = d.engine.VerifyCLIAction(local, operation.ProjectID, attempt.ID, attempt.Revision, predecessors...)
		guardFailed = err != nil
		if guardedRefusal.HasCLIStartRefusal() {
			return reviewHold("pull_scheduling_paused")
		}
		return err
	})
	if guardedRefusal.HasCLIStartRefusal() {
		return guardedRefusal, nil
	}
	if guardFailed {
		return failed("admission_changed")
	}
	finished := time.Now().UTC()
	possibleStart := capture.Started
	var processFailure *reviewprocess.Error
	if errors.As(executionErr, &processFailure) && processFailure.OutcomeUnknown {
		possibleStart = true
	}
	// Local capture retention remains finite but survives caller cancellation.
	retentionCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	retained, err := RetainCLI(retentionCtx, d.captures, d.engine, d.manager, attempt, prepared.workspace, capture, started, finished)
	if err == nil {
		_, err = d.engine.PublishEvidence(retentionCtx, operation.ProjectID, retained.Receipt.ID, nil)
		// Authoritative retained evidence remains usable when current browser
		// metadata disappeared. Other publication failures remain conservative.
		var missing *core.Error
		if errors.As(err, &missing) && missing.Code == "review_projection_missing" {
			err = nil
		}
	}
	if err != nil {
		state := "failed"
		if possibleStart {
			state = "uncertain"
		}
		return reviewexec.Result{State: state, Reason: "capture_retention_failed"}, nil
	}
	if executionErr != nil {
		if possibleStart {
			return reviewexec.Result{State: "uncertain", Reason: "execution_interrupted"}, nil
		}
		return failed("process_not_started")
	}
	if !capture.Started {
		return failed("process_not_started")
	}
	if retained.Complete && retained.Outcome == "completed" {
		return reviewexec.Result{State: "completed", Reason: "capture_retained"}, nil
	}
	switch retained.Outcome {
	case "failed", "cancelled", "rate_limited":
		return reviewexec.Result{State: retained.Outcome, Reason: "capture_retained"}, nil
	}
	return reviewexec.Result{State: "uncertain", Reason: retained.Reason}, nil
}

// Save uses immutable no-replace publication and reconciles byte-identical
// existing records, including a prior failed directory sync. Retrying the same
// record is safe; conflicts and validation refusals must not be retried.
func retryCLIExhaustionSave(ctx context.Context, wait func(context.Context, time.Duration) error, save func() error) error {
	var original error
	err := retryAllowanceRetention(ctx, wait, func() error {
		original = save()
		var failure *core.Error
		if errors.As(original, &failure) && failure.Code == "capture_unavailable" {
			return core.Fail("storage_unavailable", "Private exhaustion retention is unavailable.", 503)
		}
		return core.NormalizeStorageError(original)
	})
	if err != nil && original != nil {
		return original
	}
	return err
}

// IndependentQueueTargetReader provides read-only source observation before a
// reserved review attempt; ordinary preparation uses a separate fresh read.
func (d *CLIDriver) IndependentQueueTargetReader() reviewexec.TargetReader { return d.reader }
