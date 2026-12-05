package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

const CIWatchMaxTargets = 20
const CIWatchDefaultSeconds = 300

type CIWatchTarget struct {
	PullNumber          int64   `json:"pull_number"`
	HeadSHA             string  `json:"head_sha,omitempty"`
	BaseSHA             string  `json:"base_sha,omitempty"`
	AfterObservationKey string  `json:"after_observation_key,omitempty"`
	FailureWorkflowIDs  []int64 `json:"failure_workflow_ids,omitempty"`
}

type CIWorkflowFailure struct {
	Basis      string `json:"basis,omitempty"`
	WorkflowID int64  `json:"workflow_id"`
	RunID      int64  `json:"run_id"`
	RunAttempt int64  `json:"run_attempt"`
	JobID      int64  `json:"job_id"`
	CheckRunID int64  `json:"check_run_id"`
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

type CIWatchFailedJob struct {
	WorkflowID     int64    `json:"workflow_id"`
	RunID          int64    `json:"run_id"`
	RunAttempt     int64    `json:"run_attempt"`
	JobID          int64    `json:"job_id"`
	CheckRunID     int64    `json:"check_run_id"`
	GateCheckRunID int64    `json:"gate_check_run_id"`
	Tests          []string `json:"tests,omitempty"`
	// Name and URL are present only on WatchCIWithFailedJobs reads.
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
}

type CIWatchTargetResult struct {
	FailedJobTests         []CIWatchFailedJob      `json:"failed_job_tests,omitempty"`
	FailureDetailState     string                  `json:"failure_detail_state,omitempty"`
	WorkflowAttentionBasis string                  `json:"workflow_attention_basis,omitempty"`
	MergeBaseMismatch      *CIMergeBaseMismatch    `json:"merge_base_mismatch,omitempty"`
	PullNumber             int64                   `json:"pull_number"`
	HeadSHA                string                  `json:"head_sha"`
	BaseSHA                string                  `json:"base_sha,omitempty"`
	State                  string                  `json:"state"`
	Reason                 string                  `json:"reason"`
	BaseRef                string                  `json:"base_ref,omitempty"`
	GateRef                string                  `json:"gate_ref,omitempty"`
	ObservedHeadSHA        string                  `json:"observed_head_sha,omitempty"`
	ObservedBaseSHA        string                  `json:"observed_base_sha,omitempty"`
	ObservedAt             string                  `json:"observed_at,omitempty"`
	CICommitSHA            string                  `json:"ci_commit_sha,omitempty"`
	Selection              string                  `json:"selection,omitempty"`
	Required               int64                   `json:"required"`
	Satisfied              int64                   `json:"satisfied"`
	Failed                 int64                   `json:"failed"`
	Pending                int64                   `json:"pending"`
	Unproven               int64                   `json:"unproven"`
	Checks                 []ReviewCIContext       `json:"checks"`
	ObservationKey         string                  `json:"observation_key,omitempty"`
	WaitingForChange       bool                    `json:"waiting_for_change,omitempty"`
	WorkflowFailures       []CIWorkflowFailure     `json:"workflow_failures,omitempty"`
	WorkflowObservations   []CIWorkflowObservation `json:"workflow_observations,omitempty"`
	IncomingRoutesPending  int64                   `json:"incoming_routes_pending,omitempty"`
	OwnPendingFixes        int64                   `json:"own_pending_fixes,omitempty"`
	OwnPendingFixItems     []OwnFindingRef         `json:"own_pending_fix_items,omitempty"`
	OwnUndecidedFindings   int64                   `json:"own_undecided_findings,omitempty"`
	OwnUndecidedItems      []OwnFindingRef         `json:"own_undecided_finding_items,omitempty"`
}

type CIWatchResult struct {
	ProjectID string                `json:"project_id"`
	State     string                `json:"state"`
	TimedOut  bool                  `json:"timed_out"`
	Targets   []CIWatchTargetResult `json:"targets"`
}

func ValidateCIWatchTargets(targets []CIWatchTarget) error {
	return validateCIWatchTargets(targets, false)
}

// ValidateCIWatchCLITargets additionally accepts headless PR targets.
func ValidateCIWatchCLITargets(targets []CIWatchTarget) error {
	return validateCIWatchTargets(targets, true)
}

func validateCIWatchTargets(targets []CIWatchTarget, allowResolve bool) error {
	if len(targets) < 1 || len(targets) > CIWatchMaxTargets {
		return validation()
	}
	seen := map[int64]bool{}
	for _, target := range targets {
		if !validPullNumber(target.PullNumber) || seen[target.PullNumber] || target.HeadSHA == "" && (!allowResolve || target.BaseSHA != "" || target.AfterObservationKey != "") || target.HeadSHA != "" && !controlHex(target.HeadSHA, 40) || target.BaseSHA != "" && !controlHex(target.BaseSHA, 40) || target.AfterObservationKey != "" && (target.BaseSHA == "" || !controlHex(target.AfterObservationKey, 64)) {
			return validation()
		}
		seen[target.PullNumber] = true
		if target.FailureWorkflowIDs != nil && len(target.FailureWorkflowIDs) == 0 || len(target.FailureWorkflowIDs) > 16 {
			return validation()
		}
		workflows := map[int64]bool{}
		for _, id := range target.FailureWorkflowIDs {
			if id <= 0 || workflows[id] {
				return validation()
			}
			workflows[id] = true
		}
	}
	return nil
}

// WatchCI collects fresh CI facts for exact commit pins. This POST is a read:
// it has no idempotency key, enrollment, mutation retry or unknown-write result.
func (c *Client) WatchCI(ctx context.Context, targets []CIWatchTarget, seconds int) (CIWatchResult, error) {
	return c.watchCI(ctx, targets, seconds, false, false, false)
}

// WatchCIWithFailedJobs is the agent read: a failed target names up to three
// failed Actions jobs with GitHub links, and a single-target wait also asks
// for bounded failed test names. Optional details never change the verdict.
func (c *Client) WatchCIWithFailedJobs(ctx context.Context, targets []CIWatchTarget, seconds int) (CIWatchResult, error) {
	return c.watchCI(ctx, targets, seconds, false, len(targets) == 1, true)
}

// WatchCIWithFailedTests opts a single-target agent CLI call into bounded diagnostics.
func (c *Client) WatchCIWithFailedTests(ctx context.Context, targets []CIWatchTarget, seconds int) (CIWatchResult, error) {
	return c.watchCI(ctx, targets, seconds, true, len(targets) == 1, true)
}

func (c *Client) watchCI(ctx context.Context, targets []CIWatchTarget, seconds int, allowResolve, failedTests, failedJobs bool) (CIWatchResult, error) {
	if validateCIWatchTargets(targets, allowResolve) != nil || ValidateReviewOperationWait(seconds) != nil {
		return CIWatchResult{}, validation()
	}
	targets = append([]CIWatchTarget(nil), targets...)
	for i := range targets {
		targets[i].FailureWorkflowIDs = append([]int64(nil), targets[i].FailureWorkflowIDs...)
	}
	type wireTarget struct {
		CIWatchTarget
		ResolveHead bool `json:"resolve_head,omitempty"`
	}
	var wire []wireTarget
	for _, target := range targets {
		wire = append(wire, wireTarget{target, target.HeadSHA == ""})
	}
	body, err := json.Marshal(struct {
		Targets []wireTarget `json:"targets"`
	}{wire})
	if err != nil {
		return CIWatchResult{}, validation()
	}
	requested := seconds
	// Client setup shares the caller deadline. The requested wait is an upper
	// bound; reserve the existing response margin before starting this read.
	if deadline, ok := ctx.Deadline(); ok && seconds > 0 {
		available := max(0, time.Until(deadline)-5*time.Second) / time.Second
		seconds = min(seconds, int(available))
	}
	workflowDetails, explicitBases := false, true
	for _, target := range targets {
		workflowDetails = workflowDetails || len(target.FailureWorkflowIDs) > 0
		explicitBases = explicitBases && target.BaseSHA != ""
	}
	var value CIWatchResult
	var status int
	read := func(ctx context.Context, remaining int) error {
		value = CIWatchResult{}
		return c.requestBoundedOptions(ctx, http.MethodPost, c.projectPath("reviews", "ci", "watch"), nil, true, "", body, http.StatusOK, false, &value, 512<<10, decodeReviewResponse, &sourceWaitOptions{seconds: remaining, status: &status, ciWatchChange: true, ciFailedTests: failedTests, ciFailedJobs: failedJobs, ciWorkflowDetails: workflowDetails, incomingRoutes: true, ownPendingFixes: true})
	}
	if explicitBases {
		err = resumeTracedResultWait(ctx, requested, seconds, read)
	} else {
		// An implicit base belongs to the server subscription. Reconnecting
		// cannot recover that pin and must not silently select a newer base.
		started, trace := time.Now(), &resultWaitTransportTrace{}
		err = read(trace.context(ctx), seconds)
		err = resultWaitTransportError(err, trace, started, requested, seconds, 1)
	}
	if err != nil {
		err = ciWatchReadError(err)
		if !explicitBases {
			var failure *Error
			if errors.As(err, &failure) && (resultWaitReconnectFailure(err) || failure.Status == 0 && oneReviewOf(failure.Code, "canceled", "deadline_exceeded")) {
				copy := *failure
				copy.Action = "This watch did not reconnect because at least one base was implicit. Interrupted waiting does not mean CI failed. Verify the original comparison and supply explicit base pins before starting another bounded CI wait."
				err = &copy
			}
		}
		return CIWatchResult{}, reviewWaitTargetError(err, "", targets)
	}
	if value.ProjectID != c.identity.ProjectID || !validCIWatchResult(value, targets) {
		return CIWatchResult{}, invalidResponse()
	}
	for i := range value.Targets {
		item := &value.Targets[i]
		// Optional details are never allowed to invalidate a CI verdict.
		if !failedTests && !failedJobs || !validCIWatchFailedTests(*item, failedJobs) {
			item.FailedJobTests = nil
			item.FailureDetailState = ""
		}
		if (failedTests || failedJobs) && item.State == "failed" && !item.WaitingForChange && item.FailureDetailState == "" {
			item.FailureDetailState = "unavailable"
		}
	}
	return value, nil
}

var ciFailureName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.$]{0,161}$`)

func validCIWatchFailedTests(item CIWatchTargetResult, jobDetails bool) bool {
	if item.State != "failed" || item.WaitingForChange || len(item.FailedJobTests) > 3 || !oneReviewOf(item.FailureDetailState, "available", "unavailable") {
		return false
	}
	available := false
	seen := map[int64]bool{}
	for _, row := range item.FailedJobTests {
		if row.WorkflowID <= 0 || row.RunID <= 0 || row.RunAttempt <= 0 || row.JobID <= 0 || row.CheckRunID <= 0 || row.GateCheckRunID <= 0 || seen[row.CheckRunID] || len(row.Tests) > 8 {
			return false
		}
		if !jobDetails && (row.Name != "" || row.URL != "") || row.Name != "" && !cleanText(row.Name, 800) || row.URL != "" && !validCIFailedJobURL(row.URL, row.RunID, row.JobID) {
			return false
		}
		seen[row.CheckRunID] = true
		matched := false
		for _, check := range item.Checks {
			if check.State == "failed" && check.CheckRun != nil && check.CheckRun.ID == row.GateCheckRunID && check.CheckRun.Status == "completed" && check.CheckRun.Conclusion == "failure" {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
		for _, name := range row.Tests {
			if !ciFailureName.MatchString(name) {
				return false
			}
			available = true
		}
	}
	return available == (item.FailureDetailState == "available")
}

// Keep CI wait validation and interruption guidance local to this read.
// Refusals retain their original code, message, request ID and status.
func ciWatchReadError(err error) error {
	var failure *Error
	if !errors.As(err, &failure) {
		return err
	}
	if failure.Status == http.StatusConflict && failure.Code == "ci_watch_workflow_failures_unsupported" {
		result := *failure
		result.Action = "Verify matching client and server workflow-attention capabilities, or explicitly omit workflow selections for an ordinary required-CI wait, retaining the original PR/head/base pins. No automatic retry or fallback was attempted."
		return &result
	}
	if failure.Status == http.StatusServiceUnavailable && failure.Code == "ci_watch_workflow_capacity" {
		result := *failure
		result.Action = "Reduce the workflow selections or wait for existing shared PR subscriptions to finish before another bounded CI wait, retaining the original PR/head/base pins. No automatic retry or review or CI rerun was requested."
		return &result
	}
	if failure.Status == http.StatusServiceUnavailable && failure.Code == "ci_watch_response_limit" {
		result := *failure
		result.Action = "Watch fewer targets per call, retaining the original PR/head/base pins. No automatic retry or review or CI rerun was requested."
		return &result
	}
	if failure.Status == http.StatusBadRequest && failure.Code == "validation_failed" {
		result := *failure
		result.Action = "Check the CI wait target fields and original PR/head/base pins, including any observation key or workflow selection. Also verify matching client and server CI watch capabilities; an older server can refuse a newer baseline. No automatic retry or fallback was attempted."
		return &result
	}
	if resultWaitShutdown(err) {
		result := *failure
		result.Action = "When the controller is available, start another bounded CI wait with the original PR/head/base pins. No durable operation exists for this watch, and interrupted waiting does not establish CI failure or a changed comparison."
		return &result
	}
	if failure.Status != 0 || !oneReviewOf(failure.Code, "canceled", "deadline_exceeded") {
		return err
	}
	result := *failure
	result.Message = "The CI wait was interrupted because the client context was canceled; no CI result was received."
	if failure.Code == "deadline_exceeded" {
		result.Message = "The client CI wait deadline expired before a CI result was received."
	}
	result.Action = "No review or CI rerun was requested. This does not establish CI failure or a changed PR head. Start another bounded CI wait with the same PR/head/base pins only when needed; use different pins only after independently verifying the comparison."
	return &result
}

func validCIWatchResult(value CIWatchResult, targets []CIWatchTarget) bool {
	if len(value.Targets) != len(targets) {
		return false
	}
	state := "pending"
	for i, item := range value.Targets {
		pin := targets[i]
		if pin.HeadSHA == "" {
			if item.HeadSHA != "" && !controlHex(item.HeadSHA, 40) {
				return false
			}
			pin.HeadSHA = item.HeadSHA
		}
		if item.Reason == "ci_merge_base_mismatch" && (item.State != "pending" || item.Selection != "") {
			return false
		}
		if item.MergeBaseMismatch != nil && (item.Reason != "ci_merge_base_mismatch" || item.ObservedHeadSHA != pin.HeadSHA || item.ObservedBaseSHA == "" || pin.BaseSHA != "" && item.ObservedBaseSHA != pin.BaseSHA || !validCIMergeBaseMismatch(item.MergeBaseMismatch, item.ObservedHeadSHA, item.ObservedBaseSHA)) {
			return false
		}
		if item.IncomingRoutesPending < 0 || item.IncomingRoutesPending > maxIncomingRoutePending || !validOwnFindingRefs(item.OwnPendingFixes, item.OwnPendingFixItems) || !validOwnFindingRefs(item.OwnUndecidedFindings, item.OwnUndecidedItems) || !validCIWatchWorkflowFailures(item, pin) || !validCIWatchWorkflowObservations(item, pin) {
			return false
		}
		attention := item.State == "pending" && len(item.WorkflowFailures) > 0
		rearmable := item.State == "passed" || item.State == "failed" || attention
		if rearmable && pin.AfterObservationKey != "" && item.ObservationKey == "" || item.ObservationKey != "" && !controlHex(item.ObservationKey, 64) || item.WaitingForChange && (!rearmable || pin.AfterObservationKey == "" || item.ObservationKey != pin.AfterObservationKey) || rearmable && pin.AfterObservationKey != "" && item.ObservationKey == pin.AfterObservationKey && !item.WaitingForChange {
			return false
		}
		if item.PullNumber != pin.PullNumber || item.HeadSHA != pin.HeadSHA || item.BaseSHA != pin.BaseSHA || !oneReviewOf(item.State, "pending", "passed", "failed", "superseded", "unconfigured", "closed") || item.Reason != "" && !validExecutionIdentifier(item.Reason) || !controlText(item.BaseRef, 256, false) || !controlText(item.GateRef, 256, false) || item.ObservedAt != "" && !controlTime(item.ObservedAt) || item.ObservedHeadSHA != "" && !controlHex(item.ObservedHeadSHA, 40) || item.ObservedBaseSHA != "" && !controlHex(item.ObservedBaseSHA, 40) {
			return false
		}
		if item.Selection == "" && item.CICommitSHA != "" || item.Selection != "" && (!oneReviewOf(item.Selection, "head", "test_merge") || !controlHex(item.CICommitSHA, 40)) || item.Selection == "head" && item.CICommitSHA != pin.HeadSHA {
			return false
		}
		for _, count := range []int64{item.Required, item.Satisfied, item.Failed, item.Pending, item.Unproven} {
			if count < 0 || count > 128 {
				return false
			}
		}
		if item.Required != item.Satisfied+item.Failed+item.Pending+item.Unproven || !validCIContextDetails(ReviewSourceCIAssessment{Checks: &item.Checks, Required: item.Required, Satisfied: item.Satisfied, Failed: item.Failed, Pending: item.Pending, Unproven: item.Unproven}) {
			return false
		}
		if item.State == "passed" && (item.Reason != "" || item.Required == 0 || item.Satisfied != item.Required) || item.State == "unconfigured" && item.Required != 0 || item.State == "failed" && item.Failed == 0 {
			return false
		}
		if oneReviewOf(item.State, "passed", "failed", "unconfigured") && (pin.HeadSHA == "" || item.ObservedHeadSHA != pin.HeadSHA || item.ObservedBaseSHA == "" || pin.BaseSHA != "" && item.ObservedBaseSHA != pin.BaseSHA || item.BaseRef == "" || item.GateRef == "" || item.ObservedAt == "") {
			return false
		}
		if oneReviewOf(item.State, "passed", "failed") && (item.Selection == "" || item.Selection == "head" && item.CICommitSHA != pin.HeadSHA) {
			return false
		}
		if state == "pending" && !item.WaitingForChange {
			if attention {
				state = "attention"
			} else if item.State != "pending" {
				state = item.State
			}
		}
	}
	return value.State == state && value.TimedOut == (state == "pending")
}

func validCIWatchWorkflowFailures(item CIWatchTargetResult, pin CIWatchTarget) bool {
	headOnly := item.WorkflowAttentionBasis == "head_only_current_comparison_unproven"
	if item.WorkflowAttentionBasis != "" && (!headOnly || len(item.WorkflowFailures) == 0 || item.State != "pending" || item.Reason != "ci_merge_base_mismatch" || item.MergeBaseMismatch == nil || item.Selection != "" || item.CICommitSHA != "" || item.Required != 0 || item.Satisfied != 0 || item.Failed != 0 || item.Pending != 0 || item.Unproven != 0 || len(item.Checks) != 0) {
		return false
	}
	if len(item.WorkflowFailures) == 0 {
		return true
	}
	if item.State != "pending" || len(item.WorkflowFailures) > 16 || item.ObservationKey == "" || pin.HeadSHA == "" || item.ObservedHeadSHA != pin.HeadSHA || item.ObservedBaseSHA == "" || pin.BaseSHA != "" && item.ObservedBaseSHA != pin.BaseSHA || item.BaseRef == "" || item.GateRef == "" || item.ObservedAt == "" || !headOnly && item.Selection == "" || item.Selection == "head" && item.CICommitSHA != pin.HeadSHA || item.Reason == "ci_watch_refresh_pending" {
		return false
	}
	selected, workflows, jobs, checks := map[int64]bool{}, map[int64]bool{}, map[int64]bool{}, map[int64]bool{}
	for _, id := range pin.FailureWorkflowIDs {
		selected[id] = true
	}
	for _, failure := range item.WorkflowFailures {
		if failure.Basis != "" && (failure.Basis != "historical_same_head_failure_supersession_unproven" || !headOnly && (item.Selection != "head" || item.CICommitSHA != pin.HeadSHA)) {
			return false
		}
		if !selected[failure.WorkflowID] || workflows[failure.WorkflowID] || failure.RunID <= 0 || failure.RunAttempt <= 0 || failure.JobID <= 0 || jobs[failure.JobID] || failure.CheckRunID <= 0 || checks[failure.CheckRunID] || !controlText(failure.Name, 256, true) || !oneReviewOf(failure.Conclusion, "failure", "timed_out", "action_required", "startup_failure") {
			return false
		}
		workflows[failure.WorkflowID], jobs[failure.JobID], checks[failure.CheckRunID] = true, true, true
	}
	return true
}

var ciFailedJobURL = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/actions/runs/([0-9]+)/job/([0-9]+)$`)

func validCIFailedJobURL(value string, run, job int64) bool {
	m := ciFailedJobURL.FindStringSubmatch(value)
	return m != nil && m[1] == strconv.FormatInt(run, 10) && m[2] == strconv.FormatInt(job, 10)
}
