package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviews"
)

func (e *Engine) observeLifecycle(ctx context.Context, target lifecycleTarget, s *lifecycleSchedule) (result error) {
	if target.watch != nil {
		return e.observeCIWatch(ctx, target, s)
	}
	state, head := "", ""
	retainedState := target.comparison.state
	var providerErr error
	ciCollected := false
	published := false
	defer func() {
		if result != nil {
			// No health success may survive a rolled-back write. Isolate only
			// errors explicitly attributed to this project's configuration or
			// this PR's display metadata, never arbitrary history corruption.
			published = false
		}
		if !published {
			state = retainedState
		}
		s.finish(target, state, head, ciCollected, published, providerErr)
		if ctx.Err() == nil && lifecycleStoredStateCode(result, target.project, target.number) != "" {
			s.holdStoredState(target.project, target.number, target.lane, target.wakeComparison, result)
			result = nil
		}
	}()
	// Recheck selected configuration before provider work. A pause-only change
	// is intentionally harmless; changing repository, enrollment or capability holds.
	var bound bool
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		bound, err = e.lifecycleBinding(ctx, tx, target)
		return err
	})
	if err != nil || !bound {
		return err
	}
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	repo, err := target.reader.Repository(readCtx, target.repository)
	if err != nil {
		cancel()
		providerErr = err
		retainedState = e.lifecycleProviderRetryState(ctx, target, retainedState)
		return nil
	}
	if repo.ID != target.repository || !repository.MatchString(repo.FullName) {
		cancel()
		providerErr = &reviewprovider.Error{Code: "provider_invalid_response"}
		retainedState = e.lifecycleProviderRetryState(ctx, target, retainedState)
		return nil
	}
	var pull reviewprovider.Pull
	var terminalAt string
	if reader, ok := target.reader.(interface {
		PullWithTerminalTime(context.Context, string, int64) (reviewprovider.Pull, string, error)
	}); ok {
		pull, terminalAt, err = reader.PullWithTerminalTime(readCtx, repo.FullName, target.number)
	} else {
		pull, err = target.reader.Pull(readCtx, repo.FullName, target.number)
		if pull.Merged {
			terminalAt = pull.MergedAt
		}
	}
	cancel()
	if err != nil {
		providerErr = err
		retainedState = e.lifecycleProviderRetryState(ctx, target, retainedState)
		return nil
	}
	if !sameTarget(pull, target.repository, target.number) || pull.State != "open" && pull.State != "closed" || pull.Merged && pull.State != "closed" || pull.ChangedFiles < 0 || strings.TrimSpace(pull.Title) == "" {
		providerErr = &reviewprovider.Error{Code: "provider_invalid_response"}
		retainedState = e.lifecycleProviderRetryState(ctx, target, retainedState)
		return nil
	}
	plan := SourcePlan{Repository: repo, Pull: pull, ObservedAt: stamp()}
	display := sourceDisplayPull(plan)
	// Reject invalid display fields before claiming a current comparison or
	// doing enrichment. The publisher can omit invalid records in a batch,
	// but a skipped PR must never count as a successful lifecycle observation.
	if !reviews.ValidSourceDisplayMetadata(display) {
		providerErr = &reviewprovider.Error{Code: "provider_invalid_response"}
		retainedState = e.lifecycleProviderRetryState(ctx, target, retainedState)
		return nil
	}
	state, head = display.State, pull.HeadSHA
	mergeability := pull.Mergeability
	if mergeability != "mergeable" && mergeability != "conflicting" {
		mergeability = "unknown"
	}
	mergeState := pull.MergeStateStatus
	switch mergeState {
	case "BEHIND", "BLOCKED", "CLEAN", "DIRTY", "DRAFT", "HAS_HOOKS", "UNKNOWN", "UNSTABLE":
	default:
		mergeState = "UNKNOWN"
	}
	target.due.baseSHA, target.due.baseRef = pull.BaseSHA, pull.BaseRef
	if target.lane == lifecycleMetadata {
		err = retrySourceRefreshLocal(ctx, func() error {
			published = false
			return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				bound, err := e.lifecycleBinding(ctx, tx, target)
				if err != nil || !bound {
					return err
				}
				current, err := readLifecycleComparison(ctx, tx, target.project, target.number)
				if err != nil {
					return err
				}
				// A superseding publication owns the cadence even when this
				// observation cannot publish. Use only the retained state.
				retainedState = current.state
				if current != target.comparison {
					return nil
				}
				// CI/display facts can advance during the cheap read. Refresh
				// the display baseline only if the original lifecycle still binds.
				pin, continuous, _, err := reviews.CheckSourceMetadataPin(ctx, tx, target.pins[target.number])
				if err != nil || !continuous {
					return err
				}
				_, err = reviews.PublishVerifiedSourceStatus(ctx, tx, core.Scope{ProjectID: target.project, PrincipalID: "service-lifecycle-sync"}, target.repository, map[int64]reviews.SourceMetadataPin{target.number: pin}, reviews.SourceStatus{Pull: display, VerifiedRepository: repo, Mergeability: mergeability, MergeStateStatus: mergeState}, terminalAt)
				published = err == nil
				return err
			})
		})
		if err == nil && published {
			target.due.successAt = s.options.Now()
		}
		return err
	}
	// A fresh enrichment read is not permission to move the stored comparison.
	// Let the independent metadata lane publish movement first, then collect
	// expensive evidence for exactly that retained comparison.
	err = e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		bound, err = e.lifecycleEnrichmentCurrent(ctx, tx, &target, lifecycleComparison{head, pull.BaseSHA, pull.BaseRef, state}, &retainedState)
		return err
	})
	if err != nil || !bound {
		return err
	}
	ciState := ""
	ciReason := ""
	// CI is less frequent than lifecycle reads. Same-comparison retained status
	// is not refreshed by a cheap poll; a new head always requires fresh evidence.
	collectCI := state == "open" && (target.forceCI || target.due.ciHead != head || target.due.ciBaseSHA != pull.BaseSHA || target.due.ciBaseRef != pull.BaseRef || !s.options.Now().Before(target.due.ci))
	if collectCI {
		// A failed collection supplies no replacement commit identity. Keep a
		// known webhook alias only while its original comparison still binds;
		// this does not preserve CI success or bypass normal retry backoff.
		if target.due.ciHead != head || target.due.ciBaseSHA != pull.BaseSHA || target.due.ciBaseRef != pull.BaseRef {
			target.due.ciCommit = ""
		}
		ciCollected = true
		ciState = "unknown"
		ciReason = "ci_reader_unavailable"
		if reader, ok := target.reader.(sourceCIReader); ok {
			ciReason = "ci_observation_invalid"
			ciCtx, ciCancel := context.WithTimeout(ctx, reviewprovider.CIObservationTimeout)
			observation, readErr := reader.ObserveRequiredCI(ciCtx, sourceCITarget(sourcePlanObservation(plan)))
			if readErr != nil {
				providerErr = readErr
				// Classify before cleanup cancels the collection context, or an
				// ordinary provider failure would look like caller cancellation.
				ciReason = sourceCIErrorReason(ciCtx, readErr)
			} else if validSourceCI(observation, sourcePlanObservation(plan)) && !observation.StartedAt.Before(mustLifecycleTime(plan.ObservedAt)) && !observation.ObservedAt.Before(observation.StartedAt) && !observation.ObservedAt.After(time.Now().Add(5*time.Second)) {
				target.due.ciCommit = observation.SelectedCommitSHA
				ciReason = observation.Reason
				if ciReason == "" && observation.State == "unproven" {
					ciReason = "ci_unproven"
				}
				ciState = sourceCIQueueState(observation.State)
			}
			ciCancel()
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	var external []reviewprovider.ExternalHostedRun
	var hostedCollected bool
	var externalErr error
	if !target.ciOnly {
		external, hostedCollected, externalErr = collectExternalHosted(ctx, target, repo.FullName, providerErr)
	}
	if externalErr != nil && (providerErr == nil || lifecycleProviderDelay(externalErr, 0) > lifecycleProviderDelay(providerErr, 0)) {
		providerErr = externalErr
	}
	if ctx.Err() != nil {
		return nil
	}
	externalDeferred := false
	collectionErr := providerErr
	err = retryLifecyclePublication(ctx, func(appendLimit int) error {
		externalDeferred = false
		providerErr = collectionErr
		published = false
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			bound, err := e.lifecycleBinding(ctx, tx, target)
			if err != nil || !bound {
				return err
			}
			bound, err = e.lifecycleEnrichmentCurrent(ctx, tx, &target, lifecycleComparison{head, pull.BaseSHA, pull.BaseRef, state}, &retainedState)
			if err != nil || !bound {
				return err
			}
			_, err = reviews.PublishVerifiedSourceStatus(ctx, tx, core.Scope{ProjectID: target.project, PrincipalID: "service-lifecycle-sync"}, target.repository, target.pins, reviews.SourceStatus{Pull: display, VerifiedRepository: repo, CIState: ciState, Mergeability: mergeability, MergeStateStatus: mergeState}, terminalAt)
			if err != nil {
				return err
			}
			published = true
			if externalErr == nil && len(external) > 0 {
				if appendLimit == 0 {
					externalDeferred = true
					if providerErr == nil {
						providerErr = externalHostedUnproven()
					}
					return nil
				}
				runs, held, err := e.externalHostedInputs(ctx, tx, target, external, appendLimit)
				if err != nil {
					return err
				}
				if held && providerErr == nil {
					providerErr = externalHostedUnproven()
				}
				externalDeferred = held
				if len(runs) > 0 {
					unsupported, err := publishExternalHostedInputsBounded(ctx, tx, target, runs, appendLimit, verifiedExternalHostedIdentities(external))
					if unsupported && providerErr == nil {
						providerErr = externalHostedUnproven()
					}
					externalDeferred = externalDeferred || unsupported
					return err
				}
			}
			return nil
		})
	})
	if err == nil && published {
		if collectCI {
			target.due.ciCheckedAt = s.options.Now()
			target.due.ciError = ciReason
		}
		if target.hostedRefusal != "" {
			target.due.hostedCheckedAt = s.options.Now()
			target.due.hostedError = target.hostedRefusal
		}
		if hostedCollected {
			target.due.hostedCheckedAt = s.options.Now()
			target.due.hostedError = lifecycleErrorCode(externalErr)
			if externalErr == nil && externalDeferred {
				target.due.hostedError = lifecycleErrorCode(externalHostedUnproven())
			}
		}
	}
	return err
}

