package reviewruntime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/reviewprocess"
	"github.com/benhook1013/FireController/internal/reviewworkspace"
)

func TestCLITrustedExitBindingUsesRunnerExitProof(t *testing.T) {
	for _, prove := range []bool{true, false} {
		name := "proved"
		if !prove {
			name = "unproved"
		}
		t.Run(name, func(t *testing.T) {
			f := newCLIDriverFixture(t)
			operation, attempt := f.prepareAdmit(t, 2, 1, "native-exit-binding")
			if !prove {
				runner := f.driver.review
				f.driver.review = func(ctx context.Context, workspace reviewworkspace.Workspace) (reviewprocess.Capture, error) {
					capture, err := runner(ctx, workspace)
					capture.Exited = false
					return capture, err
				}
			}
			beforeDispatch := time.Now().UTC()
			result, err := f.driver.Dispatch(t.Context(), operation, attempt, nil)
			wantState, wantReason := "completed", "capture_retained"
			if !prove {
				wantState, wantReason = "uncertain", "process_exit_unproven"
			}
			if err != nil || result.State != wantState || result.Reason != wantReason {
				t.Fatal(result, err)
			}
			var body string
			if err := f.store.DB().QueryRowContext(t.Context(), `SELECT body_json FROM review_activity_evidence WHERE project_id=? AND attempt_id=?`, operation.ProjectID, attempt.ID).Scan(&body); err != nil {
				t.Fatal(err)
			}
			var evidence reviewexec.ActivityEvidence
			if err := json.Unmarshal([]byte(body), &evidence); err != nil {
				t.Fatal(err)
			}
			at, err := time.Parse(time.RFC3339Nano, evidence.ProcessStartedAt)
			if err != nil || at.Before(beforeDispatch) || at.After(time.Now()) || evidence.ObservedAt != evidence.ProcessStartedAt ||
				evidence.Kind != "cli_process_spawned" || evidence.AttemptID != attempt.ID || evidence.HeadSHA != f.headSHA {
				t.Fatalf("spawn diagnostic is not bound to confirmed runner start: %+v %v", evidence, err)
			}
			var ended string
			if err := f.store.DB().QueryRowContext(t.Context(), `SELECT execution_ended_at FROM review_execution_reservations WHERE attempt_id=?`, attempt.ID).Scan(&ended); err != nil {
				t.Fatal(err)
			}
			if (ended != "") != prove {
				t.Fatalf("exit marker does not match runner proof: %q", ended)
			}
			record, _, err := f.driver.captures.Read(t.Context(), attempt.ID)
			if err != nil || !record.Capture.Started || record.Capture.Exited != prove {
				t.Fatalf("retained capture proof changed: %+v %v", record.Capture, err)
			}
		})
	}
}
