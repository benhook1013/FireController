package client

import "context"

// HostedUnreadComment is one raw CodeRabbit comment of a review FireController
// could not read. Body is the provider's verbatim text.
type HostedUnreadComment struct {
	Kind      string `json:"kind"`
	CommentID int64  `json:"comment_id"`
	ReviewID  int64  `json:"review_id,omitempty"`
	Path      string `json:"path,omitempty"`
	Line      int64  `json:"line,omitempty"`
	StartLine int64  `json:"start_line,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at,omitempty"`
	Body      string `json:"body"`
	Truncated bool   `json:"truncated,omitempty"`
}

// HostedUnreadComments is a finished Hosted review FireController could not
// read, with its raw comments for the review agent to record by hand.
type HostedUnreadComments struct {
	Status          string                `json:"status"`
	AttemptID       string                `json:"attempt_id"`
	AttemptRevision int64                 `json:"attempt_revision"`
	OperationID     string                `json:"operation_id"`
	PullNumber      int64                 `json:"pull_number"`
	Round           int64                 `json:"round"`
	HeadSHA         string                `json:"head_sha"`
	Released        bool                  `json:"released"`
	ReleaseReason   string                `json:"release_reason,omitempty"`
	Comments        []HostedUnreadComment `json:"comments"`
	CommentsOmitted int64                 `json:"comments_omitted,omitempty"`
	NextAction      string                `json:"next_action"`
}

func ValidateHostedUnreadAttempt(id string) error {
	if !validReviewOpaqueID(id, "review_attempt_") {
		return validation()
	}
	return nil
}

// HostedUnreadComments reads the raw comments of an unread Hosted review.
func (c *Client) HostedUnreadComments(ctx context.Context, attemptID string) (HostedUnreadComments, error) {
	if err := ValidateHostedUnreadAttempt(attemptID); err != nil {
		return HostedUnreadComments{}, err
	}
	var value HostedUnreadComments
	if err := c.get(ctx, c.projectPath("reviews", "attempts", attemptID, "unread-comments"), nil, true, &value); err != nil {
		return HostedUnreadComments{}, err
	}
	if value.Status != "couldnt_read" || value.AttemptID != attemptID || value.Comments == nil {
		return HostedUnreadComments{}, invalidResponse()
	}
	return value, nil
}
