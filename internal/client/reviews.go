package client

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"

	"github.com/FireController-FireDevOps/FireController/internal/reviewsize"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

const (
	maxReviewListResponse = 1 << 20
	maxReviewRunResponse  = 4 << 20
	maxReviewPulls        = 100
	maxReviewPageItems    = 100
	maxReviewFindings     = 100
)

// ReviewRunOptions selects one bounded run-summary page from a retained snapshot.
type ReviewRunOptions struct {
	PageOptions
	Snapshot string
}

type ReviewQueue struct {
	Observer   *ReviewObserverHealth `json:"observer,omitempty"`
	ProjectID  string                `json:"project_id"`
	Configured bool                  `json:"configured"`
	Revision   int64                 `json:"revision"`
	SnapshotID string                `json:"snapshot_id"`
	Source     string                `json:"source"`
	ObservedAt string                `json:"observed_at"`
	RecordedAt string                `json:"recorded_at"`
	Items      []ReviewPullSummary   `json:"items"`
	Cursor     string                `json:"cursor,omitempty"`
	HasMore    bool                  `json:"has_more"`
}

type ReviewPull struct {
	ProjectID  string            `json:"project_id"`
	Revision   int64             `json:"revision"`
	SnapshotID string            `json:"snapshot_id"`
	Source     string            `json:"source"`
	ObservedAt string            `json:"observed_at"`
	RecordedAt string            `json:"recorded_at"`
	Pull       ReviewPullSummary `json:"pull"`
}

type ReviewRuns struct {
	ProjectID  string             `json:"project_id"`
	Revision   int64              `json:"revision"`
	SnapshotID string             `json:"snapshot_id"`
	Source     string             `json:"source"`
	ObservedAt string             `json:"observed_at"`
	RecordedAt string             `json:"recorded_at"`
	Items      []ReviewRunSummary `json:"items"`
	Cursor     string             `json:"cursor,omitempty"`
	HasMore    bool               `json:"has_more"`
}

type ReviewRunDetail struct {
	ProjectID  string           `json:"project_id"`
	Revision   int64            `json:"revision"`
	SnapshotID string           `json:"snapshot_id"`
	Source     string           `json:"source"`
	ObservedAt string           `json:"observed_at"`
	RecordedAt string           `json:"recorded_at"`
	PullNumber int64            `json:"pull_number"`
	Run        ReviewRunSummary `json:"run"`
	Findings   []ReviewFinding  `json:"findings"`
	Cursor     string           `json:"cursor,omitempty"`
}

type ReviewPullSummary struct {
	ParentPullNumber int64                        `json:"parent_pull_number,omitempty"`
	ReviewSize       *reviewsize.Assessment       `json:"review_size,omitempty"`
	Observation      *ReviewPullObservationHealth `json:"observation,omitempty"`
	Diff             *ReviewPullDiff              `json:"diff,omitempty"`
	IsDraft          *bool                        `json:"is_draft,omitempty"`
	MergedAt         string                       `json:"merged_at,omitempty"`
	Number           int64                        `json:"number"`
	Title            string                       `json:"title"`
	State            string                       `json:"state"`
	HeadSHA          string                       `json:"head_sha"`
	BaseRef          string                       `json:"base_ref"`
	BaseSHA          string                       `json:"base_sha"`
	CIState          string                       `json:"ci_state"`
	Mergeability     string                       `json:"mergeability"`
	Complete         bool                         `json:"complete"`
	RunCount         int64                        `json:"run_count"`
	RunCounts        ReviewChannelRunCounts       `json:"run_counts"`
	AttemptCount     int64                        `json:"attempt_count"`
	RecentRuns       []ReviewRunSummary           `json:"recent_runs"`
	LatestAttempts   []ReviewAttempt              `json:"latest_attempts"`
}

