package reviewruntime

import (
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// The raw view keeps only the provider's own comments since the review could
// first be requested, verbatim, with file and line for inline roots.
func TestHostedUnreadCommentsSelectsProviderCommentsSinceTrigger(t *testing.T) {
	since := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	bot := reviewprovider.Author{ID: 7, Login: "coderabbitai[bot]", Kind: "Bot"}
	human := reviewprovider.Author{ID: 8, Login: "ben", Kind: "User"}
	line, start := int64(42), int64(40)
	record := HostedCaptureRecord{ProviderActor: bot, EarliestPosting: since, Snapshot: reviewprovider.HostedPublicationSnapshot{
		IssueComments: []reviewprovider.IssueComment{
			{ID: 1, Body: "old summary", Author: bot, CreatedAt: since.Add(-time.Hour), UpdatedAt: since.Add(-time.Hour)},
			{ID: 2, Body: "edited summary", Author: bot, CreatedAt: since.Add(-time.Hour), UpdatedAt: since.Add(time.Minute)},
			{ID: 3, Body: "@coderabbitai review", Author: human, CreatedAt: since, UpdatedAt: since},
		},
		Reviews: []reviewprovider.HostedReview{{ID: 10, Body: "**Actionable comments posted: 1**", Author: bot, SubmittedAt: since.Add(2 * time.Minute)}},
		ReviewComments: []reviewprovider.ReviewComment{
			{ID: 20, ReviewID: 10, Body: "_⚠️ Potential issue_ new layout", Author: bot, Path: "a.go", Line: &line, StartLine: &start, CreatedAt: since.Add(2 * time.Minute)},
			{ID: 21, ReviewID: 10, InReplyToID: 20, Body: "reply", Author: bot, Path: "a.go", CreatedAt: since.Add(3 * time.Minute)},
			{ID: 22, Body: strings.Repeat("é", hostedUnreadBodyLimit), Author: bot, Path: "b.go", CreatedAt: since.Add(4 * time.Minute)},
		},
	}}
	got := HostedUnreadComments(record)
	if len(got) != 4 {
		t.Fatalf("comments = %+v", got)
	}
	if got[0].CommentID != 2 || got[0].Kind != "pr_comment" || got[0].Body != "edited summary" {
		t.Fatalf("summary = %+v", got[0])
	}
	if got[1].Kind != "review" || got[1].ReviewID != 10 {
		t.Fatalf("review = %+v", got[1])
	}
	if got[2].Kind != "inline" || got[2].Path != "a.go" || got[2].Line != 42 || got[2].StartLine != 40 || got[2].Truncated {
		t.Fatalf("inline = %+v", got[2])
	}
	if !got[3].Truncated || len(got[3].Body) > hostedUnreadBodyLimit || !strings.HasPrefix(got[3].Body, "é") || strings.ContainsRune(got[3].Body, '�') {
		t.Fatalf("long body not cut on a rune boundary: truncated=%v len=%d", got[3].Truncated, len(got[3].Body))
	}
}
