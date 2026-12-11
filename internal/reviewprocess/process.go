// Package reviewprocess runs the configured agent CLI against a verified,
// immutable workspace. It never admits work or invokes a provider itself.
package reviewprocess

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/reviewworkspace"
	"github.com/benhook1013/FireController/internal/strictjson"
)

const usageTimeout = 15 * time.Second
const reviewTimeout = 20 * time.Minute
const permitLifetime = 60 * time.Second
const maxUsageOutput = 64 << 10
const maxReviewOutput = 16 << 20
const maxErrorOutput = 64 << 10

// FailureStage is a closed diagnostic category for an unsuccessful usage query.
// The zero value leaves failures outside known command stages unclassified.
type FailureStage string

const (
	FailureStageCommandNotStarted FailureStage = "command_not_started"
	FailureStageTimeout           FailureStage = "timeout"
	FailureStageCommandFailed     FailureStage = "command_failed"
	FailureStageResponseUnproven  FailureStage = "response_unproven"
	FailureStageLookupFailed      FailureStage = "lookup_failed"
)

// Error contains only a stable public classification. It never includes a
// filesystem path, provider output, executable stderr or underlying error.
type Error struct {
	FailureStage   FailureStage
	Code           string
	OutcomeUnknown bool
}

func (e *Error) Error() string {
	switch e.Code {
	case "configuration_invalid":
		return "Review process configuration is invalid."
	case "usage_unavailable":
		return "Included review allowance could not be verified."
	case "rate_limited":
		return "No included review allowance is currently available."
	case "source_changed":
		return "The verified review workspace changed during execution."
	case "permit_required":
		return "Verify included allowance for this workspace before reviewing."
	case "process_failed":
		return "The review process could not be completed safely."
	default:
		return "The review process is unavailable."
	}
}

type Usage struct {
	Remaining        int64
	Limit            int64
	FullCapacityInMS int64
	RollingWindowMS  int64
}

type Capture struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	Started  bool
	// Exited proves the leader was reaped and the owned process group was absent.
	Exited bool
	// Interrupted records that a started review did not establish a clean
	// execution result even if its process later exited.
	Interrupted bool
}

type Runner struct {
	manager           *reviewworkspace.Manager
	executable        string
	env               []string
	mu                sync.Mutex
	permits           map[workspaceKey]*usagePermit
	usageGeneration   map[workspaceKey]usageQuery
	pendingQuotaZeros map[uint64]pendingQuotaZero
	nextGeneration    atomic.Uint64
	usageTimeout      time.Duration
	now               func() time.Time
	home              string      // configured HOME, the source of login files
	homeRoot          string      // private parent of per-run homes, when isolated
	homeRootIdentity  os.FileInfo // verified private directory admitted at configuration
}

type usageQuery struct {
	generation     uint64
	launched       uint64
	organization   string
	positiveFenced bool
}

// A parsed zero blocks older matching starts until its process and source
// evidence are verified. done is closed on both success and failure.
type pendingQuotaZero struct {
	repository, organization string
	done                     chan struct{}
}

type usagePermit struct {
	workspace workspaceKey
	issued    time.Time
	claimed   bool          // guarded by Runner.mu; the permit remains quota-fenceable
	withdrawn chan struct{} // closed under Runner.mu when this exact permit leaves the map
}

type workspaceKey struct {
	directory, comparison, candidate, base, mergeBase, patch, repositoryCanonical string
}

// Option configures an operator-owned process runner.
type Option func(*Runner) error

// WithUsageTimeout selects the allowance probe deadline shared by HOME preparation,
// the final prelaunch workspace verification, and up to two subprocess attempts.
// It neither extends the caller context nor grants permission to start a review.
func WithUsageTimeout(timeout time.Duration) Option {
	return func(r *Runner) error {
		if timeout < time.Second || timeout > time.Minute {
			return processError("configuration_invalid", false)
		}
		r.usageTimeout = timeout
		return nil
	}
}

