package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviews"
)

func publishPRDebtStatus(t *testing.T, f *attemptFixture, n int64, head, title, ci string, draft bool) {
	t.Helper()
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		pins, err := reviews.PinSourceMetadata(ctx, tx, attemptProject, []int64{n})
		if err != nil {
			return err
		}
		p := lifecyclePull(n)
		p.Title, p.HeadSHA, p.IsDraft = title, head, &draft
		_, err = reviews.PublishSourceStatus(ctx, tx, core.Scope{ProjectID: attemptProject, PrincipalID: "service-lifecycle-sync"}, 801, pins, []reviews.SourceStatus{
			{Pull: reviews.PullInput{Number: n, Title: p.Title, HeadSHA: p.HeadSHA, BaseSHA: p.BaseSHA, BaseRef: p.BaseRef, State: p.State, IsDraft: p.IsDraft}, CIState: ci},
		})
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
	routeDecision(t, f, route.ID, "debt-route-accept", 1, "accepted")
	routeFix(t, f, route.ID, "debt-route-fix", 2, "", strings.Repeat("e", 40))
	if got := readPRDebt(t, f, 4); !got.RoutesComplete || !got.IncomingRouteSince.IsZero() {
		t.Fatalf("settled route still actionable: %+v", got)
	}
}
