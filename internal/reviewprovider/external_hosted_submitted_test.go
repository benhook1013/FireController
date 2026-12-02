package reviewprovider

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

const externalZeroRun = "77777777-7777-4777-8777-777777777777"

func TestHostedCurrentSubmittedReviewDecodesCountedMinorGroup(t *testing.T) {
	f := submittedCurrentFixture(t)
	review := &f.snapshot.Reviews[0]
	clientDetail := "<details>\n<summary>Scope note</summary>\n<dl>\n<dd>\n<br>\n\nThe sample applies only to this file.\n\n</dd>\n</dl>\n</details>\n\n"
	item := strings.Replace(minorTestItem(4), "<details>", clientDetail+"<details>", 1)
	group := minorTestCategory(1, minorTestGroup("engine/queue.go", 1, item))
	review.Body = strings.Replace(externalCurrentSubmission(review.HeadSHA, false), "\n---", "\n"+group+"\n\n---", 1)
	got := hfWant(t, f, true, 2)
	if got.Findings[1].Kind != "minor" || !strings.Contains(got.Findings[1].Detail, "The sample applies only to this file.") {
		t.Fatal("lost the retained minor finding and its scope note")
	}
	original := review.Body
	// A renamed file group is layout: the finding follows the group's file.
	review.Body = strings.Replace(original, "engine/queue.go: 1", "engine/foreign.go: 1", 1)
	if got := f.extract(t); !got.Complete || got.Findings[1].Path != "engine/foreign.go" {
		t.Fatal("renamed file group lost the minor finding", got.Reason)
	}
	for _, bad := range []struct{ old, replacement string }{
		{"Minor comments: 1", "Minor comments: 2"},
		{"The sample applies only to this file.", "The sample applies only to this file.\n" + hfMarker(987)},
	} {
		review.Body = strings.Replace(original, bad.old, bad.replacement, 1)
		if f.extract(t).Complete {
			t.Fatalf("accepted unsupported minor inventory after changing %q", bad.old)
		}
	}
}

func externalCurrentSubmission(head string, omitted bool) string {
	body := submittedCurrentBody(head)
	start, end := strings.Index(body, "> [!CAUTION]"), strings.Index(body, "\n---")
	body = body[:start] + body[end:]
	body = strings.Replace(body, "Prompt to fix review comments</summary>", "Prompt to fix all issues</summary>", 1)
	body = strings.Replace(body, "</details>\n\n---\n\n<details>", "</details>\n\n<h6>\n<details>", 1)
	body = strings.Replace(body, "</details>\n\n<!-- This is an auto-generated comment by CodeRabbit for review status -->", "</details>\n</h6>\n\n<!-- This is an auto-generated comment by CodeRabbit for review status -->", 1)
	if omitted {
		body = strings.Replace(body, "**Actionable comments posted: 1**", "", 1)
		start, end := strings.Index(body, "<!-- autofix_checkbox_start -->"), strings.Index(body, "<!-- autofix_checkbox_end -->")
		body = body[:start] + body[end+len("<!-- autofix_checkbox_end -->"):]
		body = strings.Replace(body, submittedTestRun, externalZeroRun, 1)
	}
	return body
}

func externalCurrentZeroFixture(t *testing.T) hfFixture {
	t.Helper()
	f := submittedCurrentFixture(t)
	f.snapshot.Reviews[0].Body = externalCurrentSubmission(f.intent.HeadSHA, true)
	f.snapshot.ReviewComments = []ReviewComment{}
	f.snapshot.IssueComments[0].Body = "@coderabbitai full review"
	return f
}