// New resolves the executable once and builds a closed child environment.
// Authentication options and deadlines are operator-owned, never worker commands.
func New(manager *reviewworkspace.Manager, executable string, authenticationEnvironment map[string]string, options ...Option) (*Runner, error) {
	if !processGroupsSupported || manager == nil || executable == "" || strings.IndexByte(executable, 0) >= 0 {
		return nil, processError("configuration_invalid", false)
	}
	resolved, err := exec.LookPath(executable)
	if err != nil {
		return nil, processError("configuration_invalid", false)
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return nil, processError("configuration_invalid", false)
	}
	allowed := map[string]bool{"HOME": true, "USERPROFILE": true, "APPDATA": true, "LOCALAPPDATA": true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_CACHE_HOME": true}
	env := make([]string, 0, 12+len(authenticationEnvironment))
	for _, key := range []string{"PATH", "SystemRoot", "TMP", "TEMP", "TMPDIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	for key, value := range authenticationEnvironment {
		if !allowed[key] || value == "" || len(value) > 4096 || !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 || !filepath.IsAbs(value) {
			return nil, processError("configuration_invalid", false)
		}
		env = append(env, key+"="+value)
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "LANG=C.UTF-8", "NO_COLOR=1")
	home := authenticationEnvironment["HOME"]
	runner := &Runner{home: home, manager: manager, executable: resolved, env: env, now: time.Now, usageTimeout: usageTimeout, permits: map[workspaceKey]*usagePermit{}, usageGeneration: map[workspaceKey]usageQuery{}}
	for _, option := range options {
		if option == nil {
			return nil, processError("configuration_invalid", false)
		}
		if err := option(runner); err != nil {
			return nil, err
		}
	}
	return runner, nil
}

func processError(code string, unknown bool) error {
	return &Error{Code: code, OutcomeUnknown: unknown}
}

// Usage checks allowance against the pinned workspace and expected account and
// repository. An explicit provider lookup failure gets one retry within the same
// deadline. Every call replaces any old one-use permit, including failed checks.
func (r *Runner) Usage(ctx context.Context, workspace reviewworkspace.Workspace, expectedRepository, expectedOrganization string) (Usage, error) {
	// Exact workspace permits coexist until a fresh, verified same-quota
	// exhaustion invalidates older admissions.
	key := keyFor(workspace)
	r.mu.Lock()
	for other, permit := range r.permits {
		if r.now().Sub(permit.issued) > permitLifetime {
			r.withdrawReviewPermit(other)
			delete(r.usageGeneration, other)
		}
	}
	// Use a runner-wide sequence even after a workspace entry has been
	// evicted or its permit consumed. An older in-flight query must never
	// match a newly created entry for the same exact workspace.
	generation := r.nextGeneration.Add(1)
	r.usageGeneration[key] = usageQuery{generation: generation, organization: expectedOrganization}
	r.withdrawReviewPermit(key)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.permits[key] == nil && r.usageGeneration[key].generation == generation {
			delete(r.usageGeneration, key)
		}
		r.mu.Unlock()
	}()
	if ctx == nil || ctx.Err() != nil || !validRepository(expectedRepository) || !validSelector(expectedOrganization) || workspace.RepositoryCanonical != expectedRepository {
		return Usage{}, processError("usage_unavailable", false)
	}
	if err := r.manager.Verify(ctx, workspace); err != nil {
		if ctx.Err() != nil || reviewworkspace.IsOperationalError(err) {
			return Usage{}, processError("usage_unavailable", false)
		}
		return Usage{}, processError("source_changed", false)
	}
	commandCtx, cancel := context.WithTimeout(ctx, r.usageTimeout)
	defer cancel()
	if commandCtx.Err() != nil {
		return Usage{}, processError("usage_unavailable", false)
	}
	// One token supersedes this exact workspace query. Each actual probe
	// receives separate launch ordering after HOME preparation.
	var observedZero uint64
	var capturedAt time.Time
	releaseZero := func() {
		if observedZero == 0 {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		close(r.pendingQuotaZeros[observedZero].done)
		delete(r.pendingQuotaZeros, observedZero)
		observedZero = 0
	}
	defer releaseZero()
	read := func() (Usage, error) {
		releaseZero()
		return r.readUsage(commandCtx, workspace, expectedRepository, expectedOrganization, generation, func(stdout []byte, usable bool) {
			if !usable {
				return
			}
			// Register the provisional hold at collection, before parsing
			// bounded output. A nonzero or unproven result releases it.
			observedZero, capturedAt = r.beginPendingQuotaZero(key, expectedOrganization)
			result, err := parseUsage(stdout, expectedRepository, expectedOrganization)
			if !errors.Is(err, errUsageBillingActive) && (err != nil || result.Remaining != 0) {
				releaseZero()
			}
		})
	}
	usage, err := readUsageWithLookupRetry(ctx, commandCtx, read)
	billingActive := errors.Is(err, errUsageBillingActive)
	if err != nil && !billingActive {
		if ctx.Err() != nil {
			return Usage{}, processError("usage_unavailable", false)
		}
		return Usage{}, err
	}
	if err := r.manager.Verify(ctx, workspace); err != nil {
		if ctx.Err() != nil || reviewworkspace.IsOperationalError(err) {
			return Usage{}, processError("usage_unavailable", false)
		}
		return Usage{}, processError("source_changed", false)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	query := r.usageGeneration[key]
	// A verified zero or active billing can retire older matching permits
	// even when a refresh superseded this caller or the caller canceled.
	if (billingActive || usage.Remaining == 0) && observedZero != 0 {
		r.fenceOlderQuotaPermits(key, expectedOrganization, generation, observedZero)
	}
	if ctx.Err() != nil {
		return Usage{}, processError("usage_unavailable", false)
	}
	if billingActive {
		return Usage{}, &Error{Code: "usage_unavailable", FailureStage: FailureStageResponseUnproven}
	}
	if generation != query.generation {
		return Usage{}, processError("usage_unavailable", false)
	}
	if usage.Remaining == 0 {
		return usage, processError("rate_limited", false)
	}
	if query.positiveFenced {
		return Usage{}, processError("usage_unavailable", false)
	}
	permit := &usagePermit{workspace: key, issued: capturedAt, withdrawn: make(chan struct{})}
	if !freshReviewPermit(permit, key, r.now()) {
		return Usage{}, processError("usage_unavailable", false)
	}
	r.permits[key] = permit
	return usage, nil
}

// withdrawReviewPermit is called under r.mu. A waiter may already be sleeping
// on a different quota observation; wake it without affecting that probe.
func (r *Runner) withdrawReviewPermit(key workspaceKey) {
	if permit := r.permits[key]; permit != nil {
		delete(r.permits, key)
		if permit.withdrawn != nil {
			close(permit.withdrawn)
		}
	}
}

// Both probes share the original deadline. A completed retry owns its
// result, even if its deferred HOME writeback outlasts that deadline.
func readUsageWithLookupRetry(ctx, commandCtx context.Context, read func() (Usage, error)) (Usage, error) {
	usage, err := read()
	var failure *Error
	if !errors.As(err, &failure) || failure.FailureStage != FailureStageLookupFailed {
		return usage, err
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		if commandCtx.Err() == nil {
			return read()
		}
	case <-commandCtx.Done():
	}
	if errors.Is(commandCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return Usage{}, &Error{Code: "usage_unavailable", FailureStage: FailureStageTimeout}
	}
	return usage, err
}

// fenceOlderQuotaPermits is called under r.mu. The runner owns a single
// configured account; the validated repository and organization determine
// which exact workspace admissions can share this exhaustion observation.
// A read that started before the zero was captured may overlap it; its
// eventual completion order cannot make that earlier read provably fresh.
func (r *Runner) fenceOlderQuotaPermits(key workspaceKey, organization string, zeroGeneration, observedZero uint64) {
	for other, query := range r.usageGeneration {
		if !(other == key && query.generation == zeroGeneration) &&
			query.launched != 0 && query.launched < observedZero &&
			other.repositoryCanonical == key.repositoryCanonical && query.organization == organization {
			if r.permits[other] != nil {
				r.withdrawReviewPermit(other)
				delete(r.usageGeneration, other)
			} else {
				// Do not discard the latest in-flight read for this workspace:
				// its own verified zero may be newer than this observation.
				query.positiveFenced = true
				r.usageGeneration[other] = query
			}
		}
	}
}

func (r *Runner) beginPendingQuotaZero(key workspaceKey, organization string) (uint64, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pendingQuotaZeros == nil {
		r.pendingQuotaZeros = make(map[uint64]pendingQuotaZero)
	}
	order := r.nextGeneration.Add(1)
	r.pendingQuotaZeros[order] = pendingQuotaZero{key.repositoryCanonical, organization, make(chan struct{})}
	return order, r.now()
}

// pendingQuotaWait is called under r.mu, in the same admission check that
// consumes a permit. Newer and unrelated quota admissions need not wait.
func (r *Runner) pendingQuotaWait(key workspaceKey) <-chan struct{} {
	query := r.usageGeneration[key]
	for order, pending := range r.pendingQuotaZeros {
		if query.launched != 0 && query.launched < order &&
			key.repositoryCanonical == pending.repository && query.organization == pending.organization {
			return pending.done
		}
	}
	return nil
}

func (r *Runner) startUsageProbe(ctx context.Context, key workspaceKey, token uint64, verify func(context.Context) error, launch func() error) error {
	var startedOrder uint64
	if err := r.lockVerifiedLaunch(ctx, verify, func() error {
		query := r.usageGeneration[key]
		if query.generation != token {
			return processError("usage_unavailable", false)
		}
		// Publish the launch reservation before releasing the lock so a
		// newer observation can fence this probe during OS process creation.
		startedOrder = r.nextGeneration.Add(1)
		query.launched = startedOrder
		query.positiveFenced = false
		r.usageGeneration[key] = query
		return nil
	}); err != nil {
		return err
	}
	err := ctx.Err()
	if err == nil {
		err = launch()
	}
	if err != nil {
		r.mu.Lock()
		query := r.usageGeneration[key]
		if query.generation == token && query.launched == startedOrder {
			query.launched = 0
			query.positiveFenced = false
			r.usageGeneration[key] = query
		}
		r.mu.Unlock()
	}
	return err
}

func (r *Runner) readUsage(ctx context.Context, workspace reviewworkspace.Workspace, repository, organization string, token uint64, markCapture func([]byte, bool)) (Usage, error) {
	start := func(ctx context.Context, launch func() error) error {
		return r.startUsageProbe(ctx, keyFor(workspace), token, func(ctx context.Context) error {
			err := r.manager.Verify(ctx, workspace)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if reviewworkspace.IsOperationalError(err) {
					return processError("usage_unavailable", false)
				}
				return processError("source_changed", false)
			}
			return nil
		}, launch)
	}
	result := r.runWithCompletion(ctx, workspace.Directory, []string{"usage", "--agent"}, maxUsageOutput, maxErrorOutput, start, nil, markCapture)
	return classifyUsageRun(result, repository, organization)
}

func classifyUsageRun(result runResult, repository, organization string) (Usage, error) {
	if result.err == nil && result.capture.Started && result.capture.Exited && (result.capture.ExitCode == 0 || result.capture.ExitCode == 1) {
		usage, err := parseUsage(result.capture.Stdout, repository, organization)
		if errors.Is(err, errUsageLookupFailed) {
			return Usage{}, &Error{Code: "usage_unavailable", FailureStage: FailureStageLookupFailed}
		}
		if result.capture.ExitCode == 0 {
			if errors.Is(err, errUsageBillingActive) {
				return Usage{}, err
			}
			if err != nil {
				return Usage{}, &Error{Code: "usage_unavailable", FailureStage: FailureStageResponseUnproven}
			}
			return usage, nil
		}
	}
	var refusal *Error
	if !result.capture.Started && errors.As(result.err, &refusal) {
		return Usage{}, refusal
	}
	stage := FailureStageCommandFailed
	if errors.Is(result.commandContextErr, context.DeadlineExceeded) {
		stage = FailureStageTimeout
	} else if !result.capture.Started {
		stage = FailureStageCommandNotStarted
	}
	return Usage{}, &Error{Code: "usage_unavailable", FailureStage: stage}
}

// Review consumes the exact fresh usage permit before starting one process.
// A returned capture is raw evidence for a caller-owned private journal; this
// package does not classify success from exit status or inspect provider data.
func (r *Runner) Review(ctx context.Context, workspace reviewworkspace.Workspace) (Capture, error) {
	return r.ReviewWithStart(ctx, workspace, nil)
}

// ReviewWithStart reports successful OS process creation before waiting. A
// non-nil callback runs synchronously and must return promptly; it must not
// wait for the child or for ReviewWithStart to return. The notification is
// not evidence that provider review work began.
func (r *Runner) ReviewWithStart(ctx context.Context, workspace reviewworkspace.Workspace, onStart func(time.Time)) (Capture, error) {
	if ctx == nil || ctx.Err() != nil {
		return Capture{}, processError("process_failed", false)
	}
	if err := r.manager.Verify(ctx, workspace); err != nil {
		if ctx.Err() != nil || reviewworkspace.IsOperationalError(err) {
			return Capture{}, processError("process_failed", false)
		}
		return Capture{}, processError("source_changed", false)
	}
	key := keyFor(workspace)
	permit := r.claimReviewPermit(key)
	if permit == nil {
		return Capture{}, processError("permit_required", false)
	}
	// Keep admission visible to a newer observation until start, but a
	// terminal pre-start failure must not make this one-use permit reusable.
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.permits[key] == permit {
			r.withdrawReviewPermit(key)
			delete(r.usageGeneration, key)
		}
	}()
	commandCtx, cancel := context.WithTimeout(ctx, reviewTimeout)
	defer cancel()
	if commandCtx.Err() != nil {
		return Capture{}, processError("process_failed", false)
	}
	start := func(ctx context.Context, launch func() error) error {
		return r.startWithReviewPermit(ctx, key, permit, func(ctx context.Context) error {
			return r.manager.Verify(ctx, workspace)
		}, launch)
	}
	result := r.runWithCompletion(commandCtx, workspace.Directory, []string{"review", "--agent", "--committed", "--base", workspace.ComparisonRef}, maxReviewOutput, maxErrorOutput, start, onStart, nil)
	var refusal *Error
	if !result.capture.Started && errors.As(result.err, &refusal) {
		return result.capture, refusal
	}
	if err := r.manager.Verify(ctx, workspace); err != nil {
		result.capture.Interrupted = result.capture.Started
		if ctx.Err() != nil || reviewworkspace.IsOperationalError(err) {
			return result.capture, processError("process_failed", result.capture.Started)
		}
		return result.capture, processError("source_changed", result.capture.Started)
	}
	// A terminal provider response does not prove that the owned group exited.
	// Preserve the raw capture and leave the dispatch outcome uncertain.
	if result.err != nil || result.capture.Started && !result.capture.Exited {
		result.capture.Interrupted = result.capture.Started
		return result.capture, processError("process_failed", result.capture.Started)
	}
	return result.capture, nil
}

