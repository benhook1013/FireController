package reviewprovider

import (
	"strings"
	"testing"
)

func TestHostedSubmittedAdditionalOnlyPreservesCommentExamples(t *testing.T) {
	for _, example := range []string{"```html\n<!--\n```", "~~~html\n<!--\n~~~", "<pre>\n<!--\n</pre>", "    <!--"} {
		t.Run(example, func(t *testing.T) {
			f := submittedAdditionalFixture(t)
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, "_Source: Linters/SAST tools_", example+"\n_Source: Linters/SAST tools_", 1)
			got := f.extract(t)
			if !got.Complete || len(got.Findings) != 1 {
				t.Fatalf("code example lost positive inventory: %+v", got)
			}
		})
	}
}

func TestHostedSubmittedAdditionalCountPhraseIsNotADeclaration(t *testing.T) {
	for _, prose := range []string{
		"Preserve the actionable comments posted label.",
		"Preserve the **actionable comments posted** label.",
		"Preserve the actionable comments <span>posted</span> label.",
		"<!-- **Actionable comments <span>posted</span>: 99** -->",
		"Preserve the actionable comments posted\nlabel.",
		"The summary references actionable comments posted\n\n1. Read the separate notes.",
		"Actionable comments posted by the reviewer remain unverified.",
		"Actionable comments\nposted by the reviewer remain unverified.",
		"Preserve the actionable <!-- ordinary comment -->comments posted label.",
		"<!-- Actionable comments posted: 99 -->",
		"<!-- hidden\nActionable comments posted: 99\n-->",
	} {
		t.Run(prose, func(t *testing.T) {
			f := submittedAdditionalFixture(t)
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, "_Source: Linters/SAST tools_", prose+"\n_Source: Linters/SAST tools_", 1)
			got := f.extract(t)
			if !got.Complete || len(got.Findings) != 1 || !strings.Contains(got.Findings[0].Detail, prose) {
				t.Fatalf("ordinary prose or hidden example lost positive source inventory: %+v", got)
			}
		})
	}
}

func TestHostedSubmittedAdditionalOnlyRejectsSoftWrappedActionable(t *testing.T) {
	for _, claim := range []string{"**Actionable comments <!-- note --> posted: 1**", "**Actionable comments\nposted: 1**", "**Actionable\ncomments posted: 1**", "**Actionable comments posted\n: 1**", "**Actionable\ncomments\nposted: 1**", "**Actionable comments\r\nposted: 1**"} {
		t.Run(claim, func(t *testing.T) {
			f := submittedAdditionalFixture(t)
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, "_Source: Linters/SAST tools_", claim+"\n_Source: Linters/SAST tools_", 1)
			got := f.extract(t)
			if got.Complete {
				t.Fatal("soft-wrapped actionable declaration supplied complete additional-only inventory")
			}
		})
	}
}

func TestHostedSubmittedAdditionalOnlyRejectsInlineHTMLActionableClaim(t *testing.T) {
	for _, claim := range []string{
		"**Actionable comments <span>posted</span>: 1**",
		"**Actionable comments<br>posted: 1**",
		"**Actionable** comments posted: 1",
		"Actionable&nbsp;comments posted: 1",
		"Actionable comments&thinsp;posted: 1",
		"Actionable&emsp;comments posted: 1",
		"Actionable **comments** posted: 1",
		"*Actionable* comments posted: 1",
		"Actionable comments __posted__: 1",
		"**Actionable comments</div><div>posted: 1**",
		"**Actionable com<span>ments</span> posted: 1**",
		`**Actionable comments <span title="a > b">posted</span>: 1**`,
		`**Actionable comments <span title='a > b'>posted</span>: 1**`,
		"**<span>Actionable</span> comments <em>posted</em>: 1**",
		"**Actionable comments <span class=\"label\">posted</span>: 1**",
		"**Actionable comments <span>posted</span>&colon; 1**",
		"**Actionable comments <span>posted</span>\n: 1**",
	} {
		t.Run(claim, func(t *testing.T) {
			f := submittedAdditionalFixture(t)
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, "_Source: Linters/SAST tools_", claim+"\n_Source: Linters/SAST tools_", 1)
			got := f.extract(t)
			if got.Complete || got.Publication.State == "attributed" || len(got.Findings) != 0 {
				t.Fatal("inline-decorated actionable declaration supplied complete additional-only inventory")
			}
		})
	}
}

func TestHostedSubmittedAdditionalOnlyChecksVisibleCountFormats(t *testing.T) {
	for _, tc := range []struct {
		name, text  string
		contradicts bool
	}{
		{"linked heading", "# [Actionable comments posted](https://example.invalid/review): 1", true},
		{"linked clause", "Actionable [comments](https://example.invalid/review) posted: 1", true},
		{"URL is not rendered text", "[Reference](https://example.invalid/Actionable%20comments%20posted:%201)", false},
		{"visible pre counts", "<pre>Actionable comments posted: 1</pre>", true},
		{"visible multiline pre counts", "<pre>\n    Actionable comments\n    posted: 1\n</pre>", true},
		{"ordinary pre prose", "<pre>\n    Discuss the actionable comments posted label.\n</pre>", false},
		{"hidden pre comment", "<pre><!-- Actionable comments posted: 99 --></pre>", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := submittedAdditionalFixture(t)
			f.snapshot.Reviews[0].Body = strings.Replace(f.snapshot.Reviews[0].Body, "_Source: Linters/SAST tools_", tc.text+"\n_Source: Linters/SAST tools_", 1)
			got := f.extract(t)
			if tc.contradicts {
				if got.Complete || got.Publication.State == "attributed" || len(got.Findings) != 0 {
					t.Fatal("visible actionable declaration supplied complete additional-only inventory")
				}
			} else if !got.Complete || len(got.Findings) != 1 {
				t.Fatalf("ordinary non-declaration lost positive inventory: %+v", got)
			}
		})
	}
}
