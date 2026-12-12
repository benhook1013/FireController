package mergegate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func gateSHA(c string) string { return strings.Repeat(c, 40) }

type gateFixture struct {
	project reviewexec.MergeGateProject
	repo    reviewprovider.Repository
	pulls   []reviewprovider.MergeGatePull

	badReview int64
	badCI     int64
	badThread int64
	ciReads   []int64
	statuses  map[string]Check
}

func newGateFixture() *gateFixture {
	return &gateFixture{
		project: reviewexec.MergeGateProject{ProjectID: "project_a", RepositoryID: 1,
			Configuration:         reviewexec.Configuration{CapabilityID: "codex", Mode: "stacked", Queue: []int64{2, 1}},
			ConfigurationRevision: 1, PolicyRevision: 1},
		repo: reviewprovider.Repository{ID: 1, FullName: "o/r", DefaultBranch: "main"},
		pulls: []reviewprovider.MergeGatePull{
			{Number: 1, HeadRepositoryID: 1, HeadRef: "bottom", BaseRef: "main", HeadSHA: gateSHA("a"), BaseSHA: gateSHA("c"), MergeHint: gateSHA("d")},
			{Number: 2, HeadRepositoryID: 1, HeadRef: "top", BaseRef: "bottom", HeadSHA: gateSHA("b"), BaseSHA: gateSHA("a"), MergeHint: gateSHA("e")},
		},
		statuses: make(map[string]Check),
	}
}

func (f *gateFixture) MergeGateProject(context.Context, string) (reviewexec.MergeGateProject, error) {
	return f.project, nil
}

func (f *gateFixture) MergeGateReviewReasons(_ context.Context, _ reviewexec.MergeGateProject, plans []reviewexec.SourcePlan) ([]string, error) {
	if len(plans) != 1 || plans[0].Pull.BaseRef != "main" || plans[0].ParentPullNumber != 0 {
		return nil, errors.New("the gate must judge one front PR with no parent")
	}
	for _, plan := range plans {
		if plan.Pull.IsDraft == nil || *plan.Pull.IsDraft || plan.Pull.ChangedFiles != 3 || plan.ParentSHA != plan.Pull.BaseSHA {
			return nil, errors.New("provider plan is missing read-backed source facts")
		}
		if plan.Pull.Number == f.badReview {
			return []string{"review_rounds_pending"}, nil
		}
	}
	return nil, nil
}

func (f *gateFixture) Repository(context.Context, int64) (reviewprovider.Repository, error) {
	return f.repo, nil
}

func (f *gateFixture) OpenMergeGatePulls(context.Context, reviewprovider.Repository) ([]reviewprovider.MergeGatePull, error) {
	return slices.Clone(f.pulls), nil
}

func (f *gateFixture) Pull(_ context.Context, _ string, number int64) (reviewprovider.Pull, error) {
	p := f.pulls[number-1]
	draft := false
	return reviewprovider.Pull{
		Number: number, RepositoryID: f.repo.ID, State: "open", HeadSHA: p.HeadSHA, HeadRef: p.HeadRef,
		HeadRepositoryID: p.HeadRepositoryID, BaseSHA: p.BaseSHA, BaseRef: p.BaseRef, IsDraft: &draft, ChangedFiles: 3,
	}, nil
}

func (f *gateFixture) PullCICandidate(_ context.Context, _ string, _, number int64, head string) (reviewprovider.CICandidate, error) {
	p := f.pulls[number-1]
	return reviewprovider.CICandidate{
		State: "complete", MergeState: "verified", RepositoryID: f.repo.ID, Repository: f.repo.FullName,
		PullNumber: number, HeadSHA: head, BaseSHA: p.BaseSHA, BaseRef: p.BaseRef,
		MergeSHA: p.MergeHint, MergeBaseParentSHA: p.BaseSHA,
	}, nil
}