// Only the caller that claims this exact permit can enter preparation and
// retire it on failure. Keep it in the map so refresh and exhaustion still
// invalidate it before launch.
func (r *Runner) claimReviewPermit(key workspaceKey) *usagePermit {
	r.mu.Lock()
	defer r.mu.Unlock()
	permit := r.permits[key]
	if !freshReviewPermit(permit, key, r.now()) {
		if permit != nil {
			r.withdrawReviewPermit(key)
			delete(r.usageGeneration, key)
		}
		return nil
	}
	if permit.claimed {
		return nil
	}
	permit.claimed = true
	return permit
}

func freshReviewPermit(permit *usagePermit, key workspaceKey, now time.Time) bool {
	return permit != nil && permit.workspace == key && !now.Before(permit.issued) && now.Sub(permit.issued) <= permitLifetime
}

// Verify without blocking unrelated permit bookkeeping. An unsuccessful
// TryLock invalidates that verification: wait briefly, then verify again
// rather than allowing a workspace check to age during admission contention.
func (r *Runner) lockVerifiedLaunch(ctx context.Context, verify func(context.Context) error, launch func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := verify(ctx); err != nil {
			return err
		}
		if r.mu.TryLock() {
			defer r.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			return launch()
		}
		for !r.mu.TryLock() {
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
		r.mu.Unlock()
	}
}