// Completed review outcomes only; RunCount retains the full history inventory.
type ReviewChannelRunCounts struct {
	Hosted   int64 `json:"hosted"`
	CLI      int64 `json:"cli"`
	Subagent int64 `json:"subagent"`
	Manual   int64 `json:"manual"`
}

func (v ReviewChannelRunCounts) valid(total int64) bool {
	if total < 0 {
		return false
	}
	for _, n := range []int64{v.Hosted, v.CLI, v.Subagent, v.Manual} {
		if n < 0 || n > total {
			return false
		}
		total -= n
	}
	return true
}

type ReviewRunSummary struct {
	Source         string   `json:"source"`
	ID             string   `json:"id"`
	PullNumber     int64    `json:"pull_number"`
	SourceRunID    string   `json:"source_run_id"`
	Channel        string   `json:"channel"`
	HeadSHA        string   `json:"head_sha"`
	Reviewer       string   `json:"reviewer"`
	Scope          string   `json:"scope"`
	Outcome        string   `json:"outcome"`
	Attributable   bool     `json:"attributable"`
	Complete       bool     `json:"complete"`
	StartedAt      string   `json:"started_at"`
	FinishedAt     string   `json:"finished_at"`
	Found          int64    `json:"found"`
	Accepted       int64    `json:"accepted"`
	Routed         int64    `json:"routed"`
	Finalized      bool     `json:"finalized"`
	Fixed          int64    `json:"fixed"`
	CoverageLimits []string `json:"coverage_limits"`
}

type ReviewAttempt struct {
	SourceAttemptID  string `json:"source_attempt_id"`
	Channel          string `json:"channel"`
	HeadSHA          string `json:"head_sha"`
	State            string `json:"state"`
	StartedAt        string `json:"started_at"`
	FinishedAt       string `json:"finished_at"`
	DurationSeconds  *int64 `json:"duration_seconds"`
	SourceRunID      string `json:"source_run_id"`
	TriggerID        string `json:"trigger_id"`
	ProviderReviewID string `json:"provider_review_id"`
	Reason           string `json:"reason,omitempty"`
}

type ReviewFinding struct {
	OperationalProof *ReviewOperationalProof `json:"operational_proof,omitempty"`
	DisplaySeverity  string                  `json:"display_severity,omitempty"`
	Route            *ReviewFindingRoute     `json:"route,omitempty"`
	SourceFindingID  string                  `json:"source_finding_id"`
	Title            string                  `json:"title"`
	Detail           string                  `json:"detail"`
	Severity         string                  `json:"severity"`
	Disposition      string                  `json:"disposition"`
	DecisionReason   string                  `json:"decision_reason"`
	Actor            string                  `json:"actor"`
	DecidedAt        string                  `json:"decided_at"`
	FixSHA           string                  `json:"fix_sha"`
	ProofNote        string                  `json:"proof_note"`
	ResolvedAt       string                  `json:"resolved_at"`
}

// ReviewQueue returns the compact, ordered review queue from one stored snapshot.
func (c *Client) ReviewQueue(ctx context.Context, options PageOptions) (ReviewQueue, error) {
	query, err := reviewPageQuery(options)
	if err != nil {
		return ReviewQueue{}, err
	}
	query.Set("include_observation", "true")
	var value ReviewQueue
	if err := c.requestBounded(ctx, http.MethodGet, c.projectPath("reviews", "queue"), query, true, "", nil, http.StatusOK, false, &value, maxReviewListResponse, decodeReviewResponse); err != nil {
		return ReviewQueue{}, err
	}
	if !validObserverHealth(value.Observer) {
		return ReviewQueue{}, invalidResponse()
	}
	if !c.validReviewMeta(value.ProjectID, value.Revision, value.SnapshotID, value.Source, value.ObservedAt, value.RecordedAt, value.Configured) {
		if value.ProjectID != c.identity.ProjectID || value.Configured || value.Revision != 0 || value.SnapshotID != "" || value.Source != "" || value.ObservedAt != "" || value.RecordedAt != "" {
			return ReviewQueue{}, invalidResponse()
		}
		if value.Items == nil || len(value.Items) != 0 || value.Cursor != "" || value.HasMore {
			return ReviewQueue{}, invalidResponse()
		}
		return value, nil
	}
	if !validReviewPage(value.Items, value.Cursor, value.HasMore, options) || len(value.Items) > maxReviewPulls {
		return ReviewQueue{}, invalidResponse()
	}
	seenPulls := make(map[int64]struct{}, len(value.Items))
	for _, item := range value.Items {
		if !c.validReviewPull(item) {
			return ReviewQueue{}, invalidResponse()
		}
		if _, exists := seenPulls[item.Number]; exists {
			return ReviewQueue{}, invalidResponse()
		}
		seenPulls[item.Number] = struct{}{}
	}
	return value, nil
}

