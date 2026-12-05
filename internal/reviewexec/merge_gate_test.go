package reviewexec

import (
	"slices"
	"strings"
	"testing"
)

func TestMergeGateRequiresSettledCoverageForEachExactComparison(t *testing.T) {
	f, attempt, evidence, plan := coverageFixture(t, 0, false)
	assessmentPolicy(t, f, 1, []string{"cli"})
	readiness := false
	plan.Pull.IsDraft = &readiness
	project, err := f.e.MergeGateProject(t.Context(), attemptProject)
	if err != nil {
		t.Fatal(err)
	}
	assertReasons := func(plans []SourcePlan, want ...string) {
		t.Helper()
		got, err := f.e.MergeGateReviewReasons(t.Context(), project, plans)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("merge gate reasons %v, want %v: %v", got, want, err)
		}
	}
	assertReasons([]SourcePlan{plan}, "review_operation_pending")
	coverageFinalize(t, f, attempt, evidence, 0)
	assertReasons([]SourcePlan{plan})

	moved := plan
	moved.Pull.HeadSHA = strings.Repeat("e", 40)
	assertReasons([]SourcePlan{moved}, "review_exact_coverage_missing")
	moved = plan
	moved.Pull.BaseSHA = strings.Repeat("f", 40)
	moved.ParentSHA = moved.Pull.BaseSHA
	assertReasons([]SourcePlan{moved}, "review_exact_coverage_missing")

	other := plan
	other.Pull.Number = 4
	assertReasons([]SourcePlan{plan, other}, "review_exact_coverage_missing")

	assessmentPolicy(t, f, 2, []string{"cli", "hosted"})
	assertReasons([]SourcePlan{plan}, "review_configuration_changed")
}
