package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

// ReviewDeferredOptions selects one page of deferred findings.
type ReviewDeferredOptions struct {
	PullNumber int64  `json:"pull_number,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
}

// ReviewDeferredFinding is one current finding decided as valid but not worth
// fixing now. RouteID is set when the receiving PR deferred a routed finding.
type ReviewDeferredFinding struct {
	PullNumber       int64  `json:"pull_number"`
	RunID            string `json:"run_id"`
	SourceRunID      string `json:"source_run_id"`
	Source           string `json:"source"`
	Channel          string `json:"channel"`
	Finding          int64  `json:"finding"`
	SourceFindingID  string `json:"source_finding_id"`
	Title            string `json:"title"`
	Severity         string `json:"severity"`
	Reason           string `json:"reason"`
	Actor            string `json:"actor"`
	DecidedAt        string `json:"decided_at"`
	RouteID          string `json:"route_id,omitempty"`
	TargetPullNumber int64  `json:"target_pull_number,omitempty"`
}

type ReviewDeferredFindings struct {
	ProjectID  string                  `json:"project_id"`
	PullNumber int64                   `json:"pull_number,omitempty"`
	Total      int64                   `json:"total"`
	Items      []ReviewDeferredFinding `json:"items"`
	Cursor     string                  `json:"cursor,omitempty"`
	HasMore    bool                    `json:"has_more"`
}

func ValidateReviewDeferredOptions(o ReviewDeferredOptions) error {
	if o.PullNumber != 0 && !validPullNumber(o.PullNumber) || o.Limit < 0 || o.Limit > 100 || len(o.Cursor) > 4096 {
		return validation()
	}
	return nil
}

// ReviewDeferred lists current deferred findings, newest decision first. It is
// a provider-free read and changes nothing.
func (c *Client) ReviewDeferred(ctx context.Context, options ReviewDeferredOptions) (ReviewDeferredFindings, error) {
	if ValidateReviewDeferredOptions(options) != nil {
		return ReviewDeferredFindings{}, validation()
	}
	query := url.Values{}
	if options.PullNumber != 0 {
		query.Set("pull_number", strconv.FormatInt(options.PullNumber, 10))
	}
	if options.Limit != 0 {
		query.Set("limit", strconv.Itoa(options.Limit))
	}
	if options.Cursor != "" {
		query.Set("cursor", options.Cursor)
	}
	var result ReviewDeferredFindings
	if err := c.requestBounded(ctx, http.MethodGet, c.projectPath("reviews", "deferred"), query, true, "", nil, http.StatusOK, false, &result, 4<<20, decodeReviewResponse); err != nil {
		return ReviewDeferredFindings{}, err
	}
	if result.ProjectID != c.identity.ProjectID || result.Items == nil || result.Total < int64(len(result.Items)) || len(result.Items) > 100 || result.HasMore != (result.Cursor != "") {
		return ReviewDeferredFindings{}, invalidResponse()
	}
	return result, nil
}
