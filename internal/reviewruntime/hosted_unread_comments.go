package reviewruntime

import (
	"context"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

const hostedUnreadBodyLimit = 64 << 10

// HostedUnreadReader lists the provider's own comments in the latest retained
// capture of an unread Hosted review, verbatim. It parses nothing, so it works
// whatever layout the provider used; the agent reads them by hand.
func HostedUnreadReader(captures *HostedCaptureStore) reviewexec.HostedUnreadReader {
	return func(ctx context.Context, engine *reviewexec.Engine, project, attemptID string) ([]reviewexec.HostedUnreadComment, error) {
		observations, err := engine.ReadHostedObservations(ctx, project, attemptID)
		if err != nil {
			return nil, err
		}
		if len(observations) == 0 {
			return nil, core.Fail("hosted_unread_capture_missing", "No retained capture exists for this Hosted review.", 409)
		}
		in := observations[len(observations)-1].Input
		if in.Kind != "" {
			return nil, core.Fail("hosted_unread_capture_missing", "The latest retained observation of this Hosted review is not a review capture.", 409)
		}
		record, err := captures.Read(ctx, attemptID, CaptureReference{ID: in.CaptureID, SHA256: in.CaptureSHA256, Bytes: in.CaptureBytes})
		if err != nil {
			return nil, err
		}
		return HostedUnreadComments(record), nil
	}
}

// HostedUnreadComments selects the provider's comments made since the review
// could first have been requested: the summary and other PR comments, review
// bodies, and inline root comments with their file and line.
func HostedUnreadComments(record HostedCaptureRecord) []reviewexec.HostedUnreadComment {
	provider, since := record.ProviderActor, record.EarliestPosting
	mine := func(a reviewprovider.Author) bool { return a.ID == provider.ID && a.Kind == provider.Kind }
	stamp := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	var out []reviewexec.HostedUnreadComment
	add := func(c reviewexec.HostedUnreadComment, body string) {
		c.Body, c.Truncated = clipUnread(body)
		out = append(out, c)
	}
	snapshot := record.Snapshot
	for _, c := range snapshot.IssueComments {
		if mine(c.Author) && !c.UpdatedAt.Before(since) {
			add(reviewexec.HostedUnreadComment{Kind: "pr_comment", CommentID: c.ID, CreatedAt: stamp(c.CreatedAt), UpdatedAt: stamp(c.UpdatedAt)}, c.Body)
		}
	}
	for _, r := range snapshot.Reviews {
		if mine(r.Author) && !r.SubmittedAt.Before(since) && r.Body != "" {
			add(reviewexec.HostedUnreadComment{Kind: "review", CommentID: r.ID, ReviewID: r.ID, CreatedAt: stamp(r.SubmittedAt)}, r.Body)
		}
	}
	for _, c := range snapshot.ReviewComments {
		if !mine(c.Author) || c.InReplyToID != 0 || c.CreatedAt.Before(since) {
			continue
		}
		item := reviewexec.HostedUnreadComment{Kind: "inline", CommentID: c.ID, ReviewID: c.ReviewID, Path: c.Path, CreatedAt: stamp(c.CreatedAt), UpdatedAt: stamp(c.UpdatedAt)}
		if line := firstLine(c.Line, c.OriginalLine); line != nil {
			item.Line = *line
		}
		if start := firstLine(c.StartLine, c.OriginalStartLine); start != nil {
			item.StartLine = *start
		}
		add(item, c.Body)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

func firstLine(values ...*int64) *int64 {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func clipUnread(body string) (string, bool) {
	if len(body) <= hostedUnreadBodyLimit {
		return body, false
	}
	cut := hostedUnreadBodyLimit
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return body[:cut], true
}
