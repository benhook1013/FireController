package jobs_test

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestUnifiedProgressReplaysLegacyNullOptionalFields(t *testing.T) {
	tests := []struct {
		name                       string
		first, retry               map[string]any
		historicalFingerprintInput string
	}{
		{"title", map[string]any{"brief": "legacy edit"}, map[string]any{"brief": "legacy edit", "title": nil}, `{"Request":{"expected_revision":1,"title":null,"brief":"legacy edit","worker_id":null,"status":null},"Worker":""}`},
		{"brief-worker-status", map[string]any{"title": "legacy edit"}, map[string]any{"title": "legacy edit", "brief": nil, "worker_id": nil, "status": nil}, `{"Request":{"expected_revision":2,"title":"legacy edit","brief":null,"worker_id":null,"status":null},"Worker":""}`},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, _, token, _, base := progressFixture(t)
			if i == 1 {
				progressOK(t, a.call("PATCH", base, token, "seed-revision-two", map[string]any{"expected_revision": 1, "brief": "seed revision two"}), 200)
			}
			key := "legacy-optional-" + tc.name
			tc.first["expected_revision"] = i + 1
			tc.retry["expected_revision"] = i + 1
			first := a.call("PATCH", base, token, key, tc.first)
			progressOK(t, first, 200)
			// The new decoder must preserve the pre-progress receipt fingerprint,
			// not merely generate matching hashes for two new requests.
			var fingerprint string
			if err := a.store.DB().QueryRow(`SELECT fingerprint FROM receipts WHERE operation='jobs.edit' AND key=?`, key).Scan(&fingerprint); err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprintf("%x", sha256.Sum256([]byte(tc.historicalFingerprintInput))); fingerprint != want {
				t.Fatalf("stored fingerprint %s does not match historical fingerprint %s", fingerprint, want)
			}
			lostReplyRetry := a.call("PATCH", base, token, key, tc.retry)
			progressOK(t, lostReplyRetry, 200)
			if first.Body.String() != lostReplyRetry.Body.String() {
				t.Fatal("legacy null retry did not recover the original receipt")
			}
			tc.retry["progress"] = nil
			progressOK(t, a.call("PATCH", base, token, key, tc.retry), 400)
		})
	}
}
func TestUnifiedEditRejectsEmptyProgressWithoutMutatingSiblingFields(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	progressOK(t, a.call("PATCH", base, token, "seed-clearable-progress", map[string]any{
		"expected_revision": 1, "progress": map[string]any{"summary": "Original summary", "evidence": []string{"ref-one"}},
	}), 200)
	original := readWorking(t, a, base, token)
	for i, fields := range []map[string]any{
		{"expected_revision": 2, "progress": map[string]any{}},
		{"expected_revision": 2, "progress": map[string]any{}, "title": "not written"},
	} {
		rejected := a.call("PATCH", base, token, fmt.Sprintf("empty-progress-%d", i), fields)
		progressOK(t, rejected, 400)
		if !strings.Contains(rejected.Body.String(), "empty_edit") {
			t.Fatalf("unexpected empty progress error: %s", rejected.Body.String())
		}
		if current := readWorking(t, a, base, token); current.Revision != original.Revision || current.Title != original.Title {
			t.Fatal("empty progress changed the job revision or title")
		}
	}
	// Explicit empty fields actually clear stored values.
	progressOK(t, a.call("PATCH", base, token, "clear-explicit-progress", map[string]any{
		"expected_revision": 2, "progress": map[string]any{"summary": "", "evidence": []string{}},
	}), 200)
	current := readWorking(t, a, base, token)
	if current.Revision != 3 || current.Progress.Summary != "" || current.Progress.Evidence == nil || len(current.Progress.Evidence) != 0 {
		t.Fatal("explicit empty values did not clear stored progress")
	}
}

func TestRetainedJobProgressHistoryBudgetsEncodedContinuation(t *testing.T) {
	a, _, token, _, base := progressFixture(t)
	const records = 43
	const responseLimit = 4 << 20
	// HTML escaping expands these legal 16 KiB records to about 96 KiB
	// each on the wire. The distinct suffix makes every PATCH an update.
	summary := strings.Repeat("<", 8<<10)
	nextFor := func(i int) string { return strings.Repeat(">", (8<<10)-2) + fmt.Sprintf("%02d", i) }
	appendProgress := func(i int) {
		t.Helper()
		progressOK(t, a.call("PATCH", base, token, fmt.Sprintf("escaped-progress-%d", i), map[string]any{
			"expected_revision": i, "progress": map[string]any{"summary": summary, "next": nextFor(i)},
		}), 200)
	}
	for i := 1; i <= records; i++ {
		appendProgress(i)
	}
	path := base + "/progress/history?limit=43"
	want := records
	cursor := ""
	for pageNumber := 1; ; pageNumber++ {
		if pageNumber > 2 {
			t.Fatal("expected exactly two pages")
		}
		r := a.call("GET", path+"&cursor="+url.QueryEscape(cursor), token, "", nil)
		progressOK(t, r, 200)
		if r.Body.Len() > responseLimit {
			t.Fatalf("encoded page %d has %d bytes", pageNumber, r.Body.Len())
		}
		var page struct {
			Items []struct {
				Sequence int64           `json:"sequence"`
				Progress workingProgress `json:"progress"`
			} `json:"items"`
			HasMore bool   `json:"has_more"`
			Cursor  string `json:"cursor"`
		}
		decodeResponse(t, r, &page)
		if len(page.Items) == 0 || page.HasMore != (page.Cursor != "") {
			t.Fatalf("page %d did not advance with a usable continuation", pageNumber)
		}
		for _, item := range page.Items {
			if item.Sequence != int64(want) || item.Progress.Summary != summary || item.Progress.Next != nextFor(want) {
				t.Fatalf("expected intact sequence %d, got %d", want, item.Sequence)
			}
			want--
		}
		if pageNumber == 1 {
			if !page.HasMore || want != 1 {
				t.Fatalf("expected maximal first page with one record remaining, got %d items and has_more=%t", len(page.Items), page.HasMore)
			}
			// A later append must not replace or duplicate rows in a live
			// continuation: the cursor anchors to the last emitted row.
			appendProgress(records + 1)
		}
		if !page.HasMore {
			if want != 0 {
				t.Fatalf("pagination skipped %d records", want)
			}
			break
		}
		cursor = page.Cursor
	}
}