func (f *gateFixture) ObservePullReviewState(_ context.Context, target reviewprovider.CITarget) (reviewprovider.PullReviewObservation, error) {
	t := []reviewprovider.PullReviewThread{}
	if target.PullNumber == f.badThread {
		t = append(t, reviewprovider.PullReviewThread{ID: "outdated", Outdated: true})
	}
	return reviewprovider.PullReviewObservation{Target: target, State: "complete", PullState: "OPEN", Mergeable: "MERGEABLE",
		MergeStateStatus: "BLOCKED", Threads: t}, nil
}

func (f *gateFixture) ObserveMergeGateCI(ctx context.Context, target reviewprovider.CITarget, branch string, checks []reviewprovider.RequiredCheck, marker string) (reviewprovider.CIObservation, error) {
	f.ciReads = append(f.ciReads, target.PullNumber)
	if branch != "main" || len(checks) != 1 || checks[0].Context != "Test" || marker != CheckName {
		return reviewprovider.CIObservation{}, errors.New("incorrect native check authority")
	}
	candidate, _ := f.PullCICandidate(ctx, "", 0, target.PullNumber, target.HeadSHA)
	state := "satisfied"
	if f.badCI == target.PullNumber {
		state = "failed"
	}
	return reviewprovider.CIObservation{State: state, Target: target, Candidate: &candidate}, nil
}

func (f *gateFixture) Publish(_ context.Context, _ string, check Check) error {
	if check.OnlyExisting && f.statuses[check.SHA].ExternalID == "" {
		return nil
	}
	f.statuses[check.SHA] = check
	return nil
}

func (f *gateFixture) reconcile(t *testing.T, r *Reconciler) {
	t.Helper()
	config := Project{ID: "project_a", Repository: f.repo.FullName, RepositoryID: f.repo.ID, Branch: "main",
		NativeChecks: []reviewprovider.RequiredCheck{{Context: "Test", AppID: 1}}}
	if err := r.Reconcile(t.Context(), f, func(string) Source { return f }, f, config); err != nil {
		t.Fatal(err)
	}
}

