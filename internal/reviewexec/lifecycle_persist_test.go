package reviewexec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func TestLifecycleSnapshotRestoresOnlyFinishedUnchangedPRs(t *testing.T) {
	f, s, clock := lifecycleFixture(t)
	pull := lifecyclePull(2)
	r := externalReader(externalSnapshot(0, pull.HeadSHA))
	r.pull = func(context.Context, string, int64) (reviewprovider.Pull, error) { return pull, nil }
	lifecycleTick(t, f, s, r)
	key := lifecycleKey{attemptProject, 2}
	observed := s.due[key]
	if observed.head != pull.HeadSHA || observed.enrichmentHead != pull.HeadSHA || observed.ciHead != pull.HeadSHA {
		t.Fatalf("fixture did not observe the PR: %+v", observed)
	}
	path := filepath.Join(t.TempDir(), "schedule.gob")
	for _, tc := range []struct {
		name     string
		ciState  string
		age      time.Duration
		storedOK bool
		finished bool
		restored bool
	}{
		{"finished", "success", time.Minute, true, true, true},
		{"failed CI is finished too", "failure", time.Minute, true, true, true},
		{"unfinished CI is checked at once", "pending", time.Minute, true, false, true},
		{"never CI-tracked keeps its schedule", "untracked", time.Minute, true, true, true},
		{"merged keeps its metadata schedule", "merged", time.Minute, true, true, true},
		{"stale snapshot is ignored", "success", lifecycleSnapshotMaxAge + time.Second, true, false, false},
		{"datastore moved", "success", time.Minute, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := observed
			d.ciGateState, d.ciError, d.enrichmentError = tc.ciState, "", ""
			d.enrichmentNext, d.ci, d.next = clock.Now().Add(9*time.Minute), clock.Now().Add(14*time.Minute), clock.Now().Add(9*time.Minute)
			d.merged = tc.ciState == "merged"
			if d.merged {
				d.ciGateState, d.next = "success", clock.Now().Add(30*24*time.Hour)
			}
			if tc.ciState == "untracked" {
				d.ciGateState, d.ciHead, d.ciBaseSHA, d.ciBaseRef, d.ciCommit, d.ci = "", "", "", "", "", time.Time{}
			}
			if !tc.storedOK {
				d.head = strings.Repeat("e", 40)
			}
			s.due[key] = d
			if err := s.save(path); err != nil {
				t.Fatal(err)
			}
			c := s.options
			now := clock.Now().Add(tc.age)
			c.Now = func() time.Time { return now }
			next := newLifecycleSchedule(c)
			if next.restore(path) > 0 {
				f.e.dropStaleRestored(t.Context(), next)
			}
			got, ok := next.due[key]
			if ok != tc.restored {
				t.Fatalf("restored = %v, want %v", ok, tc.restored)
			}
			if !ok {
				return
			}
			if d.merged != !got.next.IsZero() || d.merged && !got.next.Equal(d.next) {
				t.Fatal("only a merged PR may skip its metadata re-read after a restart", got.next)
			}
			finished := got.enrichmentHead == pull.HeadSHA && got.enrichmentNext.Equal(d.enrichmentNext) && got.ci.Equal(d.ci)
			if finished != tc.finished || got.ciGateState != d.ciGateState {
				t.Fatalf("finished = %v, want %v: %+v", finished, tc.finished, got)
			}
			readers := map[string]TargetReader{"test-capability": r}
			enrich, err := f.e.claimLifecycleLane(t.Context(), readers, next, lifecycleEnrichment)
			if err != nil || (enrich != nil) == tc.finished {
				t.Fatalf("enrichment claimed = %v after restore, finished = %v (%v)", enrich != nil, tc.finished, err)
			}
			if tc.finished && !d.merged {
				meta, err := f.e.claimLifecycleLane(t.Context(), readers, next, lifecycleMetadata)
				if err != nil || meta == nil {
					t.Fatal("metadata was not re-read at once", err)
				}
			}
			if !tc.finished && (got.enrichmentHead != "" || !got.enrichmentNext.IsZero() || !got.ci.IsZero()) {
				t.Fatalf("unfinished PR not re-enriched at once: %+v", got)
			}
		})
	}
}
