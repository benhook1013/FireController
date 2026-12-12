package reviewexec

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func publishPRDebtStatus(t *testing.T, f *attemptFixture, n int64, head, title, ci string, draft bool) {
	t.Helper()
	p := lifecyclePull(n)
	publishPRDebtPull(t, f, reviews.PullInput{Number: n, Title: title, HeadSHA: head, BaseSHA: p.BaseSHA, BaseRef: p.BaseRef, State: p.State, IsDraft: &draft}, ci)
}

func publishPRDebtPull(t *testing.T, f *attemptFixture, p reviews.PullInput, ci string) {
	t.Helper()
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		pins, err := reviews.PinSourceMetadata(ctx, tx, attemptProject, []int64{p.Number})
		if err != nil {
			return err
		}
		_, err = reviews.PublishSourceStatus(ctx, tx, core.Scope{ProjectID: attemptProject, PrincipalID: "service-lifecycle-sync"}, 801, pins, []reviews.SourceStatus{{Pull: p, CIState: ci}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func readPRDebt(t *testing.T, f *attemptFixture, n int64) PRActionableDebt {
	t.Helper()
	var got PRActionableDebt
	if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		got, err = ReadPRActionableDebt(ctx, tx, attemptProject, n)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPRActionableDebtUsesTrustedFailureOnsetAndExactHead(t *testing.T) {
	f := attemptProjectionFixture(t, true)
	head := strings.Repeat("a", 40)
	publishPRDebtStatus(t, f, 2, head, "Initial check", "pending", false)
	publishPRDebtStatus(t, f, 2, head, "Failure", "failure", false)
	first := readPRDebt(t, f, 2)
	if !first.Open || !first.DraftKnown || first.Draft || first.Paused || !first.CIComplete || first.CIFailureSince.IsZero() || first.HeadSHA != head {
		t.Fatalf("first exact failure not witnessed: %+v", first)
	}
	publishPRDebtStatus(t, f, 2, head, "Title changed, CI not rechecked", "", false)
	if got := readPRDebt(t, f, 2); !got.CIFailureSince.Equal(first.CIFailureSince) {
		t.Fatalf("unrelated observation reset timer: %+v", got)
	}
	publishPRDebtStatus(t, f, 2, head, "New required run", "pending", false)
	if got := readPRDebt(t, f, 2); !got.CIComplete || !got.CIFailureSince.IsZero() {
		t.Fatalf("pending is not a failure: %+v", got)
	}
	publishPRDebtStatus(t, f, 2, head, "Second failure", "failure", false)
	if got := readPRDebt(t, f, 2); !got.CIFailureSince.After(first.CIFailureSince) {
		t.Fatalf("second episode did not get a new onset: %+v", got)
	}
	publishPRDebtStatus(t, f, 2, strings.Repeat("c", 40), "New head without CI", "", false)
	if got := readPRDebt(t, f, 2); got.CIComplete || !got.CIFailureSince.IsZero() {
		t.Fatalf("old CI carried to new head: %+v", got)
	}
	publishPRDebtStatus(t, f, 2, head, "Draft failure", "failure", true)
	if got := readPRDebt(t, f, 2); !got.DraftKnown || !got.Draft || !got.CIComplete || !got.CIFailureSince.IsZero() ||
		!got.FindingsComplete || !got.RoutesComplete || !got.UndecidedSince.IsZero() || !got.UnfixedSince.IsZero() || !got.IncomingRouteSince.IsZero() {
		t.Fatalf("draft without findings should be quiet despite red CI: %+v", got)
	}
	publishPRDebtStatus(t, f, 2, head, "Ready with failure", "failure", false)
	pause := true
	if _, err := f.e.ConfigurePullScheduling(t.Context(), f.scope(t, attemptProject, f.writer, false), "debt-pause", 2,
		PullSchedulingRequest{ExpectedRevision: adjudicationRevision(0), Paused: &pause}); err != nil {
		t.Fatal(err)
	}
	if got := readPRDebt(t, f, 2); !got.Paused || !got.CIFailureSince.IsZero() {
		t.Fatalf("paused PR supplied actionable debt: %+v", got)
	}
}

func TestPRActionableDebtKeepsFindingsAndRoutesAcrossComparisonChanges(t *testing.T) {
	f, a, evidence := routeFixture(t, 3)
	if err := reviews.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := reviews.PublishExecutionQueue(ctx, tx, core.Scope{ProjectID: attemptProject, PrincipalID: "service-lifecycle-sync"}, nil, []int64{2, 4, 6}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Advance(t.Context(), attemptProject, a.ID, a.Revision, "completed", "capture_settled", ""); err != nil {
		t.Fatal(err)
	}
	publishPRDebtStatus(t, f, 2, strings.Repeat("c", 40), "Source current head", "pending", false)
	publishPRDebtStatus(t, f, 4, strings.Repeat("d", 40), "Recipient current head", "pending", false)
	before := readPRDebt(t, f, 2)
	if !before.FindingsComplete || before.UndecidedSince.IsZero() || !before.UnfixedSince.IsZero() {
		t.Fatalf("undecided old-head finding not actionable: %+v", before)
	}
	route := routeCreate(t, f, evidence, "debt-route", routeRequest(0, 0, 4))
	acceptedScope := f.scope(t, attemptProject, f.writer, false)
	if _, err := f.e.DecideReviewFinding(t.Context(), acceptedScope, "debt-accept", evidence, FindingDecisionRequest{
		ExpectedRevision: adjudicationRevision(1), Finding: 1, Disposition: "accepted", Reason: "Verified",
	}); err != nil {
		t.Fatal(err)
	}
	source := readPRDebt(t, f, 2)
	if !source.FindingsComplete || !source.UndecidedSince.Equal(before.UndecidedSince) || source.UnfixedSince.IsZero() || !source.IncomingRouteSince.IsZero() {
		t.Fatalf("own findings and handoff weren't separated: %+v", source)
	}
	wanted, err := time.Parse(time.RFC3339Nano, routeRead(t, f, route.ID).Route.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if got := readPRDebt(t, f, 4); !got.RoutesComplete || !got.IncomingRouteSince.Equal(wanted) || !got.UndecidedSince.IsZero() {
		t.Fatalf("receiving route wrong: %+v", got)
	}
	// Draft is not a barrier to pending findings or incoming routes. Even
	// red required CI contributes nothing for a trusted draft.
	publishPRDebtStatus(t, f, 2, strings.Repeat("c", 40), "Draft with retained findings", "failure", true)
	publishPRDebtStatus(t, f, 4, strings.Repeat("d", 40), "Draft receiving a route", "failure", true)
	if got := readPRDebt(t, f, 2); !got.Draft || !got.CIComplete || !got.CIFailureSince.IsZero() ||
		!got.FindingsComplete || !got.UndecidedSince.Equal(source.UndecidedSince) || !got.UnfixedSince.Equal(source.UnfixedSince) {
		t.Fatalf("draft lost exact native findings or included CI: %+v", got)
	}
	if got := readPRDebt(t, f, 4); !got.Draft || !got.CIComplete || !got.CIFailureSince.IsZero() || !got.RoutesComplete || !got.IncomingRouteSince.Equal(wanted) {
		t.Fatalf("draft lost exact incoming route or included CI: %+v", got)
	}
	// On a parked non-draft comparison, the incoming route must still
	// contribute its original clock while the red CI axis clears.
	if _, err := f.e.Configure(t.Context(), f.scope(t, attemptProject, f.admin, true), "stack-debt-route", Configuration{
		ExpectedRevision: adjudicationRevision(2), CapabilityID: "test-capability",
		Mode: "stacked", Queue: []int64{2, 4, 6}, Channels: []string{"cli", "hosted"},
	}); err != nil {
		t.Fatal(err)
	}
	draft := false
	parentHead, childHead := strings.Repeat("c", 40), strings.Repeat("d", 40)
	publishPRDebtPull(t, f, reviews.PullInput{Number: 2, Title: "Parent pending", State: "open", HeadSHA: parentHead, BaseSHA: strings.Repeat("b", 40), BaseRef: "main",
		IsDraft: &draft, Branches: &reviews.PullBranches{HeadRepositoryID: 801, HeadRef: "parent", DeliveryRef: "main"}}, "pending")
	publishPRDebtPull(t, f, reviews.PullInput{Number: 4, Title: "Child with route", State: "open", HeadSHA: childHead, BaseSHA: parentHead, BaseRef: "parent",
		IsDraft: &draft, Branches: &reviews.PullBranches{HeadRepositoryID: 801, HeadRef: "child", DeliveryRef: "main"}}, "failure")
	if got := readPRDebt(t, f, 4); got.Draft || !got.CIComplete || !got.CIFailureSince.IsZero() ||
		!got.RoutesComplete || !got.IncomingRouteSince.Equal(wanted) {
		t.Fatalf("parked CI must not hide independent review debt: %+v", got)
	}
	routeDecision(t, f, route.ID, "debt-route-accept", 1, "accepted")
	routeFix(t, f, route.ID, "debt-route-fix", 2, "", strings.Repeat("e", 40))
	if got := readPRDebt(t, f, 4); !got.RoutesComplete || !got.IncomingRouteSince.IsZero() {
		t.Fatalf("settled route still actionable: %+v", got)
	}
}

func TestPRActionableDebtSuppressesOnlyParkedStackCI(t *testing.T) {
	f := attemptProjectionFixture(t, true)
	admin := f.scope(t, attemptProject, f.admin, true)
	active := []int64{2, 4, 6, 8}
	queue := append([]int64(nil), active...)
	for n := int64(100); n < 210; n++ {
		queue = append(queue, n)
	}
	if _, err := f.e.Configure(t.Context(), admin, "stack-idle-queue", Configuration{
		ExpectedRevision: adjudicationRevision(1), CapabilityID: "test-capability",
		Mode: "stacked", Queue: queue, Channels: []string{"cli"},
	}); err != nil {
		t.Fatal(err)
	}
	// Explicitly finish ancestor review rounds; these checks isolate required
	// CI and ancestry rather than relying on the fixture's review defaults.
	for _, n := range active {
		var revision int64
		if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			r, err := readRoundControl(ctx, tx, attemptProject, n, "cli")
			revision = r.Revision
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.e.ConfigureRoundControl(t.Context(), admin, "stack-idle-close-"+strconv.FormatInt(n, 10), n, "cli", RoundControlRequest{ExpectedRevision: &revision, Action: "close"}); err != nil {
			t.Fatal(err)
		}
	}
	a, b, c, d, e := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40), strings.Repeat("e", 40)
	publish := func(n int64, head, base, headRef, baseRef, ci string) {
		t.Helper()
		draft := false
		publishPRDebtPull(t, f, reviews.PullInput{Number: n, Title: "PR", State: "open", HeadSHA: head, BaseSHA: base, BaseRef: baseRef,
			IsDraft: &draft, Branches: &reviews.PullBranches{HeadRepositoryID: 801, HeadRef: headRef, DeliveryRef: "main"}}, ci)
	}
	assertCI := func(n int64, actionable bool) {
		t.Helper()
		got := readPRDebt(t, f, n)
		if !got.Open || !got.CIComplete || (!got.CIFailureSince.IsZero()) != actionable {
			t.Fatalf("PR %d actionable CI should be %t: %+v", n, actionable, got)
		}
	}
	publish(2, a, e, "root", "main", "failure")
	publish(4, b, a, "child", "root", "success")
	publish(6, c, b, "grandchild", "child", "failure")
	publish(8, d, e, "unrelated", "main", "failure")
	// Retained merged PRs must not consume the active ancestry budget.
	for _, n := range queue[len(active):] {
		publishPRDebtPull(t, f, reviews.PullInput{Number: n, Title: "Merged", State: "merged", HeadSHA: a, BaseSHA: e, BaseRef: "main",
			Branches: &reviews.PullBranches{HeadRepositoryID: 801, HeadRef: "merged-" + strconv.FormatInt(n, 10), DeliveryRef: "main"}}, "success")
	}
	assertCI(2, true)  // The head's red CI is genuine.
	assertCI(6, false) // The direct parent looks ready, but its parent is not.
	assertCI(8, true)  // Queue order alone never hides independent work.

	publish(2, a, e, "root", "main", "success")
	assertCI(6, true) // All actual predecessors are now aligned and not blocked.
	publish(2, d, e, "root", "main", "success")
	assertCI(6, false) // The exact red comparison is based on a stale ancestor.
	publish(4, b, d, "child", "root", "success")
	assertCI(6, true) // Verified alignment restores the still-failing obligation.

	// Review execution can be independent without changing merge ancestry.
	if _, err := f.e.Configure(t.Context(), admin, "independent-idle-queue", Configuration{
		ExpectedRevision: adjudicationRevision(2), CapabilityID: "test-capability",
		Mode: "independent", Queue: queue, Channels: []string{"cli"},
	}); err != nil {
		t.Fatal(err)
	}
	publish(2, d, e, "root", "main", "failure")
	assertCI(2, true)
	assertCI(6, false)
	assertCI(8, true)

	// Too many live candidates cannot prove an unambiguous ancestor.
	for _, n := range queue[len(active):] {
		publish(n, a, e, "active-"+strconv.FormatInt(n, 10), "main", "success")
	}
	assertCI(6, true)
}
