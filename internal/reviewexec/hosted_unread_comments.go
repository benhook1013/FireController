package reviewexec

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// HostedUnreadComment is one raw provider comment of a finished Hosted review
// the parser could not read. Body is verbatim provider text, never parsed.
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

// HostedUnreadComments shows a finished Hosted review that FireController
// could not read, with the provider's raw comments, so the review agent can
// record its findings by hand. It is a read projection: no provider work.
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

// HostedUnreadReader returns the raw provider comments of one unread Hosted
// attempt from its retained capture. It never contacts the provider.
type HostedUnreadReader func(context.Context, *Engine, string, string) ([]HostedUnreadComment, error)

func WithHostedUnreadReader(reader HostedUnreadReader) EngineOption {
	return func(e *Engine) { e.hostedUnreadReader = reader }
}

const hostedUnreadNextAction = "FireController could not read this CodeRabbit review. Read the comments below and record each finding by hand with review_subagent_record (CLI reviews subagent-record) on this head_sha, reviewer \"CodeRabbit (recorded by hand)\", scope \"Hosted round N couldn't read\", and adjudicate them as usual. Then release the hold with review_hosted_release, naming the recorded run in the reason, and report health_issue_report kind controller_fault with this operation_id as reference so the parser is fixed."

func hostedUnreadUnavailable() error {
	return core.Fail("hosted_unread_unavailable", "Only a finished Hosted review that could not be read (failed / hosted_finished_incomplete) has unread comments.", 409)
}

func (e *Engine) readUnreadHostedHTTP(w http.ResponseWriter, r *http.Request) {
	scope, err := e.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	id := r.PathValue("attempt_id")
	if !hostedObservationID(id, "review_attempt_") || len(r.URL.RawQuery) != 0 {
		core.WriteError(w, invalid())
		return
	}
	result, err := e.ReadUnreadHosted(r.Context(), scope, id)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, result)
}

// ReadUnreadHosted reads the unread review's identity in one snapshot, then
// its raw comments from the retained capture.
func (e *Engine) ReadUnreadHosted(ctx context.Context, scope core.Scope, attemptID string) (HostedUnreadComments, error) {
	var result HostedUnreadComments
	if e == nil || e.store == nil || !hostedObservationID(attemptID, "review_attempt_") {
		return result, invalid()
	}
	err := e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		a, err := readAttempt(ctx, tx, scope.ProjectID, attemptID)
		if err != nil {
			return err
		}
		o, err := readOperation(ctx, tx, scope.ProjectID, a.OperationID)
		if err != nil {
			return err
		}
		if o.Channel != "hosted" || o.State != "failed" || o.Reason != HostedFinishedIncompleteReason {
			return hostedUnreadUnavailable()
		}
		var reason sql.NullString
		if err = tx.QueryRowContext(ctx, `SELECT reason FROM review_hosted_unread_releases WHERE attempt_id=?`, a.ID).Scan(&reason); err != nil && err != sql.ErrNoRows {
			return err
		}
		// The round is this review's place among the PR's Hosted reviews
		// that reached a result, counting this one.
		var round int64
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM review_operations WHERE project_id=? AND pull_number=? AND channel='hosted' AND state IN ('completed','failed') AND (created_at<? OR created_at=? AND id<=?)`, scope.ProjectID, o.PullNumber, o.CreatedAt, o.CreatedAt, o.ID).Scan(&round); err != nil {
			return err
		}
		result = HostedUnreadComments{Status: "couldnt_read", AttemptID: a.ID, AttemptRevision: a.Revision, OperationID: o.ID, PullNumber: o.PullNumber, Round: round, HeadSHA: o.HeadSHA, Released: reason.Valid, ReleaseReason: reason.String, Comments: []HostedUnreadComment{}, NextAction: hostedUnreadNextAction}
		return nil
	})
	if err != nil {
		return HostedUnreadComments{}, err
	}
	if e.hostedUnreadReader == nil {
		return HostedUnreadComments{}, hostedUnreadUnavailable()
	}
	comments, err := e.hostedUnreadReader(ctx, e, scope.ProjectID, attemptID)
	if err != nil {
		return HostedUnreadComments{}, err
	}
	// Keep one response well inside client limits; the rest stay counted.
	const maxComments, maxBytes = 200, 2 << 20
	total := 0
	for i, c := range comments {
		total += len(c.Body) + len(c.Path)
		if i >= maxComments || total > maxBytes {
			result.CommentsOmitted = int64(len(comments) - i)
			break
		}
		result.Comments = append(result.Comments, c)
	}
	return result, nil
}
