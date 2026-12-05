package reviewexec

import (
	"testing"
	"time"
)

func restartedEngine(t *testing.T, f *attemptFixture, restartProof bool) *Engine {
	t.Helper()
	options := []EngineOption{WithNativeProjection()}
	if restartProof {
		options = append(options, WithRestartEndsCLIProcesses())
	}
	e, err := New(f.store, attemptCapabilities, options...)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.RecoverInterrupted(t.Context()); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestRestartSettlesInterruptedCLIWithoutCredit(t *testing.T) {
	for _, outcome := range []string{"", "failed"} {
		t.Run("evidence_"+outcome, func(t *testing.T) {
			var f *attemptFixture
			var a Attempt
			if outcome == "" {
				var input ReviewEvidenceInput
				f, a, input = evidenceFixture(t, "cli", false)
				input.ExpectedAnchor.ParentSHA = input.ExpectedAnchor.BaseSHA
				var err error
				if a, err = f.e.Admit(t.Context(), attemptProject, a.ID, a.Revision, input.ExpectedAnchor, ""); err != nil {
					t.Fatal(err)
				}
			} else {
				f, a, _ = cliPublicationFixture(t, 0, outcome)
			}
			f.e = restartedEngine(t, f, true)
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=? AND execution_ended_at<>''`, a.ID) != 1 {
				t.Fatal("restart did not free execution capacity")
			}
			pending, err := f.e.RestartedCLIAttempts(t.Context(), "test-capability", "")
			if err != nil || len(pending) != 1 || pending[0].AttemptID != a.ID || pending[0].HasEvidence != (outcome != "") {
				t.Fatal("restarted attempt not listed", pending, err)
			}
			settled, err := f.e.SettleRestartedCLI(t.Context(), pending[0])
			if err != nil || settled.State != "failed" {
				t.Fatal("settlement failed", settled, err)
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, a.ID) != 0 {
				t.Fatal("PR reservation retained")
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_operations WHERE attempt_id=? AND state='failed' AND reason='cli_restart_settled'`, a.ID) != 1 {
				t.Fatal("operation not settled")
			}
			want := 0
			if outcome != "" {
				want = 1
			}
			if attemptCount(t, f.store, `SELECT count(*) FROM review_execution_evidence WHERE attempt_id=?`, a.ID) != want {
				t.Fatal("evidence changed")
			}
			if _, err := f.e.SettleRestartedCLI(t.Context(), pending[0]); err == nil {
				t.Fatal("replayed settlement accepted")
			}
		})
	}
}

func TestRestartKeepsCompletedAndUnprovenCLI(t *testing.T) {
	f, a, _ := cliPublicationFixture(t, 0, "completed")
	f.e = restartedEngine(t, f, true)
	pending, err := f.e.RestartedCLIAttempts(t.Context(), "test-capability", "")
	if err != nil || len(pending) != 0 {
		t.Fatal("complete result offered for failure settlement", pending, err)
	}
	if _, err := f.e.SettleRestartedCLI(t.Context(), RestartedCLIAttempt{ProjectID: a.ProjectID, AttemptID: a.ID, Revision: a.Revision + 1}); err == nil {
		t.Fatal("complete result settled as failed")
	}

	g, b, _ := cliPublicationFixture(t, 0, "failed")
	g.e = restartedEngine(t, g, false)
	if attemptCount(t, g.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=? AND execution_ended_at=''`, b.ID) != 1 {
		t.Fatal("capacity released without restart proof")
	}
	pending, err = g.e.RestartedCLIAttempts(t.Context(), "test-capability", "")
	if err != nil || len(pending) != 0 {
		t.Fatal("unproven restart listed", pending, err)
	}
}

// A daemon that cancelled its own dispatch records the runner's exit receipt
// before the attempt becomes supervisor-interrupted. That receipt, not the
// restart topology, lets recovery settle it without credit.
func TestRunnerExitSettlesSupervisorInterruptedCLIWithoutRestartProof(t *testing.T) {
	f, a, _ := cliPublicationFixture(t, 0, "failed")
	var err error
	if a, err = f.e.Advance(t.Context(), a.ProjectID, a.ID, a.Revision, "uncertain", "supervisor_interrupted", ""); err != nil {
		t.Fatal(err)
	}
	if pending, err := f.e.RestartedCLIAttempts(t.Context(), "test-capability", ""); err != nil || len(pending) != 0 {
		t.Fatal("unproven exit listed", pending, err)
	}
	if err := f.e.RecordCLIProcessExit(t.Context(), a.ProjectID, a.ID, recordedExit(t, f, a)); err != nil {
		t.Fatal(err)
	}
	pending, err := f.e.RestartedCLIAttempts(t.Context(), "test-capability", "")
	if err != nil || len(pending) != 1 || pending[0].AttemptID != a.ID || !pending[0].HasEvidence {
		t.Fatal("runner-proven exit not listed", pending, err)
	}
	if settled, err := f.e.SettleRestartedCLI(t.Context(), pending[0]); err != nil || settled.State != "failed" {
		t.Fatal("settlement failed", settled, err)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_operations WHERE attempt_id=? AND state='failed' AND reason='cli_restart_settled'`, a.ID) != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?`, a.ID) != 0 {
		t.Fatal("operation not settled or PR reservation retained")
	}

	// Operator-owned interruption classes keep their manual settlement path.
	g, b, _ := cliPublicationFixture(t, 0, "failed")
	if b, err = g.e.Advance(t.Context(), b.ProjectID, b.ID, b.Revision, "uncertain", "execution_interrupted", ""); err != nil {
		t.Fatal(err)
	}
	if err := g.e.RecordCLIProcessExit(t.Context(), b.ProjectID, b.ID, recordedExit(t, g, b)); err != nil {
		t.Fatal(err)
	}
	if pending, err := g.e.RestartedCLIAttempts(t.Context(), "test-capability", ""); err != nil || len(pending) != 0 {
		t.Fatal("execution_interrupted listed for automatic settlement", pending, err)
	}
}

func recordedExit(t *testing.T, f *attemptFixture, a Attempt) time.Time {
	t.Helper()
	var activeAt string
	if err := f.store.DB().QueryRow(`SELECT created_at FROM review_execution_transitions WHERE attempt_id=? AND state='active' ORDER BY revision LIMIT 1`, a.ID).Scan(&activeAt); err != nil {
		t.Fatal(err)
	}
	admitted, valid := attemptRecordedTime(activeAt)
	if !valid {
		t.Fatal("invalid fixture admission timestamp", activeAt)
	}
	ended := admitted.Add(time.Second)
	f.e.attemptNow = func() time.Time { return ended }
	return ended
}