var errQuotaObservationPending = errors.New("same-quota observation pending verification")

func (r *Runner) startWithReviewPermit(ctx context.Context, key workspaceKey, expected *usagePermit, verify func(context.Context) error, launch func() error) error {
	for {
		select {
		case <-expected.withdrawn:
			if ctx.Err() == nil {
				return processError("permit_required", false)
			}
		default:
		}
		var wait <-chan struct{}
		err := r.lockVerifiedLaunch(ctx, func(ctx context.Context) error {
			if err := verify(ctx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if reviewworkspace.IsOperationalError(err) {
					return processError("process_failed", false)
				}
				return processError("source_changed", false)
			}
			return nil
		}, func() error {
			// A replacement or same-quota exhaustion during verification must
			// never consume or use the replacement permit.
			if actual := r.permits[key]; actual != expected || actual == nil {
				return processError("permit_required", false)
			}
			if !freshReviewPermit(expected, key, r.now()) {
				return processError("permit_required", false)
			}
			if wait = r.pendingQuotaWait(key); wait != nil {
				return errQuotaObservationPending
			}
			// Consuming the permit commits this one launch reservation.
			// No process creation or callback runs under the runner lock.
			r.withdrawReviewPermit(key)
			delete(r.usageGeneration, key)
			return nil
		})
		if err == errQuotaObservationPending {
			// Never keep the runner mutex or reuse an earlier source
			// verification while waiting for the other probe to settle.
			remaining := permitLifetime - r.now().Sub(expected.issued)
			if remaining <= 0 {
				return processError("permit_required", false)
			}
			timer := time.NewTimer(remaining)
			select {
			case <-wait:
				timer.Stop()
				continue
			case <-expected.withdrawn:
				timer.Stop()
				// This channel belongs only to the retired permit. A
				// replacement requires an entirely new claim.
				return processError("permit_required", false)
			case <-timer.C:
				return processError("permit_required", false)
			case <-ctx.Done():
				timer.Stop()
				return processError("process_failed", false)
			}
		}
		if ctx.Err() != nil {
			return processError("process_failed", false)
		}
		if err == nil {
			return launch()
		}
		return err
	}
}

