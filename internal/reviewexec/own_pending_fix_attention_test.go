package reviewexec

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The PR's own accepted findings stay visible to single-PR waits after
// finalization, until each has fix evidence; rejected findings never count.
func TestOwnPendingFixesReachSinglePRWatchUntilFixed(t *testing.T) {
	f, a, evidence := adjudicationFixture(t, 3, false)
	var err error
	if _, err = f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "completed", "capture_settled", ""); err != nil {
		t.Fatal(err)
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	for i, disposition := range []string{"accepted", "rejected", "accepted"} {
		if _, err = f.e.DecideReviewFinding(t.Context(), scope, "own-decide-"+disposition+string(rune('a'+i)), evidence, FindingDecisionRequest{ExpectedRevision: adjudicationRevision(int64(i)), Finding: int64(i), Disposition: disposition, Reason: "Verified"}); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	f.e.Register(mux)
	watch := func(query string, optIn bool) ReviewWatchResult {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+attemptProject+"/reviews/watch?"+query, nil)
		r.Header.Set("Authorization", "Bearer "+f.reader)
		if optIn {
			r.Header.Set(ownPendingFixesHeader, "1")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var v ReviewWatchResult
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("watch: %d %s", w.Code, w.Body.String())
		}
		if !optIn && strings.Contains(w.Body.String(), "own_pending_fix") {
			t.Fatalf("watch without opt-in changed shape: %s", w.Body.String())
		}
		return v
	}
	got := watch("pull_number=2", true)
	if got.OwnPendingFixes != 2 || len(got.OwnPendingFixItems) != 2 || got.OwnPendingFixItems[0] != (OwnPendingFix{evidence, 0}) || got.OwnPendingFixItems[1] != (OwnPendingFix{evidence, 2}) {
		t.Fatalf("own pending fixes: %+v", got)
	}
	for _, c := range []struct {
		query string
		optIn bool
	}{{"pull_number=2", false}, {"pull_number=4", true}, {"", true}} {
		if v := watch(c.query, c.optIn); v.OwnPendingFixes != 0 || v.OwnPendingFixItems != nil {
			t.Fatalf("watch %q opt-in %v must omit own fixes: %+v", c.query, c.optIn, v)
		}
	}
	if _, err = f.e.RecordFindingFix(t.Context(), scope, "own-fix-0", evidence, FindingFixRequest{ExpectedRevision: adjudicationRevision(3), Finding: 0, ExpectedSHA: adjudicationSHA(""), FixSHA: strings.Repeat("f", 40), ProofNote: "Focused proof passed"}); err != nil {
		t.Fatal(err)
	}
	if got = watch("pull_number=2", true); got.OwnPendingFixes != 1 || len(got.OwnPendingFixItems) != 1 || got.OwnPendingFixItems[0].Finding != 2 {
		t.Fatalf("after one fix: %+v", got)
	}
	// The CI watch shares this reader for each target PR.
	counts := f.e.readOwnPendingFixAttention(t.Context(), evidenceReadScope(t, f, attemptProject, f.reader), []int64{2, 4})
	if len(counts) != 1 || counts[2].count != 1 {
		t.Fatalf("batch read: %+v", counts)
	}
}