func TestExternalHostedCurrentSubmissionsKeepDistinctSameHeadRuns(t *testing.T) {
	f := externalCurrentZeroFixture(t)
	positive := submittedCurrentFixture(t)
	old := positive.snapshot.Reviews[0]
	old.ID += 10
	old.SubmittedAt = old.SubmittedAt.Add(-time.Hour)
	old.Body = externalCurrentSubmission(old.HeadSHA, false)
	root := positive.snapshot.ReviewComments[0]
	root.ReviewID, root.CreatedAt, root.UpdatedAt = old.ID, old.SubmittedAt.Add(-time.Second), old.SubmittedAt.Add(time.Second)
	f.snapshot.ReviewComments = []ReviewComment{root}
	f.snapshot.Reviews = append(f.snapshot.Reviews, old)
	before := fixtureJSON(t, f)
	got := externalDiscover(t, f)
	if len(got) != 2 || got[0].SourceID != "run:"+submittedTestRun || got[1].SourceID != "run:"+externalZeroRun {
		t.Fatal("distinct same-head runs were lost or combined")
	}
	for i, run := range got {
		review := f.snapshot.Reviews[1-i]
		if !run.Inventory.Complete || !run.FinishedAt.Equal(review.SubmittedAt) || run.HeadSHA != review.HeadSHA || !reflect.DeepEqual(run.ReviewIDs, []int64{review.ID}) || run.Inventory.Publication.Batches[0].Body != review.Body || run.Inventory.Publication.SubmittedReview != nil || run.Inventory.Publication.StandingZero != nil || run.TriggerCommentID != 0 || run.NativeOperationID != "" {
			t.Fatal("source publication or passive attribution changed", i, run.Inventory.Reason)
		}
		if _, _, _, valid := parseSubmittedReview(review.Body, review.HeadSHA); valid {
			t.Fatal("archive presentation granted native submitted proof")
		}
	}
	if len(got[0].Inventory.Findings) != 1 || len(got[1].Inventory.Findings) != 0 {
		t.Fatal("incorrect positive or empty finding inventory")
	}
	finding := got[0].Inventory.Findings[0]
	if finding.CommentID != root.ID || finding.ReviewID != old.ID || finding.Path != root.Path || !strings.Contains(root.Body, finding.Detail) {
		t.Fatal("original attached finding provenance or detail changed")
	}
	if !reflect.DeepEqual(before, fixtureJSON(t, f)) || !reflect.DeepEqual(got, externalDiscover(t, f)) {
		t.Fatal("discovery changed the original snapshot or repeated result")
	}
}

func TestHostedCurrentMarkedSummaryDecodesWithEitherAttributionPath(t *testing.T) {
	f := submittedCurrentFixture(t)
	review := &f.snapshot.Reviews[0]
	review.Body = externalCurrentSubmission(review.HeadSHA, false) + "\n\n" + publicationTestMarker(1, 1)
	for _, shape := range []string{"supported", "unwrapped prompt", "renamed prompt", "prompt with visible prose", "unclosed heading", "unrelated heading"} {
		t.Run(shape, func(t *testing.T) {
			review := *review
			switch shape {
			case "unwrapped prompt":
				review.Body = strings.Replace(review.Body, "</summary>\n<dl>\n<dd>\n\n```", "</summary>\n\n```", 1)
				review.Body = strings.Replace(review.Body, "```\n\n</dd>\n</dl>\n</details>", "```\n\n</details>", 1)
			case "renamed prompt":
				review.Body = strings.Replace(review.Body, "Prompt to fix all issues", "Other prompt", 1)
			case "prompt with visible prose":
				review.Body = strings.Replace(review.Body, "Prompt to fix all issues</summary>", "Prompt to fix all issues</summary>\nUnclassified content.", 1)
			case "unclosed heading":
				review.Body = strings.Replace(review.Body, "</h6>", "", 1)
			case "unrelated heading":
				review.Body = strings.Replace(review.Body, " Review info</summary>", " Example</summary>", 1)
			}
			f := f
			f.snapshot.Reviews = []HostedReview{review}
			// Unknown prose and blocks are layout, not inventory.
			supported := true
			got := externalDiscover(t, f)
			if len(got) != 1 || got[0].Inventory.Complete != supported || len(got[0].Inventory.Findings) != 1 || got[0].Inventory.Publication.Batches[0].Body != review.Body {
				t.Fatal("marked archive summary misclassified or rewrote source")
			}
			native := f.extract(t)
			if native.Complete != supported || native.Publication.Trigger.State != "adopted" || len(native.Findings) != 1 {
				t.Fatal("native capture did not retain exact marked inventory", native.Reason)
			}
			parent := strings.Repeat("b", 40)
			// The reviewed range is still only proven from a known Review info block.
			compared := shape != "unclosed heading" && shape != "unrelated heading"
			base, proven := ResolveHostedComparison(native.Publication, f.intent.HeadSHA, parent, parent)
			if proven != compared || proven && base != parent {
				t.Fatal("unexpected comparison proof for current marked review", proven, base)
			}

		})
	}
}

