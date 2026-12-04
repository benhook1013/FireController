package reviewexec

import (
	"context"
	"github.com/benhook1013/FireController/internal/core"
	"reflect"
	"strings"
	"testing"
)

func TestSourceRefusalMetadataFailureRollsBackTheHeldTransition(t *testing.T) {
	f := supervisorFixture(t)
	a := f.start(t, attemptProject, f.enqueue(t, attemptProject, "refusal-rollback", "cli", 2, 1))
	if _, err := f.store.DB().Exec(`CREATE TRIGGER reject_source_refusal BEFORE INSERT ON review_execution_transitions WHEN NEW.source_refusal_json<>'null' BEGIN SELECT RAISE(ABORT,'controlled diagnostic storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	before := attemptState(t, f, a)
	want := &SourceRefusal{4, 6, strings.Repeat("a", 40), strings.Repeat("b", 40), "", ""}
	if _, err := f.e.advanceWithSourceRefusal(t.Context(), attemptProject, a.ID, a.Revision, "held", "predecessor_parent_moved", "", want); err == nil {
		t.Fatal("storage failure was ignored")
	}
	if attemptState(t, f, a) != before {
		t.Fatal("partial hold or reservation release survived a failed diagnostic write")
	}
}

func TestSourceRefusalSupervisorWritesValidRetainedSnapshot(t *testing.T) {
	for _, channel := range []string{"cli", "hosted"} {
		t.Run(channel, func(t *testing.T) {
			f := supervisorFixture(t)
			queued := f.enqueue(t, attemptProject, "retained-ancestor-refusal", channel, 2, 1)
			want := &SourceRefusal{4, 6, strings.Repeat("c", 40), strings.Repeat("d", 40), "", ""}
			driver := &controlledDriver{prepare: func(context.Context, Operation, Configuration, Attempt) (Preparation, error) {
				return Preparation{}, &core.Error{Code: "review_held", Details: map[string]string{
					"reason": "predecessor_parent_moved", "pull_number": "4", "parent_pull_number": "6", "observed_base_sha": want.ObservedBaseSHA, "expected_parent_sha": want.ExpectedParentSHA}}
			}}
			if err := f.e.processNext(t.Context(), map[string]Driver{"test-capability": driver}); err != nil {
				t.Fatal(err)
			}
			if driver.calls.Load() != 0 || driver.prepares.Load() != 1 {
				t.Fatal("refusal did not stop provider work")
			}
			tx, err := f.store.DB().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			operation, err := readOperation(t.Context(), tx, attemptProject, queued.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := readSourceRefusal(t.Context(), tx, operation)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("retained refusal = %+v, err = %v", got, err)
			}
			if err := ValidateSourceRefusalsSnapshot(t.Context(), tx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
