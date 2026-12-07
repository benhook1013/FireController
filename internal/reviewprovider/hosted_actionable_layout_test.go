package reviewprovider

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Recreates the structural layout seen in a marked review that contains inline
// links, a fingerprinted finding in the body, and a separate optional comment.
func hostedActionableFixture(t *testing.T) hfFixture {
	t.Helper()
	const embedded = "<li><div><strong>Preserve the retained &amp; approved entry.</strong></div>\n" +
		"<div><code>store/import.go</code>, lines <code>149–153</code> · <strong>Data Integrity &amp; Integration</strong> · <strong>Poor tradeoff</strong></div>\n" +
		"<div>A synthetic explanation with <code>inline code</code>.</div>\n\n"
	prompt := "<!-- ai-agent-prompt:start -->\n\n<details>\n<summary>" + standingTestPicture(false) +
		" Prompt to fix issue</summary>\n<dl>\n<dd>\n\n```\nSynthetic example.\n" + hfMarker(999) + "\n```\n\n</dd>\n</dl>\n</details>\n\n<!-- ai-agent-prompt:end -->\n\n"
	group := func(label string, count int, items string) string {
		badgeBase := "https://storage.googleapis.com/coderabbit_public_assets/review-finding-badges-v1/no-dot-v2/" + strings.ToLower(label)
		return fmt.Sprintf("<details>\n<summary><sub><picture><source media=\"(prefers-color-scheme: dark)\" srcset=\"%s-dark.svg\" /><source media=\"(prefers-color-scheme: light)\" srcset=\"%s.svg\" /><img width=\"72\" height=\"16\" alt=\"%s\" src=\"%s.svg\" /></picture></sub> %d</summary>\n<br>\n\n<dl><dd>\n<ol>\n%s\n</ol>\n</dd></dl>\n</details>", badgeBase, badgeBase, label, badgeBase, count, items)
	}
	link := func(id, path, loc, title string) string {
		return fmt.Sprintf("<li><!-- actionable-inline:%s --><a href=\"https://github.com/example/controller/blob/%s/%s#%s\">%s</a></li>", strings.Repeat(id, 64), strings.Repeat("a", 40), path, loc, title)
	}
	additional := hfAdditionalCategory(1, hfAdditionalGroup("store/optional.go", "24-24", 1, hfAdditionalItem("24-24", "Retain the optional annotation.")))
	summary := "<!-- coderabbit-ai-generated:v1 -->\n\n" + hostedActionableLayoutMarker + "\n\n## Actionable comments\n\n" +
		group("Major", 1, link("1", "engine/work.go", "L17-L17", "Retain the envelope.")) + "\n\n" +
		group("Minor", 2, link("2", "engine/snapshot.go", "L111-L115", "Check the snapshot.")+"\n"+embedded+prompt+hfMarker(3)+"</li>") +
		"\n\n" + additional
	f := hfNew(t, []string{hfInline(1), strings.ReplaceAll(strings.ReplaceAll(hfInline(2), "🟠 Major", "🟡 Minor"), "Retain the envelope.", "Check the snapshot.")}, summary)
	f.snapshot.Reviews[0].Body = strings.TrimPrefix(f.snapshot.Reviews[0].Body, "**Actionable comments posted: 2**\n\n")
	line17, line111, line115 := int64(17), int64(111), int64(115)
	first, second := &f.snapshot.ReviewComments[0], &f.snapshot.ReviewComments[1]
	first.Line, first.OriginalLine, first.Side = &line17, &line17, "RIGHT"
	second.Path, second.Side, second.StartSide = "engine/snapshot.go", "RIGHT", "RIGHT"
	second.StartLine, second.OriginalStartLine = &line111, &line111
	second.Line, second.OriginalLine = &line115, &line115
	return f
}

func TestHostedMarkedActionableGroups(t *testing.T) {
	f := hostedActionableFixture(t)
	got := hfWant(t, f, true, 4)
	item := got.Findings[2]
	if item.Kind != "outside_diff" || item.ReviewID != 401 || item.CommentID != 0 ||
		item.SourceKey != fmt.Sprintf("hosted-review:401:outside_diff:%024x", 3) ||
		item.Path != "store/import.go" || item.Severity != "low" || item.Title != "Preserve the retained & approved entry." ||
		item.StartLine == nil || *item.StartLine != 149 || item.EndLine == nil || *item.EndLine != 153 ||
		!strings.Contains(f.snapshot.Reviews[0].Body, item.Detail) {
		t.Fatalf("unexpected embedded finding %+v", item)
	}
	if got.Findings[0].CommentID != 501 || got.Findings[1].CommentID != 502 || got.Findings[3].Kind != "additional" ||
		!strings.Contains(got.Findings[3].Detail, "Unverified finding") {
		t.Fatalf("unexpected inline and additional findings %+v", got.Findings)
	}
}