func TestExternalHostedOmittedCountRequiresCompleteTerminalEvidence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		change       func(*hfFixture)
		unrecognized bool
	}{
		{"missing reply", func(f *hfFixture) { f.snapshot.IssueComments = f.snapshot.IssueComments[:1] }, false},
		{"failed reply", func(f *hfFixture) {
			f.snapshot.IssueComments[1].Body = strings.Replace(f.snapshot.IssueComments[1].Body, "Full review finished.", "Review failed.", 1)
		}, false},
		{"forged reply", func(f *hfFixture) { f.snapshot.IssueComments[1].Author.ID++ }, false},
		{"edited command", func(f *hfFixture) {
			f.snapshot.IssueComments[0].UpdatedAt = f.snapshot.IssueComments[0].CreatedAt.Add(time.Second)
		}, false},
		{"late reply", func(f *hfFixture) { f.snapshot.IssueComments[1].CreatedAt = f.snapshot.Reviews[0].SubmittedAt }, false},
		{"premature finish", func(f *hfFixture) { f.snapshot.IssueComments[1].UpdatedAt = f.snapshot.Reviews[0].SubmittedAt }, false},
		{"duplicate reply", func(f *hfFixture) {
			other := f.snapshot.IssueComments[1]
			other.ID++
			f.snapshot.IssueComments = append(f.snapshot.IssueComments, other)
		}, false},
		{"reused invocation", func(f *hfFixture) {
			other := f.snapshot.IssueComments[1]
			other.ID++
			other.CreatedAt = other.CreatedAt.Add(-time.Hour)
			other.UpdatedAt = other.UpdatedAt.Add(-time.Hour)
			f.snapshot.IssueComments = append(f.snapshot.IssueComments, other)
		}, false},
		{"competing command", func(f *hfFixture) {
			other := f.snapshot.IssueComments[0]
			other.ID += 30
			other.Body = "@coderabbitai review"
			other.CreatedAt = f.snapshot.Reviews[0].SubmittedAt
			other.UpdatedAt = other.CreatedAt
			f.snapshot.IssueComments = append(f.snapshot.IssueComments, other)
		}, false},
		{"competing submission", func(f *hfFixture) {
			other := f.snapshot.Reviews[0]
			other.ID++
			other.Body = ""
			f.snapshot.Reviews = append(f.snapshot.Reviews, other)
		}, false},
		{"unexpected root", func(f *hfFixture) {
			root := submittedCurrentFixture(t).snapshot.ReviewComments[0]
			f.snapshot.ReviewComments = []ReviewComment{root}
		}, false},
		{"orphan root in window", func(f *hfFixture) {
			root := submittedCurrentFixture(t).snapshot.ReviewComments[0]
			root.ReviewID++
			f.snapshot.ReviewComments = []ReviewComment{root}
		}, false},
		{"unclassified finding section", func(f *hfFixture) {
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, "</h6>", "</h6>\n\n## Unrecognized finding section\n"+hfMarker(3), 1)
		}, false},
		{"prompt with visible prose", func(f *hfFixture) {
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, "Prompt to fix all issues</summary>", "Prompt to fix all issues</summary>\nUnclassified content.", 1)
		}, true},
		{"empty acknowledgement review", func(f *hfFixture) { f.snapshot.Reviews[0].Body = "" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := externalCurrentZeroFixture(t)
			tc.change(&f)
			got := externalDiscover(t, f)
			if tc.unrecognized {
				if len(got) != 0 {
					t.Fatal("unrecognized body invented a run")
				}
				return
			}
			if len(got) != 1 || got[0].SourceID != "run:"+externalZeroRun || got[0].Inventory.Complete {
				t.Fatal("known omitted-count source was dropped or credited")
			}
		})
	}
}

func TestExternalHostedCurrentRootClockAllowanceIsNarrow(t *testing.T) {
	for _, late := range []string{"creation", "update", "unselected path"} {
		t.Run(late, func(t *testing.T) {
			f := submittedCurrentFixture(t)
			review, root := &f.snapshot.Reviews[0], &f.snapshot.ReviewComments[0]
			review.Body = externalCurrentSubmission(review.HeadSHA, false)
			switch late {
			case "creation":
				root.CreatedAt = review.SubmittedAt.Add(time.Second)
				root.UpdatedAt = root.CreatedAt
			case "update":
				root.UpdatedAt = review.SubmittedAt.Add(2 * time.Second)
			case "unselected path":
				root.Path = "other.go"
			}
			got := externalDiscover(t, f)
			if len(got) != 1 || got[0].Inventory.Complete || got[0].Inventory.Reason != "root_binding_mismatch" {
				t.Fatal("new archive presentation waived exact root binding")
			}
		})
	}
}