// ReviewPull returns one compact PR summary, without loading its attempt archive.
func (c *Client) ReviewPull(ctx context.Context, number int64, snapshot string) (ReviewPull, error) {
	if !validPullNumber(number) || snapshot != "" && !validReviewSnapshot(snapshot) {
		return ReviewPull{}, validation()
	}
	query := make(url.Values)
	if snapshot != "" {
		query.Set("snapshot", snapshot)
	}
	var value ReviewPull
	if err := c.requestBounded(ctx, http.MethodGet, c.projectPath("reviews", "pulls", strconv.FormatInt(number, 10)), query, true, "", nil, http.StatusOK, false, &value, maxReviewListResponse, decodeReviewResponse); err != nil {
		return ReviewPull{}, err
	}
	if !c.validReviewMeta(value.ProjectID, value.Revision, value.SnapshotID, value.Source, value.ObservedAt, value.RecordedAt, true) || snapshot != "" && value.SnapshotID != snapshot || value.Pull.Number != number || !c.validReviewPull(value.Pull) {
		return ReviewPull{}, invalidResponse()
	}
	return value, nil
}

// ReviewRuns returns one newest-first bounded page of run summaries.
func (c *Client) ReviewRuns(ctx context.Context, number int64, options ReviewRunOptions) (ReviewRuns, error) {
	query, err := reviewPageQuery(options.PageOptions)
	if err != nil || !validPullNumber(number) || options.Snapshot != "" && !validReviewSnapshot(options.Snapshot) {
		return ReviewRuns{}, validation()
	}
	if options.Snapshot != "" {
		query.Set("snapshot", options.Snapshot)
	}
	var value ReviewRuns
	if err := c.requestBounded(ctx, http.MethodGet, c.projectPath("reviews", "pulls", strconv.FormatInt(number, 10), "runs"), query, true, "", nil, http.StatusOK, false, &value, maxReviewListResponse, decodeReviewResponse); err != nil {
		return ReviewRuns{}, err
	}
	if !c.validReviewMeta(value.ProjectID, value.Revision, value.SnapshotID, value.Source, value.ObservedAt, value.RecordedAt, true) || options.Snapshot != "" && value.SnapshotID != options.Snapshot || !validReviewPage(value.Items, value.Cursor, value.HasMore, options.PageOptions) || len(value.Items) > maxReviewPageItems {
		return ReviewRuns{}, invalidResponse()
	}
	seen := make(map[string]struct{}, len(value.Items))
	seenSource := make(map[[2]string]struct{}, len(value.Items))
	for _, item := range value.Items {
		if !validReviewRunSummary(item) || item.PullNumber != number {
			return ReviewRuns{}, invalidResponse()
		}
		if _, exists := seen[item.ID]; exists {
			return ReviewRuns{}, invalidResponse()
		}
		seen[item.ID] = struct{}{}
		if _, exists := seenSource[[2]string{item.Source, item.SourceRunID}]; exists {
			return ReviewRuns{}, invalidResponse()
		}
		seenSource[[2]string{item.Source, item.SourceRunID}] = struct{}{}
	}
	return value, nil
}

