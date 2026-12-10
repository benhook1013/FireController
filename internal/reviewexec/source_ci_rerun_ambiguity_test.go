package reviewexec

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/reviewprovider"
)

func TestRetainedSourceCIProjectsLegacyGreenAsAmbiguousAfterOverlappingRerun(t *testing.T) {
	target := reviewprovider.CITarget{
		RepositoryID: 801,
		Repository:   "owner/repo",
		PullNumber:   2,
		HeadSHA:      strings.Repeat("a", 40),
		BaseSHA:      strings.Repeat("b", 40),
		BaseRef:      "main",
	}
	legacy := sourceCIAppStatusObservation(target, "success", false)
	rerun := legacy.Actions.Runs[0]
	rerun.ID, rerun.CheckSuiteID, rerun.RunNumber, rerun.RunAttempt = 70, 89, 11, 2
	rerun.CreatedAt = rerun.CreatedAt.Add(-time.Hour)
	rerun.Conclusion = "failure"
	legacy.Actions.Runs = append(legacy.Actions.Runs, rerun)
	source := SourceObservation{
		RepositoryID: target.RepositoryID, RepositoryName: target.Repository, PullNumber: target.PullNumber,
		HeadSHA: target.HeadSHA, BaseSHA: target.BaseSHA, BaseRef: target.BaseRef,
		ObservedAt: legacy.StartedAt.Format(time.RFC3339Nano),
	}
	if validSourceCI(legacy, source) || !validSourceCIWithRetainedAssessment(legacy, source, true) {
		t.Fatal("canonical legacy green was not retained strictly as historical evidence")
	}

	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	r := sourceRefresh{State: "completed", IncludeCI: true, Observation: &source}
	if err := decodeSourceCI(string(raw), &r); err != nil {
		t.Fatal(err)
	}
	if r.CI == nil || r.CI.State != "unproven" || r.CI.Reason != "ci_later_rerun_unproven" ||
		r.CI.Required != 1 || r.CI.Satisfied != 0 || r.CI.Unproven != 1 || sourceCIQueueState(r.CI.State) != "unknown" {
		t.Fatalf("retained result remained green: %+v", r.CI)
	}
	if legacy.State != "satisfied" || !validSourceCI(*r.ciObservation, source) {
		t.Fatal("read changed historical input or created an invalid current projection")
	}

	legacy.Assessment.Checks[0].RunID++
	bad, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeSourceCI(string(bad), &r); err == nil {
		t.Fatal("an arbitrary legacy assessment was accepted as retained evidence")
	}
}
