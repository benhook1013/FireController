package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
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
		{"local_read_unavailable", true},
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

func TestAutomaticLocalReadHoldRequeuesOnlyProvenSelection(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		t.Run(channel, func(t *testing.T) {
			f := selectionFixture(t)
			ctx := t.Context()
			scope := selectionScope(t, f, attemptProject, f.writer, "write")
			zero, hosted, cli := int64(0), channel == "hosted", channel == "cli"
			if _, err := f.e.ConfigureScheduling(ctx, scope, "local-retry-enable", SchedulingRequest{ExpectedRevision: &zero, AutomaticHosted: &hosted, AutomaticCLI: &cli}); err != nil {
				t.Fatal(err)
			}
			reader := &refreshTestReader{}
			generated, err := f.e.coordinateAutomaticHosted(ctx, map[string]TargetReader{"test-capability": reader})
			if err != nil || !generated {
				t.Fatalf("initial selection: %t %v", generated, err)
			}
			var id, basis string
			if err := f.store.DB().QueryRowContext(ctx, "SELECT selection_id,basis_sha256 FROM review_automatic_selections WHERE project_id=?", attemptProject).Scan(&id, &basis); err != nil {
				t.Fatal(err)
			}
			runWrite := func(fn func(context.Context, *sql.Tx, Run) error) {
				t.Helper()
				if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
					r, err := readRun(ctx, tx, attemptProject, id)
					if err != nil {
						return err
					}
					return fn(ctx, tx, r)
				}); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			hold := func(wantRevision int64) {
				runWrite(func(ctx context.Context, tx *sql.Tx, r Run) error {
					if r.State != "queued" || r.Revision != wantRevision-2 || r.OperationID != "" {
						t.Fatalf("wanted original queued selection, got %+v", r)
					}
					if err := updateRunAt(ctx, tx, r, "selecting", "", "", now); err != nil {
						return err
					}
					r.State, r.Revision = "selecting", r.Revision+1
					return updateRunAt(ctx, tx, r, "held", "local_read_unavailable", "", now)
				})
			}
			check := func(basis string, at time.Time, want bool) {
				t.Helper()
				runWrite(func(ctx context.Context, tx *sql.Tx, _ Run) error {
					got, err := f.e.retryAutomaticSourceChannelTx(ctx, tx, attemptProject, basis, 1, at, channel)
					if err == nil && got != want {
						t.Errorf("requeued=%t, want %t", got, want)
					}
					return err
				})
			}

			hold(3)
			runWrite(func(ctx context.Context, tx *sql.Tx, _ Run) error {
				if _, err := tx.ExecContext(ctx, "SAVEPOINT lost_hold"); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "DELETE FROM events WHERE project_id=? AND resource_id=? AND revision=3 AND event_type='review.selection_updated'", attemptProject, id); err != nil {
					return err
				}
				requeued, err := f.e.retryAutomaticSourceChannelTx(ctx, tx, attemptProject, basis, 1, now.Add(automaticSourceRetryDelay), channel)
				if err != nil {
					return err
				}
				if requeued {
					t.Error("unproven hold was accepted")
				}
				if _, err := tx.ExecContext(ctx, "ROLLBACK TO lost_hold"); err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, "RELEASE lost_hold")
				return err
			})
			check(basis, now.Add(automaticSourceRetryDelay-time.Second), false)
			check(strings.Repeat("0", 64), now.Add(automaticSourceRetryDelay), false)
			// Reopening the engine neither resets the delay nor loses the
			// original selection identity.
			f.e, err = New(f.store, attemptCapabilities)
			if err != nil {
				t.Fatal(err)
			}
			check(basis, now.Add(automaticSourceRetryDelay), true)
			now = now.Add(automaticSourceRetryDelay)
			hold(6)
			check(basis, now.Add(automaticSourceRetryDelay), true)
			now = now.Add(automaticSourceRetryDelay)
			hold(9)
			check(basis, now.Add(automaticSourceRetryDelay), false)
			got := selectionRead(t, f, id)
			if got.State != "held" || got.Revision != 9 || got.OperationID != "" {
				t.Fatalf("retry budget or original selection not retained: %+v", got)
			}
			if n := attemptCount(t, f.store, "SELECT count(*) FROM review_operations"); n != 0 {
				t.Fatalf("retry created %d operations", n)
			}
		})
	}
}
