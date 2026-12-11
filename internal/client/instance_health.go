package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var healthIssueID = regexp.MustCompile(`^health_issue_[0-9a-f]{32}$`)
var healthEntityID = regexp.MustCompile(`^(project|worker)_[0-9a-f]{32}$`)

// healthReference is one FireController ID naming what a controller_fault is about.
var healthReference = regexp.MustCompile(`^[a-z]+(_[a-z]+)*_[0-9a-f]{32}$`)

// HealthIssue is one instance health issue as the service reports it.
type HealthIssue struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Subject        string `json:"subject,omitempty"`
	Severity       string `json:"severity"`
	State          string `json:"state"`
	FirstSeenAt    string `json:"first_seen_at"`
	LastSeenAt     string `json:"last_seen_at"`
	Occurrences    int64  `json:"occurrences"`
	Detail         string `json:"detail"`
	ResolvedAt     string `json:"resolved_at,omitempty"`
	ResolutionNote string `json:"resolution_note,omitempty"`
	NotifiedAt     string `json:"notified_at,omitempty"`
	Reminders      int    `json:"reminders"`
	LastReminderAt string `json:"last_reminder_at,omitempty"`
	LastPushAt     string `json:"last_push_at,omitempty"`
	// Triage is a controller_fault's evidence bundle, read with HealthIssue.
	Triage *HealthTriage `json:"triage,omitempty"`
}

// HealthTriage is gathered by plain lookups when the issue is read: GitHub's
// and CodeRabbit's last answers for the PR, recent deploys, the same fault
// earlier this week, matching log lines and a rule-based likely cause.
type HealthTriage struct {
	Reference       string   `json:"reference,omitempty"`
	PullNumber      int64    `json:"pull_number,omitempty"`
	Channel         string   `json:"channel,omitempty"`
	FaultClass      string   `json:"fault_class,omitempty"`
	LikelyCause     string   `json:"likely_cause"`
	GitHubAnswers   []string `json:"github_answers"`
	ReviewAnswers   []string `json:"review_answers"`
	Deploys         []string `json:"deploys"`
	EarlierThisWeek []string `json:"earlier_this_week"`
	LogLines        []string `json:"log_lines"`
}

type HealthIssueList struct {
	Visible                 bool          `json:"visible"`
	OperationsHomeProjectID string        `json:"operations_home_project_id,omitempty"`
	OperatorsConfigured     bool          `json:"operators_configured"`
	Issues                  []HealthIssue `json:"issues"`
}

type HealthOperator struct {
	ProjectID string `json:"project_id"`
	WorkerID  string `json:"worker_id"`
}

type HealthSettings struct {
	OperationsHomeProjectID string           `json:"operations_home_project_id"`
	Operators               []HealthOperator `json:"operators"`
	PushConfigured          bool             `json:"push_configured"`
	UpdatedAt               string           `json:"updated_at,omitempty"`
}

type ReplaceHealthSettingsRequest struct {
	OperationsHomeProjectID string   `json:"operations_home_project_id"`
	Operators               []string `json:"operators"`
}

func validHealthIssue(i HealthIssue) bool {
	return healthIssueID.MatchString(i.ID) && i.Kind != "" && (i.Severity == "warning" || i.Severity == "critical") && (i.State == "open" || i.State == "resolved") && i.Occurrences >= 1
}

// HealthIssues lists open issues, or recent issues of every state with all.
func (c *Client) HealthIssues(ctx context.Context, all bool, limit int) (HealthIssueList, error) {
	if limit < 0 || limit > 100 {
		return HealthIssueList{}, validation()
	}
	q := url.Values{}
	if all {
		q.Set("state", "all")
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var result HealthIssueList
	if err := c.get(ctx, c.projectPath("health", "issues"), q, true, &result); err != nil {
		return HealthIssueList{}, err
	}
	if result.Issues == nil {
		return HealthIssueList{}, invalidResponse()
	}
	if !result.Visible {
		return HealthIssueList{}, fail("forbidden", "Instance health is visible to instance administrators and, in the operations home project, to its operator workers and project managers.", "Use an operator worker or a manager credential of the operations home project.", 403)
	}
	for _, issue := range result.Issues {
		if !validHealthIssue(issue) {
			return HealthIssueList{}, invalidResponse()
		}
	}
	return result, nil
}

func (c *Client) HealthIssue(ctx context.Context, id string) (HealthIssue, error) {
	if !healthIssueID.MatchString(id) {
		return HealthIssue{}, validation()
	}
	var result HealthIssue
	path := c.projectPath("health", "issues", id)
	err := c.get(ctx, path, url.Values{"triage": {"true"}}, true, &result)
	var failure *Error
	if errors.As(err, &failure) && failure.Status == http.StatusBadRequest && failure.Code == "validation_failed" {
		// A service that predates triage refuses the opt-in; read the original shape.
		result = HealthIssue{}
		err = c.get(ctx, path, nil, true, &result)
	}
	if err != nil {
		return HealthIssue{}, err
	}
	if result.ID != id || !validHealthIssue(result) {
		return HealthIssue{}, invalidResponse()
	}
	return result, nil
}

// ResolveHealthIssue closes one open issue with a short note.
func (c *Client) ResolveHealthIssue(ctx context.Context, key, id, note string) (HealthIssue, error) {
	if !validMutationKey(key) || !healthIssueID.MatchString(id) || strings.TrimSpace(note) == "" || strings.TrimSpace(note) != note || len(note) > 300 {
		return HealthIssue{}, mutationValidation()
	}
	var result HealthIssue
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("health", "issues", id, "resolve"), key, map[string]string{"note": note}, http.StatusOK, &result); err != nil {
		return HealthIssue{}, err
	}
	if result.ID != id || result.State != "resolved" {
		return HealthIssue{}, unknownMutation("invalid_response", "The service returned an invalid health issue receipt; its outcome is unknown.", http.StatusOK)
	}
	return result, nil
}