// ReviewRun assembles the pinned pages of one retained run, including every finding.
func (c *Client) ReviewRun(ctx context.Context, id, snapshot string) (ReviewRunDetail, error) {
	if !validReviewRunID(id) || snapshot != "" && !validReviewSnapshot(snapshot) {
		return ReviewRunDetail{}, validation()
	}
	path := c.projectPath("reviews", "runs", id)
	query := url.Values{"page": {"true"}}
	if snapshot != "" {
		query.Set("snapshot", snapshot)
	}
	var result ReviewRunDetail
	seen := make(map[string]struct{})
	cursors := make(map[string]struct{})
	fixed := int64(0)
	for {
		var page ReviewRunDetail
		if err := c.requestBounded(ctx, http.MethodGet, path, query, true, "", nil, http.StatusOK, false, &page, maxReviewRunResponse, decodeReviewResponse); err != nil {
			return ReviewRunDetail{}, err
		}
		if !c.validReviewMeta(page.ProjectID, page.Revision, page.SnapshotID, page.Source, page.ObservedAt, page.RecordedAt, true) ||
			snapshot != "" && page.SnapshotID != snapshot || !validPullNumber(page.PullNumber) ||
			!validReviewRunSummary(page.Run) || page.Run.PullNumber != page.PullNumber || page.Run.ID != id || page.Findings == nil ||
			len(seen)+len(page.Findings) > maxReviewFindings || int64(len(seen)+len(page.Findings)) > page.Run.Found {
			return ReviewRunDetail{}, invalidResponse()
		}
		if result.SnapshotID == "" {
			result = page
			result.Findings = []ReviewFinding{}
			result.Cursor = ""
		} else if page.Revision != result.Revision || page.Source != result.Source ||
			page.ObservedAt != result.ObservedAt || page.RecordedAt != result.RecordedAt ||
			!reflect.DeepEqual(page.Run, result.Run) || len(page.Findings) == 0 {
			return ReviewRunDetail{}, invalidResponse()
		}
		for _, finding := range page.Findings {
			if !validReviewFinding(finding) || page.Run.Source == "native-executor" && ((finding.Disposition == "routed") != (finding.Route != nil) || finding.Route != nil && (finding.Route.State != "active" || finding.Route.TargetPullNumber == page.PullNumber)) {
				return ReviewRunDetail{}, invalidResponse()
			}
			if _, exists := seen[finding.SourceFindingID]; exists {
				return ReviewRunDetail{}, invalidResponse()
			}
			seen[finding.SourceFindingID] = struct{}{}
			if finding.FixSHA != "" || finding.OperationalProof != nil {
				fixed++
			}
		}
		result.Findings = append(result.Findings, page.Findings...)
		if page.Cursor == "" {
			break
		}
		if _, exists := cursors[page.Cursor]; exists || !validReviewCursor(page.Cursor) || len(page.Findings) == 0 ||
			len(seen) == maxReviewFindings || int64(len(seen)) == page.Run.Found {
			return ReviewRunDetail{}, invalidResponse()
		}
		cursors[page.Cursor] = struct{}{}
		snapshot = result.SnapshotID
		query.Set("snapshot", snapshot)
		query.Set("cursor", page.Cursor)
	}
	if result.Run.Complete && int64(len(result.Findings)) != result.Run.Found || fixed != result.Run.Fixed {
		return ReviewRunDetail{}, invalidResponse()
	}
	return result, nil
}

func (c *Client) validReviewMeta(project string, revision int64, snapshot, source, observed, recorded string, configured bool) bool {
	return configured && project == c.identity.ProjectID && revision > 0 && validReviewSnapshot(snapshot) && cleanReviewText(source, 128, true) && validTimestamp(observed) && validTimestamp(recorded)
}

