package reviewexec

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func TestLifecycleCIFailureRetainsSafeStageAndCooldown(t *testing.T) {
	for _, tc := range []struct {
		name, stage, code, reason string
		status                    int
		local                     error
		retry                     int64
		cooldown                  time.Duration
	}{
		{"invalid", "head_results", "provider_invalid_response", "ci_provider_invalid_response_head_results", 200, nil, 0, 0},
		{"timeout", "attempt", "provider_unavailable", "ci_provider_timeout_attempt", 408, nil, 0, 0},
		{"local_timeout", "attempt", "controller_timeout", "ci_collection_deadline_attempt", 0, context.DeadlineExceeded, 0, 0},
		{"local_canceled", "attempt", "controller_canceled", "ci_collection_canceled_attempt", 0, context.Canceled, 0, 0},
		{"server", "actions", "provider_unavailable", "ci_provider_server_error_actions", 503, nil, 0, 30 * time.Second},
		{"rate", "actions", "provider_rate_limited", "ci_provider_rate_limited_actions", 429, nil, 120, 2 * time.Minute},
		{"unknown_stage", "PRIVATE_PROVIDER_URL", "provider_invalid_response", "ci_provider_invalid_response", 200, nil, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, clock := lifecycleFixture(t)
			f.e.lifecycleMu.Lock()
			f.e.lifecycleSchedule = s
			f.e.lifecycleMu.Unlock()
			f.e.lifecycleRunning.Store(true)
			t.Cleanup(func() { f.e.lifecycleRunning.Store(false) })
			r := &sourceCITestReader{refreshTestReader: refreshTestReader{pull: func(context.Context, string, int64) (reviewprovider.Pull, error) {
				return lifecyclePull(2), nil
			}}, ci: func(_ context.Context, target reviewprovider.CITarget) (reviewprovider.CIObservation, error) {
				// An accompanying partial result is never evidence after failure.
				cause := tc.local
				if cause == nil {
					cause = &reviewprovider.Error{Code: tc.code, Status: tc.status, RetryAfterSeconds: tc.retry, Message: "PRIVATE_PROVIDER_MESSAGE"}
				}
				return sourceCITestObservation(target, "failed"), sourceCIStageFailure{stage: tc.stage, cause: cause}
			}}
			lifecycleTick(t, f, s, r)
			pull := lifecycleRead(t, f)
			// A periodic read that fails keeps the stored same-comparison verdict;
			// the CI error below marks it stale.
			if pull.CIState != "success" || pull.Mergeability != "mergeable" || r.ciCalls.Load() != 1 {
				t.Fatal("failed CI adopted partial result or lost the stored verdict", pull, r.ciCalls.Load())
			}
			_, health, err := f.e.ObservationHealth(t.Context(), attemptProject, []reviews.PullSummary{pull})
			if err != nil || health[2].CIError != tc.reason || health[2].CICheckedAt != observationTime(clock.Now()) || health[2].LastSuccessAt != observationTime(clock.Now()) {
				t.Fatal("safe CI stage missing from automatic observation", health, err)
			}
			if tc.local != nil && health[2].Error != tc.code {
				t.Fatal("local interruption lost its per-PR status", health[2])
			}
			body, err := json.Marshal(health)
			if err != nil || strings.Contains(string(body), "PRIVATE") {
				t.Fatal("private diagnostic leaked", string(body), err)
			}
			for _, account := range s.accounts {
				if tc.cooldown == 0 {
					if !account.until.IsZero() || account.lastErrorCode != "" {
						t.Fatal("invalid inventory blocked the account", account)
					}
				} else if account.until != clock.Now().Add(tc.cooldown) || account.lastErrorCode != tc.code {
					t.Fatal("CI diagnostic changed shared cooldown", account)
				}
			}
			before := attemptCount(t, f.store, `SELECT count(*) FROM review_snapshots`)
			for range 2 {
				if _, _, err := f.e.ObservationHealth(t.Context(), attemptProject, []reviews.PullSummary{pull}); err != nil {
					t.Fatal(err)
				}
			}
			if r.ciCalls.Load() != 1 || attemptCount(t, f.store, `SELECT count(*) FROM review_snapshots`) != before {
				t.Fatal("diagnostic read recollected or changed retained facts")
			}
			for _, table := range []string{"review_operations", "review_execution_attempts", "review_source_refreshes"} {
				if attemptCount(t, f.store, "SELECT count(*) FROM "+table) != 0 {
					t.Fatal("diagnostic created an action", table)
				}
			}
		})
	}
}

func TestLifecycleLocalFailureLeavesPeerAndRealCooldownAlone(t *testing.T) {
	now := time.Now()
	s := newLifecycleSchedule(LifecycleSyncOptions{Now: func() time.Time { return now }, OpenInterval: time.Minute})
	failed := lifecycleTarget{project: "one", number: 1, account: "shared", lane: lifecycleEnrichment}
	peer := lifecycleTarget{project: "two", number: 2, account: failed.account, lane: lifecycleEnrichment}
	s.finish(failed, "open", "", false, false, context.DeadlineExceeded)
	if due := s.due[lifecycleKey{failed.project, failed.number}]; due.enrichmentError != "controller_timeout" || !s.accounts[peer.account].until.IsZero() {
		t.Fatal("local timeout failed to stay on its own PR", due, s.accounts[peer.account])
	}
	s.finish(failed, "open", "", true, true, nil)
	failed.ciOnly = true
	s.finish(failed, "open", "", true, true, context.DeadlineExceeded)
	if due := s.due[lifecycleKey{failed.project, failed.number}]; due.enrichmentError != "controller_timeout" {
		t.Fatal("hint-only timeout was hidden", due)
	}
	s.finish(peer, "open", "", false, false, &reviewprovider.Error{Code: "provider_rate_limited", Status: 429, RetryAfterSeconds: 120})
	cooldown := s.accounts[peer.account]
	now = now.Add(time.Second)
	s.finish(failed, "open", "", false, false, context.Canceled)
	if got := s.accounts[peer.account]; cooldown.until.IsZero() || got != cooldown {
		t.Fatal("local cancellation changed the genuine GitHub cooldown", cooldown, got)
	}
}
