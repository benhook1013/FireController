package reviewexec

import (
	"context"
	"database/sql"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestRetainedAutomaticSourceHoldReasonsAgreeWithLiveRetry(t *testing.T) {
	for _, tc := range []struct {
		reason string
		retry  bool
	}{
		{"selection_budget_exhausted", true},
		{"source_budget_exhausted", true},
		{"source_fetch_timeout", true},
		{"source_provider_unavailable", true},
		{"automation_authorization_changed", false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			f := newAttemptFixture(t)
			run := Run{ID: "review_selection_fixture", ProjectID: attemptProject, Channel: "cli", State: "held", Reason: tc.reason, Revision: 3}
			if transientAutomaticSourceHold(run) != tc.retry {
				t.Fatal("unexpected live hold policy")
			}
			err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				scope := core.Scope{ProjectID: run.ProjectID, PrincipalID: "exec-writer-principal"}
				for n, v := range []struct{ state, reason string }{{"selecting", ""}, {"held", tc.reason}, {"queued", ""}} {
					if err := core.AppendEvent(ctx, tx, scope, "review.selection_updated", run.ID, int64(n+2), map[string]string{"state": v.state, "reason": v.reason}); err != nil {
						return err
					}
				}
				run.Revision, run.State, run.Reason = 4, "queued", ""
				got, err := automaticSourceRetryHistory(ctx, tx, run)
				if err == nil && got != tc.retry {
					t.Errorf("retained hold classification %v, want %v", got, tc.retry)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
