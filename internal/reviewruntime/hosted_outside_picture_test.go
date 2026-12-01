package reviewruntime

import "testing"

func TestRecoverHostedOutsidePicturePreservesOriginalAttempt(t *testing.T) {
	testRecoverHostedGroupedFindingPreservesOriginalAttempt(t, "outside_diff", "Preserve the outside finding.", func(icon string) string {
		return "> [!CAUTION]\n> Some comments are outside the diff and are listed below.\n>\n> **⚠️ Outside diff range comments (1)**\n>\n> <details>\n> <summary><strong>" + icon + " Minor</strong> · Preserve source. · <code>events.go:19</code></summary><blockquote>\n>\n> `engine/events.go:19`\n> **📐 Maintainability & Code Quality** | **🟡 Minor**\n>\n> **Preserve the outside finding.**\n>\n> Keep its original source text.\n>\n> <!-- cr-comment:v1:000000000000000000000002 -->\n>\n> </blockquote></details>\n\n"
	})
}
