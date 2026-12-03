package reviewruntime

import (
	"context"
	"testing"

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
			result, err := f.driver.Dispatch(t.Context(), operation, attempt, nil)
			if err != nil || result.State != "completed" {
				t.Fatal(result, err)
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
