package reviewprovider

import (
	"strings"
	"testing"
	"time"
)

func TestHostedPreMergeCheckOnlyFinishesWithoutCredit(t *testing.T) {
	for _, mode := range []string{"verified", "different base", "unknown count", "not billed", "missing collection", "pending review", "root", "competing reply", "no publication marker", "hidden header"} {
		t.Run(mode, func(t *testing.T) {
			s, intent, poster, bot, earliest := publicationFixture(t)
			root := s.ReviewComments[0]
			s.ReviewComments = []ReviewComment{}
			parent := strings.Repeat("a", 40)
			body := "<!-- coderabbit-ai-generated:v1 -->\n\n---\n\n**Failed pre-merge checks (1)**\n\n- Description check\n\n" +
				`- **Run ID**: ` + "`" + publicationTestID + "`" + "\n" +
				hostedScopeDeclaration(parent, intent.HeadSHA) + "\n" +
				"**Included review availability:** This review used your included allowance. Your plan provides up to 1 included review per hour; 0 remain after this review.\n" +
				publicationTestMarker(1, 1)
			switch mode {
			case "different base":
				parent = strings.Repeat("b", 40)
			case "unknown count":
				body += "\n**Actionable comments posted: unknown**"
			case "not billed":
				body = strings.Replace(body, "**Included review availability:**", "Allowance:", 1)
			case "missing collection":
				s.ReviewComments = nil
			case "pending review":
				second := s.Reviews[0]
				second.ID++
				second.State, second.SubmittedAt = "pending", time.Time{}
				s.Reviews = append(s.Reviews, second)
			case "root":
				s.ReviewComments = []ReviewComment{root}
			case "competing reply":
				at := s.IssueComments[0].CreatedAt.Add(time.Second)
				s.IssueComments = append(s.IssueComments, IssueComment{ID: 390, Author: bot, Body: "Review still processing.", CreatedAt: at, UpdatedAt: at})
			case "no publication marker":
				body = strings.Replace(body, publicationTestMarker(1, 1), "", 1)
			case "hidden header":
				body = strings.Replace(body, "**Failed pre-merge checks (1)**", "> **Failed pre-merge checks (1)**", 1)
			}
			s.Reviews[0].Body = body
			for _, extract := range []func(HostedPublicationSnapshot, HostedTriggerIntent, Author, Author, time.Time) (HostedFindingInventory, error){
				ExtractHostedFindings, ExtractHostedFindingsLenient,
			} {
				got, err := extract(s, intent, poster, bot, earliest)
				if err != nil {
					t.Fatal(err)
				}
				finished := HostedCheckOnlyFinished(got.Publication, intent.HeadSHA, parent, parent)
				if want := mode == "verified"; finished != want {
					t.Fatalf("finished=%v wanted=%v state=%s reason=%s", finished, want, got.Publication.State, got.Reason)
				}
				if finished && (got.Complete || len(got.Findings) != 0 || got.Publication.CommandFinished || !got.Publication.FinishedAt.IsZero()) {
					t.Fatalf("check report manufactured inventory or ACK: %+v", got)
				}
			}
		})
	}
}

// A check-only review that lists the files it reviewed (FireController #164,
// 11 Dec 2026) proves code coverage: it is a complete review with no code
// findings, and its failed checks show as notes with CodeRabbit's fix text.
func TestHostedPreMergeCheckOnlyWithReviewedFilesIsComplete(t *testing.T) {
	s, intent, poster, bot, earliest := publicationFixture(t)
	s.ReviewComments = []ReviewComment{}
	parent := strings.Repeat("a", 40)
	s.Reviews[0].Body = "<!-- coderabbit-ai-generated:v1 -->\n\n\n\n---\n\n**Failed pre-merge checks (1)**\n\n- `Description check`\n\n" +
		"<details>\n<summary><picture><img src=\"https://storage.googleapis.com/coderabbit_public_assets/review-comment-icons-v1/bot.svg\" width=\"16\" height=\"16\" align=\"absmiddle\" alt=\"\"></picture> Prompt to fix all issues</summary>\n<dl>\n<dd>\n\n```\nFailed pre-merge checks:\n- Description check:\nRestructure the description under the template headings.\n\nAfter applying the fix, consider running a local review.\n```\n\n</dd>\n</dl>\n</details>\n\n" +
		`- **Run ID**: ` + "`" + publicationTestID + "`" + "\n" +
		hostedScopeDeclaration(parent, intent.HeadSHA) + "\n" +
		"<details>\n<summary><picture><img src=\"https://storage.googleapis.com/coderabbit_public_assets/review-comment-icons-v1/file.svg\" width=\"16\" height=\"16\" align=\"absmiddle\" alt=\"\"></picture> Files selected for processing: 9</summary>\n\n* `tools/ci/go-tests.py`\n\n</details>\n\n" +
		"**Included review availability:** This review used your included allowance. Your plan provides up to 1 included review per hour; 0 remain after this review.\n" +
		publicationTestMarker(1, 1)
	for _, extract := range []func(HostedPublicationSnapshot, HostedTriggerIntent, Author, Author, time.Time) (HostedFindingInventory, error){
		ExtractHostedFindings, ExtractHostedFindingsLenient,
	} {
		got, err := extract(s, intent, poster, bot, earliest)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Complete || len(got.Findings) != 0 || got.Publication.State != "attributed" || HostedCheckOnlyFinished(got.Publication, intent.HeadSHA, parent, parent) {
			t.Fatalf("complete=%v findings=%d state=%s reason=%s", got.Complete, len(got.Findings), got.Publication.State, got.Reason)
		}
		if len(got.CoverageLimits) != 1 || !strings.Contains(got.CoverageLimits[0], "pre-merge check failed: Description check. Restructure the description under the template headings.") {
			t.Fatalf("notes = %q", got.CoverageLimits)
		}
	}
}