func TestMergeGateJudgesOnlyTheFrontPROnItsOwn(t *testing.T) {
	f := newGateFixture()
	f.badCI, f.badReview = 2, 2 // The PR behind the front cannot hold it.
	path := filepath.Join(t.TempDir(), "gate.json")
	gate, err := NewReconciler(path, f.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.reconcile(t, gate)
	if !slices.Equal(f.ciReads, []int64{1}) {
		t.Fatalf("CI reads = %v, want just the front PR", f.ciReads)
	}
	if _, ok := f.statuses[gateSHA("a")]; ok || f.statuses[gateSHA("d")].Conclusion != "success" {
		t.Fatalf("expected the front exact test-merge commit to pass and no status on its head: %+v", f.statuses)
	}
	for _, sha := range []string{gateSHA("b"), gateSHA("e")} {
		if _, ok := f.statuses[sha]; ok {
			t.Fatalf("a PR not targeting the default branch got a status: %+v", f.statuses[sha])
		}
	}
	config := Project{ID: "project_a", Repository: f.repo.FullName, RepositoryID: f.repo.ID, Branch: "main",
		NativeChecks: []reviewprovider.RequiredCheck{{Context: "Test", AppID: 1}}}
	// A force-push behind the front leaves the front approval in place.
	pushed := *f
	pushed.pulls = slices.Clone(f.pulls)
	pushed.pulls[1].HeadSHA, pushed.pulls[1].MergeHint = gateSHA("f"), gateSHA("9")
	pushed.statuses = f.statuses
	if err := gate.Sweep(t.Context(), &pushed, func(string) Source { return &pushed }, &pushed, config); err != nil {
		t.Fatal(err)
	}
	if f.statuses[gateSHA("d")].Conclusion != "success" || len(gate.ledger) != 1 {
		t.Fatalf("a change behind the front revoked it: %+v", f.statuses)
	}
	// A force-push of the front itself revokes its approval at the sweep.
	pushed.pulls[0].HeadSHA, pushed.pulls[0].MergeHint = gateSHA("7"), gateSHA("8")
	pushed.pulls[1].BaseSHA = gateSHA("7")
	if err := gate.Sweep(t.Context(), &pushed, func(string) Source { return &pushed }, &pushed, config); err != nil {
		t.Fatal(err)
	}
	if f.statuses[gateSHA("d")].Conclusion != "failure" || len(gate.ledger) != 0 {
		t.Fatalf("front force-push left a stale approval: %+v", f.statuses)
	}
	f.reconcile(t, gate)
	if f.statuses[gateSHA("d")].Conclusion != "success" {
		t.Fatal("unchanged front was not re-approved")
	}
	gate, err = NewReconciler(path, f.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.badCI = 1
	f.reconcile(t, gate)
	if f.statuses[gateSHA("d")].Conclusion != "failure" || len(gate.ledger) != 0 {
		t.Fatalf("front CI failure left a former success: %+v", f.statuses[gateSHA("d")])
	}
}

func TestMergeGateHoldsFrontReviewThreadsAndUnqueued(t *testing.T) {
	for _, kind := range []string{"review", "thread", "unqueued"} {
		t.Run(kind, func(t *testing.T) {
			f := newGateFixture()
			switch kind {
			case "review":
				f.badReview = 1
			case "thread":
				f.badThread = 1
			case "unqueued":
				f.project.Configuration.Queue = []int64{2}
			}
			f.reconcile(t, &Reconciler{})
			if f.statuses[gateSHA("d")].Conclusion == "success" {
				t.Fatalf("held proof led to a success: %+v", f.statuses)
			}
		})
	}
}

type recordingPublisher struct {
	*gateFixture
	published []Check
}

func (p *recordingPublisher) Publish(ctx context.Context, repo string, check Check) error {
	p.published = append(p.published, check)
	return p.gateFixture.Publish(ctx, repo, check)
}

// A restart keeps an approval whose basis is unchanged until the first full
// pass, which re-proves it without a red blip, and still revokes it when it
// can no longer be proven.
func TestMergeGateRestartKeepsUnchangedApproval(t *testing.T) {
	f := newGateFixture()
	path := filepath.Join(t.TempDir(), "gate.json")
	gate, err := NewReconciler(path, f.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.reconcile(t, gate)
	if f.statuses[gateSHA("d")].Conclusion != "success" {
		t.Fatal("front was not approved")
	}
	config := Project{ID: "project_a", Repository: f.repo.FullName, RepositoryID: f.repo.ID, Branch: "main",
		NativeChecks: []reviewprovider.RequiredCheck{{Context: "Test", AppID: 1}}}
	restart := func() *recordingPublisher {
		t.Helper()
		gate, err = NewReconciler(path, f.repo.ID)
		if err != nil || !gate.recovered {
			t.Fatal("journal not recovered", err)
		}
		rec := &recordingPublisher{gateFixture: f}
		if err := gate.Reconcile(t.Context(), f, func(string) Source { return f }, rec, config); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	rec := restart()
	for _, check := range rec.published {
		if check.SHA == gateSHA("d") && check.Conclusion != "success" {
			t.Fatalf("restart blipped the unchanged approval: %+v", rec.published)
		}
	}
	if f.statuses[gateSHA("d")].Conclusion != "success" || len(gate.ledger) != 1 {
		t.Fatalf("restart lost the unchanged approval: %+v", f.statuses)
	}
	f.badCI = 1
	restart()
	if f.statuses[gateSHA("d")].Conclusion != "failure" || len(gate.ledger) != 0 {
		t.Fatalf("restart kept an approval it could not prove again: %+v", f.statuses[gateSHA("d")])
	}
}

// A red head left by the old head fallback is retired to pending once; heads
// without a gate status stay without one.
func TestMergeGateRetiresOldRedHeads(t *testing.T) {
	f := newGateFixture()
	old := Check{SHA: gateSHA("a"), ExternalID: fmt.Sprintf("fc-head-v1:%d:%s", f.repo.ID, gateSHA("a")), Conclusion: "failure", Summary: "old"}
	f.statuses[old.SHA] = old
	gate, err := NewReconciler(filepath.Join(t.TempDir(), "gate.json"), f.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.reconcile(t, gate)
	if got := f.statuses[old.SHA]; got.Conclusion != "" || got.Summary != headFallback {
		t.Fatalf("old red head not retired: %+v", got)
	}
}