type runResult struct {
	capture           Capture
	err               error
	commandContextErr error // At completion, before any deferred HOME work.
}

func (r *Runner) run(ctx context.Context, directory string, args []string, stdoutLimit, stderrLimit int, onStart ...func(time.Time)) runResult {
	var started func(time.Time)
	if len(onStart) > 0 {
		started = onStart[0]
	}
	return r.runWithCompletion(ctx, directory, args, stdoutLimit, stderrLimit, nil, started, nil)
}

func (r *Runner) runWithCompletion(ctx context.Context, directory string, args []string, stdoutLimit, stderrLimit int, startGuard func(context.Context, func() error) error, onStart func(time.Time), onCollected func([]byte, bool)) (result runResult) {
	commandCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	command := exec.CommandContext(commandCtx, r.executable, args...)
	command.Dir = directory
	env, releaseHome, err := r.prepareHome(commandCtx)
	if err != nil {
		return runResult{capture: Capture{ExitCode: -1}, err: err, commandContextErr: commandCtx.Err()}
	}
	clean, removable := false, true // No child has started yet.
	defer func() { releaseHome(clean, removable) }()
	collected := false
	var collectedErr error
	defer func() {
		if collected {
			result.commandContextErr = collectedErr
		} else {
			result.commandContextErr = commandCtx.Err()
		}
	}()
	command.Env = env
	command.WaitDelay = time.Second
	cleanup, err := configureOwnedProcess(command)
	if err != nil {
		return runResult{capture: Capture{ExitCode: -1}, err: err}
	}
	out := &limitedBuffer{limit: stdoutLimit, cancel: cancel}
	stderr := &limitedBuffer{limit: stderrLimit, cancel: cancel}
	// Use explicit pipes so an exit status cannot hide failure to collect
	// both streams to EOF. os/exec otherwise preserves ExitError over WaitDelay.
	outRead, outWrite, pipeErr := os.Pipe()
	if pipeErr != nil {
		return runResult{capture: Capture{ExitCode: -1}, err: pipeErr}
	}
	defer outRead.Close()
	defer outWrite.Close()
	errRead, errWrite, pipeErr := os.Pipe()
	if pipeErr != nil {
		return runResult{capture: Capture{ExitCode: -1}, err: pipeErr}
	}
	defer errRead.Close()
	defer errWrite.Close()
	command.Stdout, command.Stderr = outWrite, errWrite
	launch := command.Start
	if startGuard != nil {
		launch = func() error { return startGuard(commandCtx, command.Start) }
	}
	if err := launch(); err != nil {
		return runResult{capture: Capture{Stdout: out.Bytes(), Stderr: stderr.Bytes(), ExitCode: -1}, err: err}
	}
	// Acknowledged Start transferred the writing handles to the child.
	_ = outWrite.Close()
	_ = errWrite.Close()
	drained := make(chan error, 2)
	go func() { _, err := io.Copy(out, outRead); drained <- err }()
	go func() { _, err := io.Copy(stderr, errRead); drained <- err }()
	removable = false
	waited := false
	defer func() {
		if !waited {
			// A start callback can unwind this stack before normal Wait.
			// Cancel only our child group, reap once, and retain the home
			// unless the same exit and cleanup evidence is available.
			cancel()
			_ = command.Wait()
			groupAbsent, _ := cleanup()
			removable = command.ProcessState != nil && groupAbsent
		}
	}()
	started := true
	startedAt := r.now().UTC()
	if onStart != nil {
		onStart(startedAt)
	}
	err = command.Wait()
	outputComplete := boundedOutputCollection(commandCtx, command.WaitDelay, drained, outRead, errRead)
	collectedErr = commandCtx.Err()
	collected = true
	// Observe normally collected output before process cleanup or HOME
	// writeback; only a later verified result can issue or revoke permits.
	if onCollected != nil {
		onCollected(out.Bytes(), outputComplete && err == nil && collectedErr == nil && !out.overflow && !stderr.overflow)
	}
	waited = true
	groupAbsent, cleanupErr := cleanup()
	// An internal deadline must cover group-exit proof, but never the
	// deferred HOME release that follows a completed command.
	if collectedErr == nil && errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
		collectedErr = context.DeadlineExceeded
	}
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else {
			code = -1
		}
	}
	capture := Capture{Stdout: out.Bytes(), Stderr: stderr.Bytes(), ExitCode: code, Started: started, Exited: command.ProcessState != nil && groupAbsent}
	removable = capture.Exited
	if cleanupErr != nil && !errors.Is(cleanupErr, os.ErrProcessDone) || !outputComplete || out.overflow || stderr.overflow || collectedErr != nil || errors.Is(err, exec.ErrWaitDelay) || err != nil && code < 0 {
		return runResult{capture: capture, err: errOutputOrProcess}
	}
	clean = capture.Exited && code == 0
	return runResult{capture: capture}
}