func TestNativeHostedMarkedOmittedCountRequiresTerminalEvidence(t *testing.T) {
	for _, mode := range []string{"complete", "missing reply", "wrong author", "early reply", "competing submission", "malformed count", "unclassified finding", "unknown reply markup", "unproven root", "late annotation", "older reused run", "updated standing run", "other actor old run", "older distinct run"} {
		t.Run(mode, func(t *testing.T) {
			f := submittedCurrentFixture(t)
			review, reply := &f.snapshot.Reviews[0], &f.snapshot.IssueComments[1]
			prompt, metadata, _ := strings.Cut(externalCurrentSubmission(f.intent.HeadSHA, true), "<h6>")
			review.Body = prompt + "<h6>" + strings.ReplaceAll(metadata, "<dl>\n<dd>\n", "<dl>\n<dd>\n<br>\n") + "\n\n" + publicationTestMarker(1, 1)
			reply.Body = strings.Replace(reply.Body, "<summary>✅ Action performed</summary>\n\nFull review finished.", "<summary>Action performed</summary>\n<dl>\n<dd>\n<br>\n\nFull review finished.\n\n</dd>\n</dl>", 1)

			root := f.snapshot.ReviewComments[0]
			trigger := f.snapshot.IssueComments[0].CreatedAt
			oldHead := strings.Repeat("d", 40)
			oldReview := HostedReview{ID: 400, Author: f.bot, HeadSHA: oldHead, State: "commented", SubmittedAt: trigger.Add(-time.Minute)}
			root.ReviewID, root.HeadSHA, root.OriginalHeadSHA = oldReview.ID, oldHead, oldHead
			root.CreatedAt, root.UpdatedAt = oldReview.SubmittedAt, oldReview.SubmittedAt
			baseline := HostedPublicationSnapshot{Complete: true, ObservedAt: trigger.Add(-time.Second), IssueComments: []IssueComment{}, Reviews: []HostedReview{oldReview}, ReviewComments: []ReviewComment{root}}
			root.UpdatedAt = trigger.Add(time.Second)
			root.Body += "\n\n✅ Addressed in commits " + oldHead[:7] + " to " + f.intent.HeadSHA[:7]
			f.snapshot.ReviewComments = []ReviewComment{root}

			switch mode {
			case "missing reply":
				f.snapshot.IssueComments = f.snapshot.IssueComments[:1]
			case "wrong author":
				reply.Author.ID++
			case "early reply":
				reply.UpdatedAt = review.SubmittedAt
			case "competing submission":
				other := *review
				other.ID += 10
				other.Body = ""
				f.snapshot.Reviews = append(f.snapshot.Reviews, other)
			case "malformed count":
				review.Body = "**Actionable comments posted: unknown**\n\n" + review.Body
			case "unclassified finding":
				review.Body = strings.Replace(review.Body, "</h6>", "</h6>\n\n## Unrecognized finding section\n"+hfMarker(3), 1)
			case "unknown reply markup":
				reply.Body = strings.Replace(reply.Body, "<br>", "<blockquote>", 1)
			case "unproven root":
				baseline.ReviewComments = []ReviewComment{}
			case "older reused run", "updated standing run", "other actor old run", "older distinct run":
				standing := IssueComment{ID: 990, Author: f.bot, CreatedAt: trigger.Add(-time.Hour), UpdatedAt: trigger.Add(-time.Minute), Body: strings.ReplaceAll(standingTestBody(f.intent.HeadSHA, strings.Repeat("b", 40)), standingTestRun, externalZeroRun)}
				if mode == "updated standing run" {
					standing.UpdatedAt = trigger.Add(time.Second)
				}
				if mode == "other actor old run" {
					standing.Author.ID++
				}
				if mode == "older distinct run" {
					standing.Body = strings.ReplaceAll(standing.Body, externalZeroRun, standingTestRun)
				}
				f.snapshot.IssueComments = append(f.snapshot.IssueComments, standing)
			case "late annotation":
				f.snapshot.ReviewComments[0].UpdatedAt = reply.UpdatedAt.Add(500 * time.Millisecond)
			}
			f.snapshot.Reviews = append(f.snapshot.Reviews, oldReview)
			if f.extract(t).Complete {
				t.Fatal("edited historical root should require baseline proof")
			}
			got, err := ExtractHostedFindingsWithBaseline(f.snapshot, baseline, f.intent, f.poster, f.bot, f.earliest)
			if err != nil || got.Complete != (mode == "complete" || mode == "updated standing run" || mode == "other actor old run" || mode == "older distinct run") {
				t.Fatal("unexpected marked zero attribution", got.Reason, err)
			}
			if got.Complete {
				parent := strings.Repeat("b", 40)
				base, proven := ResolveHostedComparison(got.Publication, f.intent.HeadSHA, parent, parent)
				if !proven || base != parent || len(got.Findings) != 0 || got.Publication.Trigger.CommentID != 301 || got.Publication.Batches[0].ID != 401 || !got.Publication.FinishedAt.Equal(reply.UpdatedAt) {
					t.Fatal("marked zero did not retain exact original proof")
				}
			}
		})
	}
}
