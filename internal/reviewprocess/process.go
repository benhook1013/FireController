// Package reviewprocess runs the configured agent CLI against a verified,
// immutable workspace. It never admits work or invokes a provider itself.
package reviewprocess

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/reviewworkspace"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

// CodeRabbit's usage endpoint took 16-45 s on 8 Dec 2026 (the local CLI
// starts in 0.3 s), so a 15 s deadline held CLI lanes as allowance_timeout.
// 60 s is the largest deadline an operator may configure.
const usageTimeout = 60 * time.Second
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
	// Exited proves Wait returned and cleanup of the owned process group succeeded.
	Exited bool
}

type Runner struct {
	manager         *reviewworkspace.Manager
	executable      string
	env             []string
	mu              sync.Mutex
	permits         map[workspaceKey]*usagePermit
	usageGeneration map[workspaceKey]uint64
	nextGeneration  uint64
	usageTimeout    time.Duration
	now             func() time.Time
	home            string // configured HOME, the source of login files
	homeRoot        string // private parent of per-run homes, when isolated
	homeMu          sync.Mutex
}

type usagePermit struct {
	workspace workspaceKey
	issued    time.Time
}

type workspaceKey struct {
	directory, comparison, candidate, base, mergeBase, patch, repositoryCanonical string
}

// Option configures an operator-owned process runner.
type Option func(*Runner) error

// WithUsageTimeout selects only the allowance subprocess deadline. It neither
// extends the caller context nor grants permission to start a review.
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
	runner := &Runner{home: home, manager: manager, executable: resolved, env: env, now: time.Now, usageTimeout: usageTimeout, permits: map[workspaceKey]*usagePermit{}, usageGeneration: map[workspaceKey]uint64{}}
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
	// Permits and the latest-query fence are per workspace, so parallel
	// reviews of different attempts never invalidate each other's permit.
	key := keyFor(workspace)
	r.mu.Lock()
	for other, permit := range r.permits {
		if r.now().Sub(permit.issued) > permitLifetime {
			delete(r.permits, other)
			delete(r.usageGeneration, other)
		}
	}
	// Use a runner-wide sequence even after a workspace entry has been
	// evicted or its permit consumed. An older in-flight query must never
	// match a newly created entry for the same exact workspace.
	r.nextGeneration++
	generation := r.nextGeneration
	r.usageGeneration[key] = generation
	delete(r.permits, key)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.permits[key] == nil && r.usageGeneration[key] == generation {
			delete(r.usageGeneration, key)
		}
		r.mu.Unlock()
	}()
	if ctx == nil || ctx.Err() != nil || !validRepository(expectedRepository) || !validSelector(expectedOrganization) || workspace.RepositoryCanonical != expectedRepository {
		return Usage{}, processError("usage_unavailable", false)
	}
	if err := r.manager.Verify(ctx, workspace); err != nil {
		if ctx.Err() != nil {
			return Usage{}, processError("usage_unavailable", false)
		}
		return Usage{}, processError("source_changed", false)
	}
	commandCtx, cancel := context.WithTimeout(ctx, r.usageTimeout)
	defer cancel()
	if commandCtx.Err() != nil {
		return Usage{}, processError("usage_unavailable", false)
	}
	usage, err := r.readUsage(commandCtx, workspace, expectedRepository, expectedOrganization)
	var failure *Error
	if errors.As(err, &failure) && failure.FailureStage == FailureStageLookupFailed {
		// Both reads share the operator's original allowance-check deadline.
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
			if commandCtx.Err() == nil {
				if verifyErr := r.manager.Verify(commandCtx, workspace); verifyErr == nil {
					usage, err = r.readUsage(commandCtx, workspace, expectedRepository, expectedOrganization)
				} else if commandCtx.Err() == nil {
					return Usage{}, processError("source_changed", false)
				}
			}
		case <-commandCtx.Done():
		}
		if errors.Is(commandCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return Usage{}, &Error{Code: "usage_unavailable", FailureStage: FailureStageTimeout}
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return Usage{}, processError("usage_unavailable", false)
		}
		return Usage{}, err
	}
	if err := r.manager.Verify(ctx, workspace); err != nil {
		if ctx.Err() != nil {
			return Usage{}, processError("usage_unavailable", false)
		}
		return Usage{}, processError("source_changed", false)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if generation != r.usageGeneration[key] || ctx.Err() != nil {
		return Usage{}, processError("usage_unavailable", false)
	}
	// Negative allowance is retained by callers too, so it must share the
	// same latest-query fence as a positive one-use permit.
	if usage.Remaining == 0 {
		return usage, processError("rate_limited", false)
	}
	r.permits[key] = &usagePermit{workspace: key, issued: r.now()}
	return usage, nil
}

