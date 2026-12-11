package reviewruntime

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewprocess"
	"github.com/benhook1013/FireController/internal/reviewworkspace"
)

// CLIDriver composes one trusted operator capability. Runtime ownership of its
// concrete manager, runner, engine and store is established by the caller.
type CLIDriver struct {
	store             *core.Store
	engine            *reviewexec.Engine
	capability        OperatorCapability
	manager           *reviewworkspace.Manager
	captures          *CaptureStore
	exhaustions       *CLIExhaustionStore
	reader            reviewexec.TargetReader
	fetch             func(context.Context, int64, string, string, string, string) error
	verify            func(context.Context, reviewworkspace.Workspace) error
	usage             func(context.Context, reviewworkspace.Workspace, string, string) (reviewprocess.Usage, error)
	review            func(context.Context, reviewworkspace.Workspace) (reviewprocess.Capture, error)
	mu                sync.Mutex
	prepared          map[string]*cliPrepared
	rawRecoveryCursor string
	restartCursor     string
	recovering        atomic.Bool
	recoveryWait      func(context.Context, time.Duration) error
}

func (*CLIDriver) String() string     { return "CLIDriver{private}" }
func (d *CLIDriver) GoString() string { return d.String() }

type cliStartCallbackKey struct{}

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
	return &CLIDriver{store: store, engine: engine, capability: capability, manager: manager, captures: captures, exhaustions: exhaustions, reader: reader, fetch: manager.Fetch, verify: manager.Verify, usage: runner.Usage, review: func(ctx context.Context, workspace reviewworkspace.Workspace) (reviewprocess.Capture, error) {
		onStart, _ := ctx.Value(cliStartCallbackKey{}).(func(time.Time))
		return runner.ReviewWithStart(ctx, workspace, onStart)
	}, prepared: map[string]*cliPrepared{}}, nil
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
	d.mu.Lock()
	d.purgePrepared()
	d.mu.Unlock()
	current, err := d.engine.ExecutionContext(ctx, operation.ProjectID, operation.ID)
	if err != nil {
		return preparation, err
	}
	if !sameOperation(operation, current.Operation) || !reflect.DeepEqual(configuration, current.Configuration) || configuration.CapabilityID != d.capability.ID || operation.Channel != "cli" || attempt.Provider != "coderabbit" || attempt.Account != d.capability.Account || attempt.ProjectID != operation.ProjectID || attempt.OperationID != operation.ID || attempt.ID != current.Operation.AttemptID || attempt.State != "preparing" || attempt.Revision != 1 {
		return preparation, reviewHold("execution_binding_changed")
	}
	d.mu.Lock()
	d.purgePrepared()
	_, exists := d.prepared[attempt.ID]
	if !exists {
		d.prepared[attempt.ID] = nil
	}
	d.mu.Unlock()
	if exists {
		return preparation, reviewHold("preparation_duplicate")
	}
	defer func() {
		if failure != nil {
			d.mu.Lock()
			delete(d.prepared, attempt.ID)
			d.mu.Unlock()
		}
	}()
	reads := newSourceReads(d.reader)
	plan, _, err := resolvePreparationSource(ctx, d.engine, reads, current.RepositoryID, current.Configuration, current.Operation)
	if err != nil {
		return preparation, cliSourceResolutionError(err)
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
	// Anchor conservative capacity accounting at the start of the read,
	// not after an in-flight request returns its provider measurement.
	allowanceObservedAt := time.Now().UTC().Format(time.RFC3339Nano)
	usage, err := d.usage(ctx, workspace, plan.Repository.FullName, d.capability.Organization)
	if err != nil {
		var failure *reviewprocess.Error
		if errors.As(err, &failure) && failure.Code == "rate_limited" {
			if usage.Remaining != 0 {
				return preparation, reviewHold("allowance_unavailable")
			}
			// A negative observation never grants dispatch permission.
			observation := reviewexec.CLIAllowanceObservation{Anchor: anchor, ObservedAt: allowanceObservedAt, Remaining: usage.Remaining, Limit: usage.Limit, FullCapacityInMS: usage.FullCapacityInMS, RollingWindowMS: usage.RollingWindowMS, ChangedFiles: changedFiles}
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
				if retryableHostedRetention(err) || ctx.Err() != nil {
					return preparation, &reviewexec.PreparationRecoveryError{Err: err}
				}
				var held *core.Error
				if errors.As(err, &held) && held.Code == "review_held" {
					return preparation, err
				}
				return preparation, reviewHold("allowance_unavailable")
			}
			return preparation, reviewHold("allowance_exhausted")
		}
		return preparation, reviewHold("allowance_unavailable")
	}
	if err := d.engine.RecordCLIAllowance(ctx, operation.ProjectID, attempt.ID, attempt.Revision, reviewexec.CLIAllowanceObservation{Anchor: anchor, ObservedAt: allowanceObservedAt, Remaining: usage.Remaining, Limit: usage.Limit, FullCapacityInMS: usage.FullCapacityInMS, RollingWindowMS: usage.RollingWindowMS, ChangedFiles: changedFiles}); err != nil {
		return preparation, err
	}
	if err := publishPreparedAttempt(ctx, d.engine, operation.ProjectID, attempt.ID, plan); err != nil {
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
	if err := d.engine.VerifyAction(ctx, operation.ProjectID, attempt.ID, attempt.Revision, predecessors...); err != nil {
		return failed("admission_changed")
	}
	started := time.Now().UTC()
	// Keep an optional local diagnostic write off the runner's spawn path.
	// Join after measuring the process window so the attempt remains active
	// until the bounded write finishes; diagnostic failure never changes the
	// execution or the original result.
	var startRetained chan struct{}
	onStart := func(at time.Time) {
		startRetained = make(chan struct{})
		go func(done chan struct{}) {
			defer close(done)
			evidenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			timestamp := at.UTC().Format(time.RFC3339Nano)
			evidence := reviewexec.ActivityEvidence{AttemptID: attempt.ID, HeadSHA: prepared.anchor.CandidateSHA, Kind: "cli_process_spawned", ObservedAt: timestamp, ProcessStartedAt: timestamp}
			if err := d.engine.RecordActivityEvidence(evidenceCtx, operation.ProjectID, attempt.ID, evidence); err != nil {
				slog.WarnContext(evidenceCtx, "CLI spawn diagnostic could not be retained", "attempt_id", attempt.ID)
			}
		}(startRetained)
	}
	capture, executionErr := d.review(context.WithValue(ctx, cliStartCallbackKey{}, onStart), prepared.workspace)
	finished := time.Now().UTC()
	exitRetained := false
	if capture.Started && capture.Exited {
		exitCtx, exitCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := d.engine.RecordCLIProcessExit(exitCtx, operation.ProjectID, attempt.ID, finished); err != nil {
			slog.WarnContext(exitCtx, "CLI process exited but execution capacity release could not be retained", "attempt_id", attempt.ID)
		} else {
			exitRetained = true
		}
		exitCancel()
	}
	if startRetained != nil {
		<-startRetained
	}
	possibleStart := capture.Started
	if capture.Started && executionErr != nil {
		// Keep this with the raw capture, including across restart/replay.
		capture.Interrupted = true
	}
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
	if executionErr == nil && exitRetained && retained.Reason == "source_unavailable" {
		return failed(reviewexec.CLICoverageProofUnavailable)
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
