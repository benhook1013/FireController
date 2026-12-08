package reviewruntime

import (
	"context"
	"log/slog"
	"time"

	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

const hostedReplyWaitInterval = time.Minute

// replyWaitLoop rechecks allowance queries that got no reply during
// preparation. It only reads GitHub; any review starts through a fresh request
// with its own allowance query and the normal admission checks.
func (d *HostedDriver) replyWaitLoop(ctx context.Context) {
	// A real timer, not the test wait seam, so a fast fake wait cannot spin this loop.
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		d.checkReplyWaits(ctx)
		timer.Reset(hostedReplyWaitInterval)
	}
}

func (d *HostedDriver) checkReplyWaits(ctx context.Context) {
	checks, err := d.engine.DueHostedReplyChecks(ctx, d.capability.ID)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("hosted reply wait selection failed", "error", err)
		}
		return
	}
	for _, check := range checks {
		if ctx.Err() != nil {
			return
		}
		seen, err := d.observeReply(ctx, check)
		if err != nil {
			// GitHub may still be degraded. Count this as a check without a
			// reply so the wait keeps its backoff instead of retrying each minute.
			seen = reviewexec.HostedReplyObservation{CurrentHeadSHA: check.HeadSHA, Open: true}
		}
		if _, err := d.engine.RecordHostedReplyCheck(ctx, check, seen); err != nil && ctx.Err() == nil {
			slog.Warn("hosted reply wait update failed", "operation_id", check.OperationID, "error", err)
		}
	}
}

// observeReply reads the pull request and its comments. Any CodeRabbit comment
// after the waiting query shows CodeRabbit is answering again. CodeRabbit's
// replies do not name the query they answer, so the reply is not attributed to
// this query and is never used as allowance.
func (d *HostedDriver) observeReply(ctx context.Context, check reviewexec.HostedReplyCheck) (reviewexec.HostedReplyObservation, error) {
	ctx, cancel := context.WithTimeout(reviewprovider.WithGitHubCaller(ctx, "hosted_recovery"), 30*time.Second)
	defer cancel()
	repository := check.Query.Anchor.Repository
	pull, err := d.provider.Pull(ctx, repository, check.PullNumber)
	if err != nil {
		return reviewexec.HostedReplyObservation{}, err
	}
	seen := reviewexec.HostedReplyObservation{CurrentHeadSHA: pull.HeadSHA, Open: pull.State == "open" && !pull.Merged}
	if !seen.Open || seen.CurrentHeadSHA != check.HeadSHA {
		return seen, nil
	}
	comments, err := d.provider.IssueComments(ctx, repository, check.PullNumber)
	if err != nil {
		return reviewexec.HostedReplyObservation{}, err
	}
	seen.Replied = providerRepliedAfter(comments, check.Query.ProviderActor, check.Query.Comment.CreatedAt)
	for _, comment := range comments {
		if comment.Author.ID == check.Query.ProviderActor.ID && comment.Author.Kind == check.Query.ProviderActor.Kind && comment.CreatedAt.After(check.Query.Comment.CreatedAt) {
			if retry := reviewprovider.HostedReplyRetryNotBefore(comment.Body, comment.CreatedAt); retry.After(seen.RetryNotBefore) {
				seen.RetryNotBefore = retry
			}
		}
	}
	return seen, nil
}

func providerRepliedAfter(comments []reviewprovider.IssueComment, provider reviewprovider.Author, after time.Time) bool {
	for _, comment := range comments {
		if comment.Author.ID == provider.ID && comment.Author.Kind == provider.Kind && comment.CreatedAt.After(after) {
			return true
		}
	}
	return false
}