// A provider failure before comparison validation does not establish that a
// terminal claim is still current. Reuse the local retained cadence if proved.
func (e *Engine) lifecycleProviderRetryState(ctx context.Context, target lifecycleTarget, state string) string {
	if (state != "closed" && state != "merged") || ctx.Err() != nil {
		return state
	}
	retryState := "open"
	_ = e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		bound, err := e.lifecycleBinding(ctx, tx, target)
		if err != nil || !bound {
			return err
		}
		current, err := readLifecycleComparison(ctx, tx, target.project, target.number)
		if err == nil {
			retryState = current.state
		}
		return err
	})
	return retryState
}

func (e *Engine) lifecycleEnrichmentCurrent(ctx context.Context, tx *sql.Tx, target *lifecycleTarget, comparison lifecycleComparison, retainedState *string) (bool, error) {
	current, err := readLifecycleComparison(ctx, tx, target.project, target.number)
	if err != nil {
		return false, err
	}
	// A superseding publication owns the cadence even if this read cannot publish.
	*retainedState = current.state
	if current != comparison {
		return false, nil
	}
	pin, continuous, sameDisplay, err := reviews.CheckEnrichmentSourceMetadataPin(ctx, tx, target.pins[target.number])
	currentPin := err == nil && continuous && sameDisplay
	// A metadata-only publication invalidates the pin, not this CI request.
	// Preserve its generation with the existing attempt time so retry remains
	// throttled and still collects CI before the ordinary CI interval expires.
	target.retainCIHint = err == nil && pin.Present() && !currentPin && target.forceCI && comparison == target.comparison
	return currentPin, err
}

