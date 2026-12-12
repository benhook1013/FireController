package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func TestSchedulingRequestRejectsExplicitNullWithFoldedKeys(t *testing.T) {
	for _, key := range []string{"automatic_cli", "AUTOMATIC_CLI", "Automatic_Cli"} {
		var r SchedulingRequest
		if err := json.Unmarshal([]byte(`{"expected_revision":1,"automatic_hosted":true,"`+key+`":null}`), &r); err == nil {
			t.Errorf("accepted explicit null for %s", key)
		}
	}
	var omitted, disabled SchedulingRequest
	if err := json.Unmarshal([]byte(`{"expected_revision":1,"automatic_hosted":true}`), &omitted); err != nil || omitted.AutomaticCLI != nil {
		t.Fatal("omission did not preserve CLI", err)
	}
	if err := json.Unmarshal([]byte(`{"expected_revision":1,"automatic_hosted":true,"AUTOMATIC_CLI":false}`), &disabled); err != nil || disabled.AutomaticCLI == nil || *disabled.AutomaticCLI {
		t.Fatal("explicit opt-out did not decode", err)
	}
}

func TestSchedulingAutomaticConflictRollsBackSelectionAndEvent(t *testing.T) {
	f := selectionFixtureWithQueue(t, []int64{2, 4})
	ctx := t.Context()
	scope := selectionScope(t, f, attemptProject, f.writer, "write")
	zero, enabled := int64(0), true
	if _, err := f.e.ConfigureScheduling(ctx, scope, "enable-hosted", SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &enabled}); err != nil {
		t.Fatal(err)
	}
	readers := map[string]TargetReader{"test-capability": &refreshTestReader{}}
	var candidate *automaticProjectPlan
	if err := f.e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		candidate, err = f.e.planAutomaticProject(ctx, tx, attemptProject, "hosted", readers)
		return err
	}); err != nil || candidate == nil {
		t.Fatal("could not plan automatic Hosted selection", err)
	}
	before := selectionCounts(t, f)
	called := false
	worked, err := f.e.acceptAutomaticProjectWithEnqueue(ctx, attemptProject, "hosted", readers, candidate, func(ctx context.Context, tx *sql.Tx, scope core.Scope, request RunRequest) (Receipt, error) {
		receipt, err := f.e.enqueueRunTx(ctx, tx, scope, request)
		called = err == nil && receipt.ID != ""
		if err != nil {
			return Receipt{}, err
		}
		return Receipt{}, conflict()
	})
	if err != nil || worked || !called || selectionCounts(t, f) != before {
		t.Fatalf("conflict published partial selection/event: worked=%v called=%v err=%v", worked, called, err)
	}
	worked, err = f.e.acceptAutomaticProject(ctx, attemptProject, "hosted", readers, candidate)
	if err != nil || !worked || attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections`) != 1 {
		t.Fatal("rollback did not leave one genuine automatic acceptance", worked, err)
	}
}

func TestFrontTreatsCoveredPausedParentAsComplete(t *testing.T) {
	f := roundFixture(t)
	roundGrant(t, f, 2, "cli", 0, 1, 1, "parent-round")
	a, id := roundCapture(t, f, 1, false)
	roundFinalize(t, f, a, id, 1, false)
	zero, paused := int64(0), true
	if _, err := f.e.ConfigurePullScheduling(t.Context(), f.scope(t, attemptProject, f.admin, true), "parent-pause", 2, PullSchedulingRequest{ExpectedRevision: &zero, Paused: &paused, Reason: "Do not start more work on the completed parent"}); err != nil {
		t.Fatal(err)
	}
	repo := reviewprovider.Repository{ID: a.Anchor.RepositoryID, FullName: a.Anchor.Repository, DefaultBranch: "main"}
	parent := SourcePlan{Repository: repo, Pull: reviewprovider.Pull{Number: 2, RepositoryID: repo.ID, State: "open", HeadSHA: a.Anchor.CandidateSHA, BaseSHA: a.Anchor.BaseSHA, BaseRef: "main"}, ParentSHA: a.Anchor.BaseSHA}
	child := SourcePlan{Repository: repo, Pull: reviewprovider.Pull{Number: 4, RepositoryID: repo.ID, State: "open", HeadSHA: strings.Repeat("3", 40), BaseSHA: parent.Pull.HeadSHA, BaseRef: "parent"}, ParentSHA: parent.Pull.HeadSHA, ParentPullNumber: 2}
	if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		target, reason, err := f.e.runFront(ctx, tx, Run{ProjectID: attemptProject, Channel: "cli"}, repo.ID, []SourcePlan{parent, child})
		if err == nil && (target != 4 || reason != "") {
			t.Errorf("covered open parent no longer satisfies dependency: target=%d reason=%q", target, reason)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