func (r *Runner) readUsage(ctx context.Context, workspace reviewworkspace.Workspace, repository, organization string) (Usage, error) {
	result := r.run(ctx, workspace.Directory, []string{"usage", "--agent"}, maxUsageOutput, maxErrorOutput)
	if result.err == nil && result.capture.Started && (result.capture.ExitCode == 0 || result.capture.ExitCode == 1) {
		usage, err := parseUsage(result.capture.Stdout, repository, organization)
		if errors.Is(err, errUsageLookupFailed) {
			return Usage{}, &Error{Code: "usage_unavailable", FailureStage: FailureStageLookupFailed}
		}
		if result.capture.ExitCode == 0 {
			if err != nil {
				return Usage{}, &Error{Code: "usage_unavailable", FailureStage: FailureStageResponseUnproven}
			}
			return usage, nil
		}
	}
	stage := FailureStageCommandFailed
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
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

// ReviewWithStart reports successful OS process creation before waiting. The
// callback is evidence only, not evidence that provider review work began.
func (r *Runner) ReviewWithStart(ctx context.Context, workspace reviewworkspace.Workspace, onStart func(time.Time)) (Capture, error) {
	if ctx == nil || ctx.Err() != nil {
		return Capture{}, processError("process_failed", false)
	}
	if err := r.manager.Verify(ctx, workspace); err != nil {
		if ctx.Err() != nil {
			return Capture{}, processError("process_failed", false)
		}
		return Capture{}, processError("source_changed", false)
	}
	key := keyFor(workspace)
	r.mu.Lock()
	permit := r.permits[key]
	if permit != nil {
		delete(r.permits, key)
		delete(r.usageGeneration, key)
	}
	r.mu.Unlock()
	if permit == nil || permit.workspace != key || r.now().Before(permit.issued) || r.now().Sub(permit.issued) > permitLifetime {
		return Capture{}, processError("permit_required", false)
	}
	commandCtx, cancel := context.WithTimeout(ctx, reviewTimeout)
	defer cancel()
	if commandCtx.Err() != nil {
		return Capture{}, processError("process_failed", false)
	}
	result := r.run(commandCtx, workspace.Directory, []string{"review", "--agent", "--committed", "--base", workspace.ComparisonRef}, maxReviewOutput, maxErrorOutput, onStart)
	if err := r.manager.Verify(ctx, workspace); err != nil {
		if ctx.Err() != nil {
			return result.capture, processError("process_failed", result.capture.Started)
		}
		return result.capture, processError("source_changed", result.capture.Started)
	}
	if result.err != nil {
		return result.capture, processError("process_failed", result.capture.Started)
	}
	return result.capture, nil
}

type runResult struct {
	capture Capture
	err     error
}

func (r *Runner) run(ctx context.Context, directory string, args []string, stdoutLimit, stderrLimit int, onStart ...func(time.Time)) runResult {
	commandCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	command := exec.CommandContext(commandCtx, r.executable, args...)
	command.Dir = directory
	env, releaseHome, err := r.prepareHome()
	if err != nil {
		return runResult{capture: Capture{ExitCode: -1}, err: err}
	}
	clean, removable := false, true // No child has started yet.
	defer func() { releaseHome(clean, removable) }()
	command.Env = env
	command.WaitDelay = time.Second
	cleanup, err := configureOwnedProcess(command)
	if err != nil {
		return runResult{capture: Capture{ExitCode: -1}, err: err}
	}
	out := &limitedBuffer{limit: stdoutLimit, cancel: cancel}
	stderr := &limitedBuffer{limit: stderrLimit, cancel: cancel}
	command.Stdout = out
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		return runResult{capture: Capture{Stdout: out.Bytes(), Stderr: stderr.Bytes(), ExitCode: -1}, err: err}
	}
	removable = false
	waited := false
	defer func() {
		if !waited {
			// A start callback can unwind this stack before normal Wait.
			// Cancel only our child group, reap once, and retain the home
			// unless the same exit and cleanup evidence is available.
			cancel()
			_ = command.Wait()
			cleanupErr := cleanup()
			removable = command.ProcessState != nil && (cleanupErr == nil || errors.Is(cleanupErr, os.ErrProcessDone))
		}
	}()
	started := true
	startedAt := r.now().UTC()
	if len(onStart) > 0 && onStart[0] != nil {
		onStart[0](startedAt)
	}
	err = command.Wait()
	waited = true
	cleanupErr := cleanup()
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else {
			code = -1
		}
	}
	capture := Capture{Stdout: out.Bytes(), Stderr: stderr.Bytes(), ExitCode: code, Started: started, Exited: command.ProcessState != nil && (cleanupErr == nil || errors.Is(cleanupErr, os.ErrProcessDone))}
	removable = capture.Exited
	if cleanupErr != nil && !errors.Is(cleanupErr, os.ErrProcessDone) || out.overflow || stderr.overflow || commandCtx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) || err != nil && code < 0 {
		return runResult{capture: capture, err: errOutputOrProcess}
	}
	clean = capture.Exited
	return runResult{capture: capture}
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
	if event.Status == "unavailable" || event.Status == "partial" {
		var quota map[string]json.RawMessage
		if json.Unmarshal(root["includedReviews"], &quota) == nil &&
			(usageLookupFailed(quota) || usageLookupFailed(billing)) {
			return zero, errUsageLookupFailed
		}
	}
	if event.Status != "complete" && event.Status != "partial" {
		return zero, processError("usage_unavailable", false)
	}
	var billingState, billingStatus string
	if decodeExact(billing, "state", &billingState) != nil || decodeExact(billing, "usageBillingStatus", &billingStatus) != nil || billingState != "available" || billingStatus != "inactive" {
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
