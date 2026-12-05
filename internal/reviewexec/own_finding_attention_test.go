package reviewexec

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The PR's own findings stay visible to single-PR waits while undecided
// (including before any adjudication row exists) and, once accepted, after
// finalization until each has fix evidence; rejected findings never count.
func TestOwnFindingAttentionReachesSinglePRWatchUntilDecidedAndFixed(t *testing.T) {
	f, a, evidence := adjudicationFixture(t, 3, false)
	var err error
	if _, err = f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "completed", "capture_settled", ""); err != nil {
		t.Fatal(err)
	}
	scope := f.scope(t, attemptProject, f.writer, false)
	mux := http.NewServeMux()
	f.e.Register(mux)
	watch := func(query string, optIn bool) ReviewWatchResult {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+attemptProject+"/reviews/watch?"+query, nil)
		r.Header.Set("Authorization", "Bearer "+f.reader)
		if optIn {
			r.Header.Set(ownPendingFixesHeader, "1")
			r.Header.Set(ownUndecidedFindingsHeader, "1")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var v ReviewWatchResult
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("watch: %d %s", w.Code, w.Body.String())
		}
		if !optIn && strings.Contains(w.Body.String(), "own_") {
			t.Fatalf("watch without opt-in changed shape: %s", w.Body.String())
		}
		return v
	}
	if got := watch("pull_number=2", true); got.OwnUndecidedFindings != 3 || len(got.OwnUndecidedItems) != 3 || got.OwnUndecidedItems[2] != (OwnFindingRef{evidence, 2}) || got.OwnPendingFixes != 0 {
		t.Fatalf("before any decision: %+v", got)
	}
	if _, err = f.e.DecideReviewFinding(t.Context(), scope, "own-decide-first", evidence, FindingDecisionRequest{ExpectedRevision: adjudicationRevision(0), Finding: 0, Disposition: "accepted", Reason: "Verified"}); err != nil {
		t.Fatal(err)
	}
	if got := watch("pull_number=2", true); got.OwnUndecidedFindings != 2 || got.OwnUndecidedItems[0].Finding != 1 || got.OwnPendingFixes != 1 {
		t.Fatalf("after one decision: %+v", got)
	}
	for i, disposition := range []string{"rejected", "accepted"} {
		if _, err = f.e.DecideReviewFinding(t.Context(), scope, "own-decide-"+disposition, evidence, FindingDecisionRequest{ExpectedRevision: adjudicationRevision(int64(i + 1)), Finding: int64(i + 1), Disposition: disposition, Reason: "Verified"}); err != nil {
			t.Fatal(err)
		}
	}
	got := watch("pull_number=2", true)
	if got.OwnUndecidedFindings != 0 || got.OwnUndecidedItems != nil || got.OwnPendingFixes != 2 || len(got.OwnPendingFixItems) != 2 || got.OwnPendingFixItems[0] != (OwnFindingRef{evidence, 0}) || got.OwnPendingFixItems[1] != (OwnFindingRef{evidence, 2}) {
		t.Fatalf("own pending fixes: %+v", got)
	}
	for _, c := range []struct {
		query string
		optIn bool
	}{{"pull_number=2", false}, {"pull_number=4", true}, {"", true}} {
		if v := watch(c.query, c.optIn); v.OwnPendingFixes != 0 || v.OwnPendingFixItems != nil || v.OwnUndecidedFindings != 0 {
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
	fixes, undecided := f.e.readOwnFindingAttention(t.Context(), evidenceReadScope(t, f, attemptProject, f.reader), []int64{2, 4})
	if len(fixes) != 1 || fixes[2].count != 1 || len(undecided) != 0 {
		t.Fatalf("batch read: %+v %+v", fixes, undecided)
	}
}
