// Package reviewprovider contains bounded external adapters for native reviews.
// It has no storage, job, inbox or project-selection dependencies.
package reviewprovider

import (
	"errors"
	"net/http"
	"time"
)

var ErrCombinedPullUnsupported = errors.New("combined pull and repository observation is unsupported")

// Error carries only safe diagnostics. OutcomeUnknown distinguishes a possible
// external side effect from a rejected request; callers retain its attempt.
type Error struct {
	Code              string
	Message           string
	Status            int
	RetryAfterSeconds int64
	// RetryTiming is independent of the legacy rounded/capped scheduling hint.
	// Only proven evidence supplies a provider floor; it never authorizes retry.
	RetryTiming     RetryTimingEvidence
	OutcomeUnknown  bool
	cause           error
	transport       bool
	requestDeadline bool
	retainedLimit   bool
	retryDirected   bool
}

func (e *Error) Error() string { return e.Message }

// RetainedGitHubRateLimit describes an existing quota floor without claiming
// that a new request was sent or a new account failure occurred.
func RetainedGitHubRateLimit(message string, seconds int64, timing RetryTimingEvidence) *Error {
	return &Error{Code: "provider_rate_limited", Message: message, Status: http.StatusTooManyRequests,
		RetryAfterSeconds: seconds, RetryTiming: timing, retryDirected: true, retainedLimit: true}
}

// RetryableSourceRead identifies a transient failure of an already known
// read-only operation, without overriding a provider-directed wait.
func (e *Error) RetryableSourceRead() bool {
	return e != nil && e.Code == "provider_unavailable" && !e.OutcomeUnknown &&
		(e.cause == nil || e.requestDeadline) && !e.retryDirected && e.RetryAfterSeconds == 0 &&
		e.RetryTiming.State != "proven" && e.RetryTiming.State != "unsupported" &&
		(e.transport || e.Status == http.StatusRequestTimeout ||
			e.Status == http.StatusInternalServerError || e.Status == http.StatusBadGateway ||
			e.Status == http.StatusServiceUnavailable || e.Status == http.StatusGatewayTimeout)
}

// Unwrap retains only a safe caller-context sentinel, never a transport body or URL.
func (e *Error) Unwrap() error {
	if e == nil || e.requestDeadline {
		return nil
	}
	return e.cause
}

// IsGitHubRequestDeadline distinguishes the adapter's own request timer from
// an enclosing collector deadline and a timeout reported by the network.
func IsGitHubRequestDeadline(err error) bool {
	var failure *Error
	return errors.As(err, &failure) && failure != nil && failure.requestDeadline
}

type Author struct {
	ID    int64
	Login string
	Kind  string
}

type Repository struct {
	Public        bool // True only after an explicit public GitHub repository response.
	ID            int64
	FullName      string
	DefaultBranch string
}

type Pull struct {
	Title            string
	Number           int64
	RepositoryID     int64
	State            string
	Merged           bool
	HeadSHA          string
	HeadRef          string `json:",omitempty"`
	HeadRepositoryID int64  `json:",omitempty"`
	BaseSHA          string
	BaseRef          string
	ChangedFiles     int64
	Additions        *int64 `json:",omitempty"`
	Deletions        *int64 `json:",omitempty"`
	IsDraft          *bool  `json:",omitempty"`
	MergedAt         string `json:",omitempty"`
	// ClosedAt is set only for a PR closed without merging.
	ClosedAt         string `json:",omitempty"`
	Mergeability     string `json:",omitempty"`
	MergeStateStatus string `json:",omitempty"`
	// AutoMerge is GitHub's pending auto-merge request; nil means none.
	AutoMerge *AutoMerge `json:",omitempty"`
}

// AutoMerge is display-only: Method is merge, squash or rebase. REST reads
// carry no EnabledAt, so it is empty unless the GraphQL read supplied it.
type AutoMerge struct {
	Method    string
	EnabledBy string
	EnabledAt string `json:",omitempty"`
}

type IssueComment struct {
	ID        int64
	Body      string
	Author    Author
	CreatedAt time.Time
	UpdatedAt time.Time
}

type HostedReview struct {
	ID          int64
	Body        string
	State       string
	HeadSHA     string
	Author      Author
	SubmittedAt time.Time
}

type ReviewComment struct {
	// InReplyToID is zero for an attached root; positive values identify replies.
	InReplyToID       int64
	ID                int64
	ReviewID          int64
	Body              string
	Author            Author
	Path              string
	Line              *int64
	StartLine         *int64
	OriginalLine      *int64
	OriginalStartLine *int64
	Side              string
	StartSide         string
	HeadSHA           string
	OriginalHeadSHA   string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Page contains exactly one selected provider response, not a complete history.
// NextPage is the validated adjacent page number, or zero for a terminal page.
// Callers own cross-page identity checks, durable continuation and completeness.
type Page[T any] struct {
	Items    []T
	NextPage int64
}
