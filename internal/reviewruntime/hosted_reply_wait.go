package reviewruntime

import (
	"context"
	"log/slog"
	"time"

	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

const hostedReplyWaitInterval = time.Minute

// replyWaitLoop re-asks allowance queries that got no reply during
// preparation. It only reads the pull request; any review starts through a
// fresh request with its own allowance query and the normal admission checks.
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
			// GitHub may still be degraded. Assume the target is unchanged:
			// the re-ask runs full preflight against the current source anyway.
			seen = reviewexec.HostedReplyObservation{CurrentHeadSHA: check.HeadSHA, Open: true}
		}
		if _, err := d.engine.RecordHostedReplyCheck(ctx, check, seen); err != nil && ctx.Err() == nil {
			slog.Warn("hosted reply wait update failed", "operation_id", check.OperationID, "error", err)
		}
	}
}

// observeReply reads only the pull request. Replies are never read here: a
// reply does not name the query it answers, and preparation's poll is the one
// place a reply is used.
func (d *HostedDriver) observeReply(ctx context.Context, check reviewexec.HostedReplyCheck) (reviewexec.HostedReplyObservation, error) {
	ctx, cancel := context.WithTimeout(reviewprovider.WithGitHubCaller(ctx, "hosted_recovery"), 30*time.Second)
	defer cancel()
	pull, err := d.provider.Pull(ctx, check.Query.Anchor.Repository, check.PullNumber)
	if err != nil {
		return reviewexec.HostedReplyObservation{}, err
	}
	return reviewexec.HostedReplyObservation{CurrentHeadSHA: pull.HeadSHA, Open: pull.State == "open" && !pull.Merged}, nil
}
