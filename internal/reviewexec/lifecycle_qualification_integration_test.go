//go:build cohortintegration

package reviewexec

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func TestLifecycleSuiteQualificationUsesActualCredentialAndReservation(t *testing.T) {
	testLifecycleCohortCI(t, "qualify")
}

func TestLifecycleSuiteQualificationLimitPreservesCooldownAndEvidence(t *testing.T) {
	testLifecycleCohortCI(t, "limit")
}

// testLifecycleCohortCI publishes required CI for one cohort through the
// actual provider. Mode "qualify" also qualifies suite batching once, and
// "limit" makes the provider refuse that qualification, which must keep the
// shared cooldown and prior due rows.
func testLifecycleCohortCI(t *testing.T, mode string) {
	limit := mode == "limit"
	cases := []struct{ enabled, watching bool }{{false, false}, {false, true}}
	failure, ciState := "", "success"
	switch mode {
	case "publish":
		cases = []struct{ enabled, watching bool }{{false, false}, {true, false}, {false, true}, {true, true}}
	case "limit":
		cases, failure, ciState = cases[:1], "qualification_limit", "failure"
	}
	for _, tc := range cases {
		enabled, watching := tc.enabled, tc.watching
		t.Run(fmt.Sprintf("batch%t_watch%t", enabled, watching), func(t *testing.T) {
			f, s, clock := lifecycleFixture(t)
			configureLifecycleTwoPulls(t, f)
			g, targets, calls := engineRequiredNewDistinctCIFixture(t, failure, func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				if !s.lanes[lifecycleEnrichment].projects[attemptProject] || len(s.lanes[lifecycleEnrichment].accounts) != 1 {
					t.Error("account/project reservation missing during provider I/O")
				}
			})
			var sourceCalls atomic.Int64
			r := &requiredEngineReader{github: g, sourceCITestReader: &sourceCITestReader{refreshTestReader: refreshTestReader{pull: func(_ context.Context, _ string, n int64) (reviewprovider.Pull, error) {
				sourceCalls.Add(1)
				p := lifecyclePull(n)
				if n == 4 {
					p.HeadSHA = strings.Repeat("d", 40)
				}
				return p, nil
			}}}}
			r.ci = func(_ context.Context, target reviewprovider.CITarget) (reviewprovider.CIObservation, error) {
				return sourceCITestObservation(target, "failed"), nil
			}
			lifecycleTick(t, f, s, r)
			lifecycleTick(t, f, s, r)
			for _, target := range targets {
				var before reviews.PullResponse
				projectionRead(t, f, fmt.Sprintf("/pulls/%d", target.PullNumber), &before)
				if before.Pull.CIState == "success" {
					t.Fatal("seed must not already be successful")
				}
			}
			r.gateReady = true
			clock.Add(6 * time.Minute)
			s.options.BatchCIWitnesses = enabled
			s.options.QualifyCIBatching = mode != "publish"
			calls.Store(0)
			sourceCalls.Store(0)
			first, err := f.e.claimLifecycleLane(t.Context(), map[string]TargetReader{"test-capability": r}, s, lifecycleEnrichment)
			if err != nil || first == nil {
				t.Fatal(first, err)
			}
			var watched <-chan ciWatchReply
			if watching {
				s.readers = map[string]TargetReader{"test-capability": r}
				attachLifecycleHints(t, f, s)
				var cancelWatch context.CancelFunc
				watched, cancelWatch = startCIWatch(t, f, operationReadScope(t, f), []CIWatchTarget{{PullNumber: first.number, HeadSHA: first.comparison.head, BaseSHA: first.comparison.baseSHA}})
				defer cancelWatch()

				ciWatchRegistered(t, s, 1)
			}
			beforeDue := map[lifecycleKey]lifecycleDue{}
			for key, row := range s.due {
				beforeDue[key] = row
			}
			if err = f.e.observeLifecycleCohort(t.Context(), *first, map[string]TargetReader{"test-capability": r}, s); err != nil {
				t.Fatal(err)
			}
			want := int64(48)
			if mode != "publish" && !watching {
				want = 53
			}
			if limit {
				want = 3
			}
			if enabled && !watching {
				want = 40
			}
			if watching {
				reply := receiveCIWatch(t, watched)
				if reply.err != nil || reply.value.State != "passed" {
					t.Fatal("existing watch lost fresh sharing", reply)
				}
			}
			if calls.Load() != want || sourceCalls.Load() != 2 {
				t.Fatal("collector/preparation requests", calls.Load(), sourceCalls.Load(), want)
			}
			for _, target := range targets {
				var persisted reviews.PullResponse
				projectionRead(t, f, fmt.Sprintf("/pulls/%d", target.PullNumber), &persisted)
				if persisted.Pull.CIState != ciState {
					t.Fatal("persisted required CI did not publish", target, persisted.Pull.CIState)
				}
				d := s.due[lifecycleKey{attemptProject, target.PullNumber}]
				if limit {
					if d != beforeDue[lifecycleKey{attemptProject, target.PullNumber}] {
						t.Fatal("qualification limit changed due row", target)
					}
				} else if d.ciGateState != "success" || d.ciError != "" || d.ciHead != target.HeadSHA || !d.ci.After(clock.Now()) {
					t.Fatal("required CI not published", target, d.ciGateState, d.ciError, d.ciHead)
				}
			}
			counts := s.batching.counts
			if !enabled {
				if counts != [batchOutcomeCount]uint64{} {
					t.Fatal("disabled batch diagnostics recorded", counts)
				}
			} else if watching {
				if counts[batchEligible] != 1 || counts[batchWatchFallback] != 1 || counts[batchPrepared] != 0 || counts[batchPublishedMember] != 0 {
					t.Fatal("watch fallback diagnostics", counts)
				}
			} else if counts[batchEligible] != 1 || counts[batchPrepared] != 1 || counts[batchPublishedMember] != 2 || counts[batchDiscardedMember] != 0 {
				t.Fatal("prepared member diagnostics", counts)
			}
			if mode == "publish" {
				// Plain publication never qualifies batching.
			} else if !watching {
				if limit && !clock.Now().Before(s.accounts[first.account].until) {
					t.Fatal("qualification limit lost shared cooldown")
				}
				if len(s.qualificationClaimed) != 1 {
					t.Fatal("qualification not retained once")
				}
				clock.Add(6 * time.Minute)
				calls.Store(0)
				again, err := f.e.claimLifecycleLane(t.Context(), map[string]TargetReader{"test-capability": r}, s, lifecycleEnrichment)
				if err != nil || again == nil {
					t.Fatal(again, err)
				}
				if err = f.e.observeLifecycleCohort(t.Context(), *again, map[string]TargetReader{"test-capability": r}, s); err != nil {
					t.Fatal(err)
				}
				// After success two validated immutable merge objects remain warm and all
				// mutable reads remain; the refused first pass never fetched them.
				if want := map[bool]int64{false: 46, true: 48}[limit]; calls.Load() != want {
					t.Fatal("one-shot qualification repeated or mutable reads changed", calls.Load(), want)
				}
			} else if len(s.qualificationClaimed) != 0 {
				t.Fatal("watched cohort qualified")
			}
			if len(s.lanes[lifecycleEnrichment].accounts) != 0 || len(s.lanes[lifecycleEnrichment].projects) != 0 {
				t.Fatal("reservation leak")
			}
		})
	}
}