func (c *Client) validReviewPull(value ReviewPullSummary) bool {
	if value.ParentPullNumber != 0 && (!validPullNumber(value.ParentPullNumber) || value.ParentPullNumber == value.Number) {
		return false
	}
	if value.ReviewSize != nil && !reviewsize.Valid(*value.ReviewSize, value.Number) {
		return false
	}
	if !validPullObservationHealth(value.Observation) {
		return false
	}
	if !validPullNumber(value.Number) || !cleanReviewText(value.Title, 500, true) || !oneReviewOf(value.State, "open", "merged", "closed", "unknown") ||
		!validReviewSHA(value.HeadSHA) || !cleanReviewText(value.BaseRef, 256, false) || !validReviewSHA(value.BaseSHA) ||
		!oneReviewOf(value.CIState, "unknown", "pending", "success", "failure", "not_required") || !oneReviewOf(value.Mergeability, "unknown", "mergeable", "conflicting") ||
		!validReviewPullMetadata(value) || value.RunCount < 0 || !value.RunCounts.valid(value.RunCount) || value.AttemptCount < 0 ||
		value.RecentRuns == nil || len(value.RecentRuns) > 3 || int64(len(value.RecentRuns)) > value.RunCount || value.RunCount > 0 && len(value.RecentRuns) == 0 ||
		value.LatestAttempts == nil || len(value.LatestAttempts) > 4 || int64(len(value.LatestAttempts)) > value.AttemptCount || value.AttemptCount > 0 && len(value.LatestAttempts) == 0 {
		return false
	}
	seenRuns := make(map[string]struct{}, len(value.RecentRuns))
	seenSourceRuns := make(map[[2]string]struct{}, len(value.RecentRuns))
	for _, run := range value.RecentRuns {
		if !validReviewRunSummary(run) || run.PullNumber != value.Number {
			return false
		}
		if _, exists := seenRuns[run.ID]; exists {
			return false
		}
		seenRuns[run.ID] = struct{}{}
		if _, exists := seenSourceRuns[[2]string{run.Source, run.SourceRunID}]; exists {
			return false
		}
		seenSourceRuns[[2]string{run.Source, run.SourceRunID}] = struct{}{}
	}
	seenChannels := make(map[string]struct{}, len(value.LatestAttempts))
	for _, attempt := range value.LatestAttempts {
		if !validReviewAttempt(attempt) {
			return false
		}
		if _, exists := seenChannels[attempt.Channel]; exists {
			return false
		}
		seenChannels[attempt.Channel] = struct{}{}
	}
	return true
}

func validReviewRunSummary(value ReviewRunSummary) bool {
	if !validReviewRunID(value.ID) || !validPullNumber(value.PullNumber) || !cleanReviewText(value.Source, 128, true) || !cleanReviewText(value.SourceRunID, 256, true) ||
		!oneReviewOf(value.Channel, "cli", "hosted", "manual", "subagent") || !validReviewSHA(value.HeadSHA) ||
		!cleanReviewText(value.Reviewer, 128, false) || !cleanReviewText(value.Scope, 128, true) ||
		!oneReviewOf(value.Outcome, "completed", "active", "prepared", "posting", "failed", "cancelled", "rate_limited", "uncertain", "unknown") ||
		value.Found < 0 || value.Accepted < 0 || value.Routed < 0 || value.Accepted > value.Found-value.Routed || value.Fixed < 0 || value.Fixed > value.Found ||
		value.CoverageLimits == nil || len(value.CoverageLimits) > 16 {
		return false
	}
	for _, limit := range value.CoverageLimits {
		if !cleanReviewText(limit, 1024, true) {
			return false
		}
	}
	if value.StartedAt != "" && !validTimestamp(value.StartedAt) || value.FinishedAt != "" && !validTimestamp(value.FinishedAt) {
		return false
	}
	if value.Outcome == "completed" || value.Complete {
		if value.StartedAt == "" || value.FinishedAt == "" {
			return false
		}
	}
	if value.StartedAt != "" && value.FinishedAt != "" {
		started, _ := time.Parse(time.RFC3339Nano, value.StartedAt)
		finished, _ := time.Parse(time.RFC3339Nano, value.FinishedAt)
		if finished.Before(started) {
			return false
		}
	}
	return true
}

