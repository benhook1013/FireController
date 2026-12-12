package reviewruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/instancehealth"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviewworkspace"
)

// HostedProvider is bound by the operator, never by a review request. Its
// activity observation is separate from the final review-evidence collector.
type HostedProvider interface {
	reviewexec.TargetReader
	HostedAllowanceProvider
	HostedRecoveryReader
	CurrentActor(context.Context) (reviewprovider.Author, error)
	ObserveHostedActivity(context.Context, string, string, reviewprovider.HostedActivitySelector) (reviewprovider.HostedActivity, error)
}

// HostedDriver composes journaled preflight, one-use dispatch and retained
// observation. Registering this component with a daemon is a separate step.
type HostedDriver struct {
	store      *core.Store
	engine     *reviewexec.Engine
	capability OperatorCapability
	manager    *reviewworkspace.Manager
	captures   *HostedCaptureStore
	provider   HostedProvider
	fetch      func(context.Context, int64, string, string, string, string) error
	verify     func(context.Context, reviewworkspace.Workspace) error
	wait       func(context.Context, time.Duration) error
	now        func() time.Time
	mu         sync.Mutex
	prepared   map[string]*hostedPrepared
	recovering atomic.Bool
}

type hostedPrepared struct {
	operation     reviewexec.Operation
	configuration reviewexec.Configuration
	plan          reviewexec.SourcePlan
	workspace     reviewworkspace.Workspace
	anchor        reviewexec.Anchor
	postingActor  reviewprovider.Author
	expires       time.Time
}

var _ reviewexec.Driver = (*HostedDriver)(nil)

// Keep the original query alive through normal delayed provider answers,
// without keeping that lane reserved indefinitely.
const hostedAllowancePollWindow = 3 * time.Minute

func hostedAllowancePollDelay(pass int) time.Duration {
	if pass < 4 {
		return 2 * time.Second
	}
	return 16 * time.Second
}

func (d *HostedDriver) clock() time.Time {
	if d.now == nil {
		return time.Now()
	}
	return d.now()
}

var _ HostedProvider = (*reviewprovider.GitHub)(nil)

func (*HostedDriver) String() string     { return "HostedDriver{private}" }
func (d *HostedDriver) GoString() string { return d.String() }

func NewHostedDriver(store *core.Store, engine *reviewexec.Engine, capability OperatorCapability, manager *reviewworkspace.Manager, captures *HostedCaptureStore, provider HostedProvider) (*HostedDriver, error) {
	if store == nil || engine == nil || manager == nil || captures == nil || provider == nil || reflect.ValueOf(provider).Kind() == reflect.Pointer && reflect.ValueOf(provider).IsNil() || !validIdentifier(capability.ID) || !validIdentifier(capability.Account) || !validOrganization(capability.Organization) || !validExecutable(capability.GitExecutable) || !slices.Contains(capability.Channels, "hosted") || len(capability.Channels) > 2 || !validHostedSettings(capability.Hosted) || capability.GitHubCredential() == "" || len(capability.GitHubCredential()) > maxCredentialTokenBytes || containsWhitespaceOrControl(capability.GitHubCredential()) {
		return nil, configurationError()
	}
	seen := map[string]bool{}
	for _, channel := range capability.Channels {
		if channel != "cli" && channel != "hosted" || seen[channel] {
			return nil, configurationError()
		}
		seen[channel] = true
	}
	fingerprint, err := capabilityFingerprint(capability)
	if err != nil || fingerprint != capability.Fingerprint || !engine.MatchesCapability(reviewexec.Capability{ID: capability.ID, Provider: "coderabbit", Account: capability.Account, Channels: capability.Channels, Fingerprint: capability.Fingerprint}) {
		return nil, configurationError()
	}
	capability.Channels = slices.Clone(capability.Channels)
	settings := *capability.Hosted
	capability.Hosted = &settings
	return &HostedDriver{store: store, engine: engine, capability: capability, manager: manager, captures: captures, provider: provider, fetch: manager.Fetch, verify: manager.Verify, wait: waitPreparation, prepared: map[string]*hostedPrepared{}}, nil
}