func (c *Client) HealthSettings(ctx context.Context) (HealthSettings, error) {
	var result HealthSettings
	if err := c.get(ctx, c.projectPath("health", "settings"), nil, true, &result); err != nil {
		return HealthSettings{}, err
	}
	if result.Operators == nil {
		return HealthSettings{}, invalidResponse()
	}
	return result, nil
}

// ReplaceHealthSettings sets the operations home project and its operator
// workers. It needs an instance administrator.
func (c *Client) ReplaceHealthSettings(ctx context.Context, key string, request ReplaceHealthSettingsRequest) (HealthSettings, error) {
	valid := validMutationKey(key) && healthEntityID.MatchString(request.OperationsHomeProjectID) && strings.HasPrefix(request.OperationsHomeProjectID, "project_") && len(request.Operators) <= 16
	for _, worker := range request.Operators {
		valid = valid && healthEntityID.MatchString(worker) && strings.HasPrefix(worker, "worker_")
	}
	if !valid {
		return HealthSettings{}, mutationValidation()
	}
	if request.Operators == nil {
		request.Operators = []string{}
	}
	var result HealthSettings
	if err := c.mutate(ctx, http.MethodPut, c.projectPath("health", "settings"), key, request, http.StatusOK, &result); err != nil {
		return HealthSettings{}, err
	}
	if result.OperationsHomeProjectID != request.OperationsHomeProjectID || len(result.Operators) != len(request.Operators) {
		return HealthSettings{}, unknownMutation("invalid_response", "The service returned invalid health settings; the outcome is unknown.", http.StatusOK)
	}
	return result, nil
}

// HealthTestPush sends one "FireController test alert" push.
func (c *Client) HealthTestPush(ctx context.Context, key string) (map[string]string, error) {
	if !validMutationKey(key) {
		return nil, mutationValidation()
	}
	var result map[string]string
	if err := c.mutate(ctx, http.MethodPost, c.projectPath("health", "test-push"), key, map[string]string{}, http.StatusOK, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// HealthReport is the result of a worker health report.
type HealthReport struct {
	Outcome string       `json:"outcome"`
	Issue   *HealthIssue `json:"issue,omitempty"`
}

// ReportHealthIssue opens or resolves a worker's wake_failed, wake_stuck or
// controller_fault issue. A repeated open only bumps the one open issue; a
// controller_fault reference (one FireController ID) makes it its own issue.
func (c *Client) ReportHealthIssue(ctx context.Context, key, worker, kind, state, detail, reference string) (HealthReport, error) {
	if worker == "" {
		worker = c.identity.WorkerID
	}
	if !validMutationKey(key) || !healthEntityID.MatchString(worker) || !strings.HasPrefix(worker, "worker_") || kind != "wake_failed" && kind != "wake_stuck" && kind != "controller_fault" || state != "open" && state != "resolved" || len(detail) > 2000 || reference != "" && (kind != "controller_fault" || !healthReference.MatchString(reference)) {
		return HealthReport{}, mutationValidation()
	}
	body := map[string]string{"state": state, "detail": detail}
	if reference != "" {
		body["reference"] = reference
	}
	var result HealthReport
	if err := c.mutate(ctx, http.MethodPut, c.projectPath("workers", worker, "health-issues", kind), key, body, http.StatusOK, &result); err != nil {
		return HealthReport{}, err
	}
	if result.Outcome != state && result.Outcome != "unchanged" || result.Issue != nil && result.Issue.Kind != kind {
		return HealthReport{}, unknownMutation("invalid_response", "The service returned an invalid health report receipt; its outcome is unknown.", http.StatusOK)
	}
	return result, nil
}