func TestHostedMarkedActionableGroupsRequireCompleteInventory(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"incorrect group count", "</picture></sub> 2</summary>", "</picture></sub> 1</summary>"},
		{"missing inline entry", "<li><!-- actionable-inline:" + strings.Repeat("2", 64), "<li><!-- stale-link"},
		{"missing embedded identity", hfMarker(3), ""},
		{"duplicate embedded identity", hfMarker(3), hfMarker(1)},
		{"invalid embedded path", "store/import.go", "../store/import.go"},
		{"reversed embedded range", "149–153", "153–149"},
		{"incorrect optional count", "Additional comments: 1", "Additional comments: 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := hostedActionableFixture(t)
			if !strings.Contains(f.snapshot.Reviews[0].Body, tc.before) {
				t.Fatal("test mutation missed source")
			}
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, tc.before, tc.after, 1)
			if got := f.extract(t); got.Complete {
				t.Fatalf("unsupported source completed: %s", got.Reason)
			}
		})
	}
}

func TestHostedActionableSourceAnnotationIsNotFindingIdentity(t *testing.T) {
	const suffix = "<div><em>Source: Path instructions</em></div>"
	for _, test := range []struct {
		name, replacement string
		complete          bool
	}{
		{"known annotation", hfMarker(3) + suffix + "</li>", true},
		{"other source label", hfMarker(3) + "<div><em>Source: Learnings</em></div></li>", true},
		{"not a source label", hfMarker(3) + "<div><em>Unplaced text</em></div></li>", false},
		{"missing fingerprint", suffix + "</li>", false},
		{"duplicate annotation", hfMarker(3) + suffix + suffix + "</li>", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := hostedActionableFixture(t)
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, hfMarker(3)+"</li>", test.replacement, 1)
			got := f.extract(t)
			if got.Complete != test.complete {
				t.Fatalf("complete=%v, reason=%s", got.Complete, got.Reason)
			}
			if test.complete && (len(got.Findings) != 4 || got.Findings[2].Kind != "outside_diff" || got.Findings[2].Fingerprint != fmt.Sprintf("%024x", 3)) {
				t.Fatalf("annotation changed inventory identity: %+v", got.Findings)
			}
		})
	}
}

// CodeRabbit splits a large actionable-layout publication over several
// reviews; only the first carries the summary, which lists every inline
// comment of the whole publication (FireMUD #3445, FireController #138/#139).
func TestHostedActionableLayoutSplitPublication(t *testing.T) {
	split := func(t *testing.T) hfFixture {
		f := hostedActionableFixture(t)
		first := &f.snapshot.Reviews[0]
		first.Body = strings.Replace(first.Body, "batch=1/1", "batch=1/2", 1)
		second := *first
		second.ID, second.SubmittedAt = 402, first.SubmittedAt.Add(time.Second)
		second.Body = "<!-- coderabbit-ai-generated:v1 -->\n\n**Review continued from previous batch...**\n\n<!-- coderabbit-review-publication v1 publication=11111111-1111-1111-1111-111111111111 attempt=22222222-2222-2222-2222-222222222222 batch=2/2 -->"
		f.snapshot.Reviews = append(f.snapshot.Reviews, second)
		f.snapshot.ReviewComments[1].ReviewID = 402
		return f
	}
	if got := hfWant(t, split(t), true, 4); got.Findings[1].CommentID != 502 {
		t.Fatalf("second batch root lost: %+v", got.Findings)
	}
	t.Run("unlisted extra root", func(t *testing.T) {
		f := split(t)
		extra := f.snapshot.ReviewComments[1]
		extra.ID = 503
		f.snapshot.ReviewComments = append(f.snapshot.ReviewComments, extra)
		if got := f.extract(t); got.Complete {
			t.Fatal("root missing from the summary list completed")
		}
	})
	t.Run("missing second batch", func(t *testing.T) {
		f := split(t)
		f.snapshot.Reviews = f.snapshot.Reviews[:1]
		if got := f.extract(t); got.Complete {
			t.Fatal("missing batch completed")
		}
	})
}
