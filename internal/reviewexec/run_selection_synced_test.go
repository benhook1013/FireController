package reviewexec

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/reviewprovider"
)

// Selection walks the queue with the observer's recent reads and re-reads only
// the PR it chooses. A chosen PR that moved repeats the walk live.
func TestRunSelectionUsesSyncedPullsAndVerifiesOnlyTheChoice(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "moved"}[moved], func(t *testing.T) {
			queue := []int64{1, 2, 3, 4, 5}
			f := selectionFixtureWithQueue(t, queue)
			receipt, _ := selectionEnqueue(t, f, "synced-walk", "hosted", nil)
			r := selectionRead(t, f, receipt.ID)
			c, err := f.e.configurationRevision(t.Context(), r.ProjectID, r.ConfigurationRevision)
			if err != nil {
				t.Fatal(err)
			}
			pull := func(n int64) reviewprovider.Pull {
				p, _ := selectionSnapshotReader{}.Pull(t.Context(), "owner/repo", n)
				if n < 5 {
					p.IsDraft = new(true)
				}
				return p
			}
			for _, n := range queue {
				f.e.syncedPulls.store(f.e.syncedPulls.generation(801, n), pull(n), time.Now())
			}
			var calls atomic.Int32
			reader := &refreshTestReader{pull: func(ctx context.Context, repo string, n int64) (reviewprovider.Pull, error) {
				calls.Add(1)
				p := pull(n)
				if moved && n == 5 {
					p.HeadSHA = strings.Repeat("9", 40)
				}
				return p, nil
			}}
			choice, err := f.e.chooseRun(t.Context(), r, 801, c, reader)
			want := int32(1) // only the chosen PR
			if moved {
				want = 1 + 5 // the stale choice, then a full live walk
			}
			if err != nil || choice.state != "selected" || choice.number != 5 || calls.Load() != want {
				t.Fatal(choice.state, choice.reason, choice.number, calls.Load(), err)
			}
			if _, kept := f.e.syncedPulls.get(801, 5, time.Now()); kept == moved {
				t.Fatal("stale synced entry was not dropped, or a verified one was")
			}
		})
	}
}

func TestSyncedPullsRefuseStaleAndRacedEntries(t *testing.T) {
	var s syncedPulls
	p := reviewprovider.Pull{RepositoryID: 801, Number: 3}
	gen := s.generation(801, 3)
	s.drop(801, 3) // a webhook arrives while the observer reads
	s.store(gen, p, time.Now())
	if _, ok := s.get(801, 3, time.Now()); ok {
		t.Fatal("read that raced a webhook was kept")
	}
	s.store(s.generation(801, 3), p, time.Now().Add(-syncedPullMaxAge-time.Second))
	if _, ok := s.get(801, 3, time.Now()); ok {
		t.Fatal("expired entry was served")
	}
	merged := reviewprovider.Pull{RepositoryID: 801, Number: 4, State: "closed", Merged: true}
	s.store(s.generation(801, 4), merged, time.Now().Add(-24*time.Hour))
	if _, ok := s.get(801, 4, time.Now()); !ok {
		t.Fatal("merged PR read expired; a merged PR cannot change")
	}
	s.drop(801, 4)
	if _, ok := s.get(801, 4, time.Now()); ok {
		t.Fatal("dropped merged entry was served")
	}
}