// On interruption, close only our read handles and join both copy workers
// before anyone can read their buffers. A closed reader is not EOF proof.
func boundedOutputCollection(ctx context.Context, delay time.Duration, drained <-chan error, pipes ...*os.File) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	complete := true
	for n := 0; n < len(pipes); n++ {
		select {
		case err := <-drained:
			complete = complete && err == nil
			continue
		case <-ctx.Done():
		case <-timer.C:
		}
		for _, pipe := range pipes {
			_ = pipe.Close()
		}
		for i := n; i < len(pipes); i++ {
			<-drained
		}
		return false
	}
	return complete
}

var errOutputOrProcess = errors.New("bounded child process failed")

type limitedBuffer struct {
	data     bytes.Buffer
	limit    int
	overflow bool
	cancel   context.CancelFunc
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.data.Len()
	if len(p) > remaining {
		b.overflow = true
		b.cancel()
		if remaining > 0 {
			if _, err := b.data.Write(p[:remaining]); err != nil {
				return 0, err
			}
		}
		return remaining, errOutputOrProcess
	}
	return b.data.Write(p)
}

func (b *limitedBuffer) Bytes() []byte { return b.data.Bytes() }

func keyFor(w reviewworkspace.Workspace) workspaceKey {
	return workspaceKey{w.Directory, w.ComparisonRef, w.CandidateSHA, w.BaseSHA, w.MergeBaseSHA, w.PatchSHA256, w.RepositoryCanonical}
}