// A locally expensive batch must not monopolize a scheduler worker by retrying
// the same rolled-back transaction forever. Reduce the append budget after an
// overload, ultimately retaining lifecycle metadata alone. Deferred external
// results remain discoverable at the next tick. Never repeat provider reads.
func retryLifecyclePublication(ctx context.Context, publish func(int) error) error {
	limit := 100
	return retrySourceRefreshLocal(ctx, func() error {
		err := publish(limit)
		var failure *core.Error
		if limit > 0 && errors.As(err, &failure) && failure.Code == "overloaded" {
			limit /= 2
		}
		return err
	})
}

func mustLifecycleTime(value string) time.Time {
	instant, _ := time.Parse(time.RFC3339Nano, value)
	return instant
}

func (e *Engine) lifecycleBinding(ctx context.Context, tx *sql.Tx, target lifecycleTarget) (bool, error) {
	c, err := readLifecycleConfiguration(ctx, tx, target.project)
	if err != nil {
		return false, err
	}
	var repo int64
	if err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, target.project).Scan(&repo); err != nil {
		return false, err
	}
	cap, ok := e.capabilities[c.CapabilityID]
	if !ok || repo != target.repository || cap.Fingerprint != target.fingerprint || !sameSourceConfiguration(c, target.configuration) {
		return false, nil
	}
	var visible bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_pulls p WHERE p.project_id=? AND p.number=? AND NOT EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=p.project_id AND r.number=p.number))`, target.project, target.number).Scan(&visible); err != nil {
		return false, err
	}
	return visible, nil
}