func waitPreparation(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (d *HostedDriver) providerActor() reviewprovider.Author {
	return reviewprovider.Author{ID: d.capability.Hosted.ProviderActorID, Login: d.capability.Hosted.ProviderLogin, Kind: "Bot"}
}

// HostedObservationReader exposes only stored-source collection and the
// operator's trusted bot identity, independently of review dispatch or pause.
func (d *HostedDriver) HostedObservationReader() reviewexec.ExternalHostedReader {
	if d == nil || d.provider == nil || !validHostedSettings(d.capability.Hosted) {
		return nil
	}
	source := &hostedArchiveSource{provider: d.provider, actor: d.providerActor()}
	if ci, ok := d.provider.(hostedCIReader); ok {
		return &hostedArchiveCISource{hostedArchiveSource: source, ci: ci}
	}
	return source
}

// hostedCheckSource binds the capability's progress surface for observation.
type hostedCheckSource struct {
	HostedProvider
	selector reviewprovider.HostedActivitySelector
}

func (s hostedCheckSource) ObserveHostedCheck(ctx context.Context, repository, head string) (reviewprovider.HostedActivity, error) {
	return s.ObserveHostedActivity(ctx, repository, head, s.selector)
}

func (d *HostedDriver) recoveryReader() HostedRecoveryReader {
	settings := d.capability.Hosted
	return hostedCheckSource{HostedProvider: d.provider, selector: reviewprovider.HostedActivitySelector{Mode: settings.ProgressMode, ProviderActorID: settings.ProviderActorID, AppID: settings.ProgressAppID}}
}

func (d *HostedDriver) checkIdle(ctx context.Context, plan reviewexec.SourcePlan) error {
	if reason := d.activityRefusal(ctx, plan); reason != "" {
		return reviewHold(reason)
	}
	return nil
}

// Return only maintained reason codes, never provider messages, URLs or bodies.
// Each action boundary classifies its own observation without rewriting history.
func (d *HostedDriver) activityRefusal(ctx context.Context, plan reviewexec.SourcePlan) string {
	settings := d.capability.Hosted
	observation, err := d.provider.ObserveHostedActivity(ctx, plan.Repository.FullName, plan.Pull.HeadSHA, reviewprovider.HostedActivitySelector{Mode: settings.ProgressMode, ProviderActorID: settings.ProviderActorID, AppID: settings.ProgressAppID})
	if err != nil {
		var failure *reviewprovider.Error
		if errors.As(err, &failure) {
			switch failure.Code {
			case "provider_rate_limited":
				return "provider_activity_rate_limited"
			case "provider_unauthorized":
				return "provider_activity_unauthorized"
			case "provider_not_found":
				return "provider_activity_not_found"
			case "provider_invalid_response":
				return "provider_activity_response_invalid"
			case "provider_unavailable":
				return "provider_activity_unavailable"
			}
		} else if errors.Is(err, context.DeadlineExceeded) {
			return "provider_activity_unavailable"
		}
		return "provider_activity_unproven"
	}
	if observation.State == "active" {
		return "provider_review_active"
	}
	now := time.Now()
	if observation.ObservedAt.IsZero() || observation.ObservedAt.Location() != time.UTC || now.Sub(observation.ObservedAt) > time.Minute || observation.ObservedAt.After(now.Add(5*time.Second)) {
		return "provider_activity_observation_invalid"
	}
	if observation.State == "idle" {
		return ""
	}
	if observation.State == "unproven" {
		switch observation.Reason {
		case "activity_ambiguous":
			return "provider_activity_ambiguous"
		case "activity_state_unknown":
			return "provider_activity_state_unknown"
		}
	}
	return "provider_activity_unproven"
}

func (d *HostedDriver) purgePrepared() {
	now := time.Now()
	for id, prepared := range d.prepared {
		if prepared != nil && !now.Before(prepared.expires) {
			delete(d.prepared, id)
		}
	}
}

func (d *HostedDriver) Prepare(ctx context.Context, operation reviewexec.Operation, configuration reviewexec.Configuration, attempt reviewexec.Attempt) (preparation reviewexec.Preparation, failure error) {
	if ctx == nil {
		return preparation, reviewHold("execution_binding_changed")
	}
	ctx, cancel := context.WithTimeout(reviewprovider.WithGitHubCaller(ctx, "hosted_preparation"), reviewexec.HostedPreparationTimeout)
	defer cancel()
	current, err := d.engine.ExecutionContext(ctx, operation.ProjectID, operation.ID)
	if err != nil {
		return preparation, reviewexec.PreparationFailureAt("execution_context", err)
	}
	if !sameOperation(operation, current.Operation) || !reflect.DeepEqual(configuration, current.Configuration) || configuration.CapabilityID != d.capability.ID || operation.Channel != "hosted" || attempt.Provider != "coderabbit" || attempt.Account != d.capability.Account || attempt.ProjectID != operation.ProjectID || attempt.OperationID != operation.ID || attempt.ID != current.Operation.AttemptID || attempt.State != "preparing" || attempt.Revision != 1 {
		return preparation, reviewHold("execution_binding_changed")
	}
	baseline, err := d.engine.RetryBaseline(ctx, operation.ProjectID, operation.ID)
	if err != nil {
		return preparation, reviewexec.PreparationFailureAt("retry_baseline", err)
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
	reads := newSourceReads(d.provider)
	plan, _, err := resolvePreparingIntentSource(ctx, d.engine, reads, current.RepositoryID, current.Configuration, current.Operation)
	if err != nil {
		var changed *reviewexec.IntentSourceChanged
		if errors.As(err, &changed) {
			return preparation, changed
		}
		var refusal *core.Error
		var providerError *reviewprovider.Error
		if baseline != nil && ctx.Err() == nil && !errors.As(err, &refusal) && !(errors.As(err, &providerError) && providerError.Code == "provider_rate_limited") {
			return preparation, reviewHold("source_unavailable")
		}
		return preparation, reviewexec.PreparationFailureAt("source_resolution", err)
	}
	if err := d.checkIdle(ctx, plan); err != nil {
		return preparation, err
	}
	// Hold before the allowance query: no provider comment for a duplicate.
	if held, err := d.engine.HostedUnreadImportHeld(ctx, current.Operation); err != nil {
		return preparation, reviewexec.PreparationFailureAt("execution_context", err)
	} else if held {
		return preparation, reviewHold("hosted_capture_needs_attention")
	}
	workspace, fileCount, err := prepareReviewWorkspace(ctx, d.fetch, d.verify, d.manager, d.capability.GitHubCredential(), current, plan, attempt.ID)
	if err != nil {
		return preparation, reviewexec.PreparationFailureAt("workspace", err)
	}
	plan, err = refreshMaterializedSource(ctx, d.provider, current.RepositoryID, current.Configuration, current.Operation, plan)
	if err != nil {
		return preparation, reviewexec.PreparationFailureAt("source_refresh", err)
	}
	anchor := reviewexec.Anchor{RepositoryID: current.RepositoryID, Repository: plan.Repository.FullName, PullNumber: plan.Pull.Number, CandidateSHA: plan.Pull.HeadSHA, BaseSHA: plan.Pull.BaseSHA, ParentSHA: plan.ParentSHA, ParentPullNumber: plan.ParentPullNumber, BaseRef: plan.Pull.BaseRef, MergeBaseSHA: workspace.MergeBaseSHA, PatchSHA256: workspace.PatchSHA256, ObservedAt: plan.ObservedAt}
	if baseline != nil && !sameHostedRetryComparison(*baseline, anchor) {
		return preparation, reviewHold("source_changed")
	}
	actor, err := d.provider.CurrentActor(ctx)
	if err != nil {
		return preparation, reviewHold("provider_actor_unproven")
	}
	// The query stays bound to the same exact comparison. Reobserve aged
	// source rather than weakening freshness or posting a second query.
	pollDeadline := d.clock().Add(hostedAllowancePollWindow)
	var observed ObservedHostedAllowance
	// postLost marks a query post whose response was lost; until its comment
	// shows up, the end of the window holds it as unproven, not unanswered.
	postLost := false
	for pass := 0; pass < 16; pass++ {
		if pass > 0 {
			plan, err = refreshAgedMaterializedSource(ctx, d.provider, current.RepositoryID, current.Configuration, current.Operation, plan, d.clock())
			if err != nil {
				return preparation, reviewexec.PreparationFailureAt("source_refresh", err)
			}
			anchor.ObservedAt = plan.ObservedAt
		}
		observed, err = ObserveHostedAllowance(ctx, d.provider, d.captures, d.engine, attempt, anchor, plan.Repository, actor, d.providerActor())
		remaining := pollDeadline.Sub(d.clock())
		last := pass == 15 || remaining <= 0
		delay := min(hostedAllowancePollDelay(pass), remaining)
		if err != nil {
			// An incomplete history scan cannot establish allowance. Reobserve
			// the same query while the original polling budget remains.
			if !last && observed.Reason == "query_history_incomplete" && observed.QueryID != "" && retryableHostedRetention(err) {
				if err := d.wait(ctx, delay); err != nil {
					return preparation, reviewexec.PreparationFailureAt("allowance_wait", err)
				}
				continue
			}
			// A post with a lost response may still land: reobserve the same
			// journaled query, never post another, while the budget remains.
			if !last && observed.Reason == "query_post_unproven" && observed.QueryID != "" && hostedPostOutcomeUnknown(err) {
				postLost = true
				if err := d.wait(ctx, delay); err != nil {
					return preparation, reviewexec.PreparationFailureAt("allowance_wait", err)
				}
				continue
			}
			return preparation, reviewHold(hostedAllowanceFailureReason(observed.Reason, err))
		}
		if observed.Observation.State == "available_observed" {
			break
		}
		if observed.Observation.State == "cooldown_observed" {
			if err := retryAllowanceRetention(ctx, d.wait, func() error {
				return RetainHostedCooldown(ctx, d.captures, d.engine, attempt, anchor, fileCount, observed.Capture)
			}); err != nil {
				if retryableHostedRetention(err) || ctx.Err() != nil {
					return preparation, &reviewexec.PreparationRecoveryError{Err: err}
				}
				return preparation, reviewHold("hosted_allowance_unproven")
			}
			if observed.Observation.Reason == reviewprovider.HostedChatCooldownReason {
				if observed.ChatLimitUnparsed {
					// The hour-long fallback is already retained; a failed alert
					// must not undo the hold, so it is only logged.
					if err := instancehealth.ObserveControllerFault(ctx, d.store, "hosted_chat_limit_unparsed/"+operation.ProjectID, fmt.Sprintf("CodeRabbit chat rate-limit reply %d on PR #%d has a wait FireController cannot read; held for an hour as a precaution. Update the chat-limit grammar.", observed.Observation.ResponseCommentID, operation.PullNumber)); err != nil {
						slog.Warn("chat limit fallback alert not recorded", "operation", operation.ID, "error", err)
					}
				}
				return preparation, reviewHold("hosted_chat_cooldown")
			}
			return preparation, reviewHold("hosted_allowance_cooldown")
		}
		if last && observed.Reason == "allowance_not_proven" && observed.Observation.QueryCommentID != 0 {
			return preparation, reviewHold("hosted_allowance_reply_pending")
		}
		if observed.Reason == "allowance_reply_unsupported" && observed.Observation.QueryCommentID != 0 {
			// CodeRabbit answered in wording FireController cannot read: tell
			// operators now, and hold as reply-pending so the reply wait keeps
			// re-reading this same query. Once a grammar fix is deployed the
			// next recheck reads the answer and files the replacement itself;
			// a terminal hold needed a manual request (#168, 12 Dec 2026).
			if err := instancehealth.ObserveControllerFault(ctx, d.store, "hosted_allowance_reply_unsupported/"+operation.ProjectID, fmt.Sprintf("CodeRabbit allowance reply on PR #%d (operation %s) has wording FireController cannot read; the review waits on reply rechecks (hosted_allowance_reply_pending) and resumes by itself once a grammar fix is deployed. Update the allowance grammar.", operation.PullNumber, operation.ID)); err != nil {
				slog.Warn("unsupported allowance reply alert not recorded", "operation", operation.ID, "error", err)
			}
			return preparation, reviewHold("hosted_allowance_reply_pending")
		}
		if last && postLost && observed.Reason == "allowance_not_proven" {
			slog.Warn("hosted allowance query post unproven", "operation", operation.ID, "pull", operation.PullNumber, "passes", pass+1)
			return preparation, reviewHold("hosted_allowance_query_post_unproven")
		}
		if observed.Reason != "allowance_not_proven" || last {
			return preparation, reviewHold("hosted_allowance_unproven")
		}
		if err := d.wait(ctx, delay); err != nil {
			return preparation, reviewexec.PreparationFailureAt("allowance_wait", err)
		}
	}
	if err := retryAllowanceRetention(ctx, d.wait, func() error {
		return core.NormalizeStorageError(RetainHostedAllowance(ctx, d.captures, d.engine, attempt, anchor, fileCount, observed.Capture))
	}); err != nil {
		// CodeRabbit said reviews are available, but retaining that proof
		// failed. Log the fixed refusal so the hold has a provable cause.
		code, message := "unknown", ""
		var refusal *core.Error
		if errors.As(err, &refusal) {
			code, message = refusal.Code, refusal.Message
		}
		slog.Warn("hosted allowance available but not retained", "operation", operation.ID, "pull", operation.PullNumber,
			"code", code, "message", message, "anchor_observed_at", anchor.ObservedAt, "capture", observed.Capture.ID)
		if reviewexec.PreparationStopRefusal(err) {
			// A lane closed or changed mid-preparation is that deliberate stop,
			// not an unproven allowance (11 Dec 2026, #140 closed at 23:22:06).
			return preparation, err
		}
		return preparation, reviewHold("hosted_allowance_unproven")
	}
	if _, err := retainHostedBaseline(ctx, d.provider, d.captures, d.engine, attempt, anchor, actor, d.providerActor()); err != nil {
		return preparation, reviewHold("standing_baseline_unproven")
	}
	if err := publishPreparedAttempt(ctx, d.engine, operation.ProjectID, attempt.ID, plan); err != nil {
		return preparation, reviewexec.PreparationFailureAt("attempt_publication", err)
	}
	intent, err := reviewprovider.HostedTriggerBody(reviewprovider.HostedTriggerIntent{OperationID: operation.ID, AttemptID: attempt.ID, HeadSHA: operation.HeadSHA})
	if err != nil {
		return preparation, reviewexec.PreparationFailureAt("trigger_intent", err)
	}
	d.mu.Lock()
	d.prepared[attempt.ID] = &hostedPrepared{operation: current.Operation, configuration: current.Configuration, plan: plan, workspace: workspace, anchor: anchor, postingActor: actor, expires: time.Now().Add(time.Minute)}
	d.mu.Unlock()
	return reviewexec.Preparation{Anchor: anchor, Intent: intent}, nil
}

// A timer retries the original comparison rather than authorizing new source.
// Observation time and repository spelling may change; stable source must not.
func sameHostedRetryComparison(baseline, current reviewexec.Anchor) bool {
	baseline.ObservedAt = ""
	current.ObservedAt = ""
	baseline.Repository = ""
	current.Repository = ""
	return baseline == current
}

func (d *HostedDriver) Dispatch(ctx context.Context, operation reviewexec.Operation, attempt reviewexec.Attempt, recordTrigger func(context.Context, string) error) (reviewexec.Result, error) {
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
	if ctx == nil || recordTrigger == nil || !sameOperation(operation, prepared.operation) || attempt.ProjectID != operation.ProjectID || attempt.OperationID != operation.ID || attempt.Provider != "coderabbit" || attempt.Account != d.capability.Account || attempt.State != "posting" || attempt.Anchor == nil || *attempt.Anchor != prepared.anchor {
		return failed("execution_binding_changed")
	}
	intent := reviewprovider.HostedTriggerIntent{OperationID: operation.ID, AttemptID: attempt.ID, HeadSHA: operation.HeadSHA}
	body, err := reviewprovider.HostedTriggerBody(intent)
	if err != nil || attempt.Intent != body || attempt.ExternalID != "" {
		return failed("execution_binding_changed")
	}
	reads := newSourceReads(d.provider)
	currentSource, predecessors, err := resolveReviewSource(ctx, d.engine, reads, prepared.anchor.RepositoryID, prepared.configuration, operation)
	if err != nil {
		var refusal *core.Error
		if errors.As(err, &refusal) && refusal.Code == "external_hosted_pending" {
			return failed(refusal.Code)
		}
		return failed(actionRefusalReason(err, "source_admission_changed"))
	}
	// Preserve the exact semantic comparison checked by RecheckSource while
	// keeping the current plan and using this phase's single provider read set.
	if !samePreparedSource(currentSource, prepared.plan) {
		return failed("source_changed")
	}
	if err := d.verify(ctx, prepared.workspace); err != nil {
		return failed("workspace_changed")
	}
	actor, err := d.provider.CurrentActor(ctx)
	if err != nil || actor.ID != prepared.postingActor.ID || actor.Kind != prepared.postingActor.Kind {
		return failed("provider_actor_changed")
	}
	if reason := d.activityRefusal(ctx, currentSource); reason != "" {
		return failed(reason)
	}
	bound, err := d.engine.ReadHostedRecovery(ctx, operation.ProjectID, attempt.ID, d.capability.ID)
	if err != nil || bound.Attempt.Revision != attempt.Revision || bound.Attempt.Intent != body {
		return failed("execution_binding_changed")
	}
	if err := d.engine.VerifyHostedAction(ctx, operation.ProjectID, attempt.ID, attempt.Revision, currentSource, predecessors...); err != nil {
		var refusal *core.Error
		if errors.As(err, &refusal) && refusal.Code == "external_hosted_pending" {
			return failed(refusal.Code)
		}
		return failed(actionRefusalReason(err, "admission_changed"))
	}
	comment, err := d.provider.PostIssueComment(ctx, prepared.plan.Repository.FullName, operation.PullNumber, body)
	if err != nil {
		var failure *reviewprovider.Error
		if errors.As(err, &failure) && !failure.OutcomeUnknown {
			return failed("provider_post_rejected")
		}
		return reviewexec.Result{State: "uncertain", Reason: "trigger_post_unproven"}, nil
	}
	observedAt := time.Now().UTC()
	trigger, err := reviewprovider.RecoverHostedTrigger([]reviewprovider.IssueComment{comment}, true, intent, prepared.postingActor, bound.EarliestPosting, observedAt)
	if err != nil || trigger.State != "adopted" {
		return reviewexec.Result{State: "uncertain", Reason: "trigger_post_unproven"}, nil
	}
	externalID := strconv.FormatInt(trigger.CommentID, 10)
	retentionCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = recordTrigger(retentionCtx, externalID)
	if err == nil {
		_ = d.engine.RecordHostedSubmissionEvidence(retentionCtx, operation.ProjectID, attempt.ID, *attempt.Anchor, trigger, observedAt)
	}
	cancel()
	if err != nil {
		return reviewexec.Result{State: "uncertain", Reason: "trigger_recording_pending", ExternalID: externalID}, nil
	}
	// Retain at most one observation while owning a supervisor slot. The
	// supervisor journals uncertainty; scheduled recovery owns further reads
	// through the original trigger and reservation, without another post.
	observed, err := observeHostedAttempt(ctx, d.recoveryReader(), d.captures, d.engine, operation.ProjectID, attempt.ID, d.capability.ID, prepared.postingActor, d.providerActor(), false)
	if err == nil {
		if observed.State == "rate_limited" || observed.State == "failed" {
			return reviewexec.Result{State: observed.State, Reason: observed.Reason, ExternalID: externalID}, nil
		}
		if observed.State == "completed" {
			return reviewexec.Result{State: "completed", Reason: "hosted_evidence_retained", ExternalID: externalID}, nil
		}
		if observed.Reason == "hosted_observation_capacity" || observed.Reason == "hosted_finished_inventory_unproven" {
			return reviewexec.Result{State: "uncertain", Reason: observed.Reason, ExternalID: externalID}, nil
		}
		if observed.Reason == "conflicting_trigger_evidence" || observed.Reason == "trigger_identity_changed" {
			return reviewexec.Result{State: "uncertain", Reason: "hosted_observation_conflict", ExternalID: externalID}, nil
		}
	}
	return reviewexec.Result{State: "uncertain", Reason: "hosted_observation_pending", ExternalID: externalID}, nil
}

func hostedPostOutcomeUnknown(err error) bool {
	var failure *reviewprovider.Error
	return errors.As(err, &failure) && failure.OutcomeUnknown
}

// Keep only maintained stage facts and typed failure classes. Provider text,
// private capture paths and unknown errors never become operation reasons.
func hostedAllowanceFailureReason(stage string, err error) string {
	var held *core.Error
	if errors.As(err, &held) && held.Code == "review_held" {
		if details, ok := held.Details.(map[string]string); ok && details["reason"] == "hosted_chat_cooldown" {
			return "hosted_chat_cooldown"
		}
	}
	switch stage {
	case "query_history_incomplete":
		if retryableHostedRetention(err) {
			return "hosted_allowance_history_unavailable"
		}
		var provider *reviewprovider.Error
		if errors.As(err, &provider) {
			switch provider.Code {
			case "provider_invalid_response":
				return "hosted_allowance_history_invalid"
			case "provider_unavailable", "provider_rate_limited", "provider_unauthorized", "provider_not_found":
				return "hosted_allowance_history_unavailable"
			}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "hosted_allowance_history_unavailable"
		}
	case "query_capture_unavailable":
		var local *core.Error
		if errors.As(err, &local) {
			switch local.Code {
			case "validation_failed":
				return "hosted_allowance_capture_invalid"
			case "capture_unavailable", "storage_unavailable":
				return "hosted_allowance_capture_unavailable"
			}
		}
	case "query_post_unproven":
		return "hosted_allowance_query_post_unproven"
	case "query_recording_pending":
		return "hosted_allowance_query_recording_pending"
	case "query_capture_recording_pending":
		return "hosted_allowance_capture_recording_pending"
	}
	return "hosted_allowance_unproven"
}