func validReviewAttempt(value ReviewAttempt) bool {
	if !cleanReviewText(value.SourceAttemptID, 256, true) || !oneReviewOf(value.Channel, "cli", "hosted", "manual", "subagent") ||
		!validReviewSHA(value.HeadSHA) || !oneReviewOf(value.State, "prepared", "preparing", "held", "posting", "active", "completed", "failed", "cancelled", "rate_limited", "uncertain", "unknown") ||
		!cleanReviewText(value.SourceRunID, 256, false) || !cleanReviewText(value.TriggerID, 128, false) || !cleanReviewText(value.ProviderReviewID, 128, false) || !validReviewAttemptReason(value.State, value.Reason) {
		return false
	}
	if value.StartedAt != "" && !validTimestamp(value.StartedAt) || value.FinishedAt != "" && !validTimestamp(value.FinishedAt) {
		return false
	}
	if value.State == "completed" && (value.StartedAt == "" || value.FinishedAt == "") {
		return false
	}
	if value.StartedAt != "" && value.FinishedAt != "" {
		started, _ := time.Parse(time.RFC3339Nano, value.StartedAt)
		finished, _ := time.Parse(time.RFC3339Nano, value.FinishedAt)
		if finished.Before(started) {
			return false
		}
	}
	return value.DurationSeconds == nil || *value.DurationSeconds >= 0
}

