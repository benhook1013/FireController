package reviewexec

import (
	"reflect"
	"testing"
	"time"
)

func TestEndedCLIWithoutChangedFileProofKeepsOriginalEvidenceUncredited(t *testing.T) {
	for _, historical := range []bool{false, true} {
		name := "direct"
		if historical {
			name = "retained"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f, a, evidence := cliPublicationFixture(t, 1, "uncertain")
			if err := f.e.RecordCLIProcessExit(ctx, a.ProjectID, a.ID, time.Now()); err != nil {
				t.Fatal(err)
			}
			roundBefore := roundRead(t, f, a.Anchor.PullNumber, "cli")
			var settled Attempt
			var err error
			if historical {
				a, err = f.e.Advance(ctx, a.ProjectID, a.ID, a.Revision, "uncertain", "source_unavailable", "")
				if err != nil {
					t.Fatal(err)
				}
				pending, err := f.e.RestartedCLIAttempts(ctx, "test-capability", "")
				if err != nil || len(pending) != 1 || pending[0].AttemptID != a.ID || !pending[0].HasEvidence {
					t.Fatal("the originally retained attempt must be selected without a restart", pending, err)
				}
				settled, err = f.e.SettleRestartedCLI(ctx, pending[0])
			} else {
				settled, err = f.e.Advance(ctx, a.ProjectID, a.ID, a.Revision, "failed", CLICoverageProofUnavailable, "")
			}
			if err != nil || settled.ID != a.ID || settled.State != "failed" {
				t.Fatal("the original attempt was not settled", settled, err)
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_operations WHERE attempt_id=? AND state='failed' AND reason=?`, a.ID, CLICoverageProofUnavailable) != 1 ||
				attemptCount(t, f.store, `SELECT count(*) FROM review_execution_attempts WHERE operation_id=?`, a.OperationID) != 1 ||
				attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, a.ID) != 0 ||
				attemptCount(t, f.store, `SELECT count(*) FROM review_comparison_proofs WHERE operation_id=? AND state='ready'`, a.OperationID) != 0 ||
				attemptCount(t, f.store, `SELECT count(*) FROM review_round_completions`) != 0 ||
				!reflect.DeepEqual(roundBefore, roundRead(t, f, a.Anchor.PullNumber, "cli")) {
				t.Fatal("settlement added coverage, used a round, retained a reservation, or launched another attempt")
			}
			got, err := f.e.ReadReviewEvidence(ctx, evidenceReadScope(t, f, a.ProjectID, f.reader), evidence.ID)
			if err != nil || !reflect.DeepEqual(got, evidence) {
				t.Fatal("original capture reference or finding changed", got, err)
			}
		})
	}
}