func validSelector(s string) bool {
	return s != "" && len(s) <= 100 && utf8.ValidString(s) && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\r\n\x00")
}
func validRepository(s string) bool {
	if !validSelector(s) {
		return false
	}
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || len(part) > 100 || part == "." || part == ".." || strings.ContainsAny(part, "\\:%?#") {
			return false
		}
		for _, ch := range part {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_' || ch == '.') {
				return false
			}
		}
	}
	return true
}

var errUsageLookupFailed = errors.New("provider reported an unavailable usage lookup")

var errUsageBillingActive = errors.New("verified usage report has active billing")

func parseUsage(data []byte, expectedRepository, expectedOrganization string) (Usage, error) {
	var zero Usage
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || len(trimmed) > maxUsageOutput || strictjson.Validate(trimmed) != nil {
		return zero, processError("usage_unavailable", false)
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(trimmed, &root) != nil || root == nil || hasAliases(root, "type", "phase", "status", "organization", "includedReviews", "billingPeriod") {
		return zero, processError("usage_unavailable", false)
	}
	var event struct {
		Type         string `json:"type"`
		Phase        string `json:"phase"`
		Status       string `json:"status"`
		Organization string `json:"organization"`
	}
	// The provider can mark the whole report partial when its separate credits
	// lookup is unavailable. Dispatch only uses the two independently validated
	// sections below: inactive billing and included quota for this repository.
	if json.Unmarshal(trimmed, &event) != nil || event.Type != "status" || event.Phase != "usage" || event.Organization != expectedOrganization {
		return zero, processError("usage_unavailable", false)
	}
	var billing map[string]json.RawMessage
	if json.Unmarshal(root["billingPeriod"], &billing) != nil || billing == nil || hasAliases(billing, "state", "reason", "usageBillingStatus") {
		return zero, processError("usage_unavailable", false)
	}
	// The envelope already matches the configured owner. Legacy reports
	// omit scope; if supplied, the supported user scope must corroborate
	// that owner rather than refer to another account. Apply the same rule
	// to complete and partial reports, before considering even a lookup retry.
	if hasAliases(billing, "scope") {
		return zero, processError("usage_unavailable", false)
	}
	if _, scoped := billing["scope"]; scoped {
		var scope, user string
		if decodeExact(billing, "scope", &scope) != nil || scope != "user" ||
			hasAliases(billing, "user") || decodeExact(billing, "user", &user) != nil || user != expectedOrganization {
			return zero, processError("usage_unavailable", false)
		}
	}
	if event.Status == "unavailable" || event.Status == "partial" {
		var quota map[string]json.RawMessage
		quotaDecoded := json.Unmarshal(root["includedReviews"], &quota) == nil
		if hasAliases(quota, "repository") {
			return zero, processError("usage_unavailable", false)
		}
		if _, supplied := quota["repository"]; supplied {
			var repository string
			if decodeExact(quota, "repository", &repository) != nil || repository != expectedRepository {
				return zero, processError("usage_unavailable", false)
			}
		}
		// An explicit billing lookup failure can be reported without quota facts.
		// Neither failure is allowance; it can only trigger the bounded recheck.
		if usageLookupFailed(billing) || quotaDecoded && usageLookupFailed(quota) {
			return zero, errUsageLookupFailed
		}
	}
	if event.Status != "complete" && event.Status != "partial" {
		return zero, processError("usage_unavailable", false)
	}
	var billingState, billingStatus string
	if decodeExact(billing, "state", &billingState) != nil || decodeExact(billing, "usageBillingStatus", &billingStatus) != nil || billingState != "available" || (billingStatus != "inactive" && billingStatus != "active") {
		return zero, processError("usage_unavailable", false)
	}
	var raw json.RawMessage
	if raw = root["includedReviews"]; len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return zero, processError("usage_unavailable", false)
	}
	var included map[string]json.RawMessage
	if json.Unmarshal(raw, &included) != nil || included == nil || hasAliases(included, "state", "repository", "remaining", "limit", "fullCapacityInMs", "rollingWindowMs") {
		return zero, processError("usage_unavailable", false)
	}
	var state, repo string
	var u Usage
	if decodeExact(included, "state", &state) != nil || decodeExact(included, "repository", &repo) != nil || decodeExact(included, "remaining", &u.Remaining) != nil || decodeExact(included, "limit", &u.Limit) != nil || decodeExact(included, "fullCapacityInMs", &u.FullCapacityInMS) != nil || decodeExact(included, "rollingWindowMs", &u.RollingWindowMS) != nil || state != "available" || repo != expectedRepository || u.Remaining < 0 || u.Limit < 1 || u.Limit > 10000 || u.Remaining > u.Limit || u.FullCapacityInMS < 0 || u.FullCapacityInMS > 86400000 || u.RollingWindowMS < 1 || u.RollingWindowMS > 86400000 {
		return zero, processError("usage_unavailable", false)
	}
	if billingStatus == "active" {
		// This is a refusal, never usable allowance. Only the fully validated
		// repository and organization witness can fence older permits.
		return zero, errors.Join(processError("usage_unavailable", false), errUsageBillingActive)
	}
	return u, nil
}

func usageLookupFailed(fields map[string]json.RawMessage) bool {
	var state, reason string
	return !hasAliases(fields, "state", "reason") &&
		decodeExact(fields, "state", &state) == nil && state == "unavailable" &&
		decodeExact(fields, "reason", &reason) == nil && reason == "lookup_failed"
}

func hasAliases(fields map[string]json.RawMessage, names ...string) bool {
	for key := range fields {
		for _, name := range names {
			if strings.EqualFold(key, name) && key != name {
				return true
			}
		}
	}
	return false
}
func decodeExact(fields map[string]json.RawMessage, key string, dst any) error {
	raw, ok := fields[key]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return fmt.Errorf("missing")
	}
	return json.Unmarshal(raw, dst)
}