func validReviewAttemptReason(state, reason string) bool {
	if reason == "" {
		return true
	}
	if len(reason) > 128 || !oneReviewOf(state, "held", "uncertain", "rate_limited", "failed") || reason[0] < 'a' || reason[0] > 'z' {
		return false
	}
	for i := 1; i < len(reason); i++ {
		if c := reason[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func validReviewFinding(value ReviewFinding) bool {
	if value.OperationalProof != nil && (value.Disposition != "accepted" || value.FixSHA != "" || value.ProofNote != "" || value.ResolvedAt != "" || !validReviewOperationalProof(value.OperationalProof)) {
		return false
	}
	if value.Route != nil && (value.Disposition != "routed" || !validFindingRoute(*value.Route)) {
		return false
	}
	if !cleanReviewText(value.SourceFindingID, 256, true) || !cleanReviewText(value.Title, reviewprovider.MaxFindingTitleBytes, true) || !cleanReviewText(value.Detail, reviewprovider.MaxFindingDetailBytes, false) ||
		!oneReviewOf(value.Severity, "info", "low", "medium", "high", "critical", "unknown") || !oneReviewOf(value.Disposition, "unadjudicated", "accepted", "routed", "rejected", "deferred") ||
		!cleanReviewText(value.DecisionReason, 2<<10, false) || !cleanReviewText(value.Actor, 128, false) || !validReviewSHA(value.FixSHA) || !cleanReviewText(value.ProofNote, 2<<10, false) {
		return false
	}
	if value.DecidedAt != "" && !validTimestamp(value.DecidedAt) || value.ResolvedAt != "" && !validTimestamp(value.ResolvedAt) {
		return false
	}
	return (value.FixSHA == "" && value.ProofNote == "" || value.Disposition == "accepted") && (value.ResolvedAt == "" || value.FixSHA != "")
}

func validReviewPage[T any](items []T, cursor string, hasMore bool, options PageOptions) bool {
	limit := options.Limit
	if limit == 0 {
		limit = 20
	}
	return items != nil && len(items) <= limit && (cursor == "" || validReviewCursor(cursor)) && (!hasMore || len(items) > 0 && cursor != "") && (hasMore || cursor == "")
}

func reviewPageQuery(options PageOptions) (url.Values, error) {
	query, err := pageQuery(options)
	if err != nil || options.Cursor != "" && !validReviewCursor(options.Cursor) {
		return nil, validation()
	}
	return query, nil
}

func validPullNumber(value int64) bool { return value > 0 && value <= 2147483647 }

func validReviewSnapshot(value string) bool { return validReviewOpaqueID(value, "review_snapshot_") }
func validReviewRunID(value string) bool    { return validReviewOpaqueID(value, "review_run_") }
func validReviewOpaqueID(value, prefix string) bool {
	if len(value) != len(prefix)+32 || !strings.HasPrefix(value, prefix) {
		return false
	}
	encoded := strings.TrimPrefix(value, prefix)
	if encoded != strings.ToLower(encoded) {
		return false
	}
	_, err := hex.DecodeString(encoded)
	return err == nil
}

func validReviewCursor(value string) bool {
	return value != "" && len(value) <= 4096 && utf8.ValidString(value) && strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) < 0
}

func validReviewSHA(value string) bool {
	if value == "" {
		return true
	}
	if len(value) != 40 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func cleanReviewText(value string, max int, required bool) bool {
	if len(value) > max || !utf8.ValidString(value) || required && strings.TrimSpace(value) == "" {
		return false
	}
	for _, r := range value {
		if r == 0x7f || r < 0x20 && r != '\t' && r != '\r' && r != '\n' {
			return false
		}
	}
	return true
}

func oneReviewOf(value string, options ...string) bool {
	for _, option := range options {
		if value == option {
			return true
		}
	}
	return false
}

func decodeReviewResponse(data []byte, dst any) error {
	if err := strictjson.Decode(data, dst); err != nil {
		return err
	}
	if !reviewShape(data, reflect.TypeOf(dst)) {
		return strictjson.ErrSyntax
	}
	return nil
}

func reviewShape(data []byte, typ reflect.Type) bool {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	switch typ.Kind() {
	case reflect.Struct:
		var fields map[string]json.RawMessage
		if json.Unmarshal(trimmed, &fields) != nil || fields == nil {
			return false
		}
		if typ == reflect.TypeOf(ReviewAllowanceObservation{}) {
			var kind string
			if json.Unmarshal(fields["kind"], &kind) != nil {
				return false
			}
			var required []string
			switch kind {
			case "cli_exhausted":
				required = []string{"kind", "observed_at", "remaining", "limit", "full_capacity_in_ms", "rolling_window_ms"}
			case "hosted_cooldown", "hosted_chat_cooldown":
				required = []string{"kind", "observed_at", "retry_not_before"}
			default:
				return false
			}
			if len(fields) != len(required) {
				return false
			}
			for _, name := range required {
				if _, ok := fields[name]; !ok {
					return false
				}
			}
		}
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			if field.PkgPath != "" {
				continue
			}
			parts := strings.Split(field.Tag.Get("json"), ",")
			name := parts[0]
			if name == "-" {
				continue
			}
			raw, present := fields[name]
			optional := name == "cursor" || len(parts) > 1 && parts[1] == "omitempty"
			if !present {
				if optional {
					continue
				}
				return false
			}
			if name == "reason" && (typ == reflect.TypeOf(ReviewAttempt{}) || typ == reflect.TypeOf(reviewAttemptWire{})) {
				var reason string
				if json.Unmarshal(raw, &reason) != nil || reason == "" || len(reason) > 128 {
					return false
				}
			}
			if typ == reflect.TypeOf(ReviewSourceReviewStateSummary{}) && name == "review_decision" && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				continue
			}
			if name == "duration_seconds" && field.Type.Kind() == reflect.Pointer && field.Type.Elem().Kind() == reflect.Int64 && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				continue
			}
			if !reviewShape(raw, field.Type) {
				return false
			}
		}
	case reflect.Slice:
		var items []json.RawMessage
		if json.Unmarshal(trimmed, &items) != nil || items == nil {
			return false
		}
		for _, item := range items {
			if !reviewShape(item, typ.Elem()) {
				return false
			}
		}
	}
	return true
}
