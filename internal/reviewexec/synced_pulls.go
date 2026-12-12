package reviewexec

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// syncedPulls holds the PR metadata the lifecycle observer last read live.
// Review selection walks the queue with it instead of re-reading every member
// from GitHub on every pass (~28 reads a pass, 97% unchanged on 11 Dec 2026),
// and re-reads only the PR it is about to choose. A metadata webhook for a PR
// drops its entry, and entries older than syncedPullMaxAge are never used.
type syncedPulls struct {
	mu      sync.Mutex
	entries map[syncedPullKey]syncedPull
	gens    map[syncedPullKey]uint64
}

type syncedPullKey struct {
	repository, number int64
}

type syncedPull struct {
	pull reviewprovider.Pull
	at   time.Time
}

// The lifecycle observer re-reads every open PR at least every ten minutes
// with webhooks on, so a healthy entry is never this old.
const syncedPullMaxAge = 15 * time.Minute

var errSyncedPullStale = errors.New("synced PR metadata no longer matches GitHub")

type noSyncedPullsKey struct{}

func (s *syncedPulls) generation(repository, number int64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gens[syncedPullKey{repository, number}]
}

// store keeps a live read only if no webhook dropped the PR since the read began.
func (s *syncedPulls) store(gen uint64, pull reviewprovider.Pull, at time.Time) {
	key := syncedPullKey{pull.RepositoryID, pull.Number}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gens[key] != gen {
		return
	}
	if s.entries == nil {
		s.entries = map[syncedPullKey]syncedPull{}
	}
	s.entries[key] = syncedPull{pull, at}
}

func (s *syncedPulls) drop(repository, number int64) {
	key := syncedPullKey{repository, number}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gens == nil {
		s.gens = map[syncedPullKey]uint64{}
	}
	s.gens[key]++
	delete(s.entries, key)
}

func (s *syncedPulls) get(repository, number int64, now time.Time) (reviewprovider.Pull, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[syncedPullKey{repository, number}]
	// A merged PR can never change what selection reads from it, so its
	// observed read stays usable; anything else ages out.
	terminal := entry.pull.Merged && entry.pull.State == "closed"
	if !ok || entry.at.After(now) || !terminal && now.Sub(entry.at) > syncedPullMaxAge {
		return reviewprovider.Pull{}, false
	}
	return entry.pull, true
}

func sameSelectionPull(a, b reviewprovider.Pull) bool {
	draft := func(p reviewprovider.Pull) bool { return p.IsDraft != nil && *p.IsDraft }
	return a.Number == b.Number && a.RepositoryID == b.RepositoryID && a.State == b.State && a.Merged == b.Merged &&
		a.HeadSHA == b.HeadSHA && a.HeadRef == b.HeadRef && a.HeadRepositoryID == b.HeadRepositoryID &&
		a.BaseSHA == b.BaseSHA && a.BaseRef == b.BaseRef && a.Mergeability == b.Mergeability && draft(a) == draft(b) && (a.IsDraft == nil) == (b.IsDraft == nil)
}

func syncedPullsAllowed(ctx context.Context) bool {
	off, _ := ctx.Value(noSyncedPullsKey{}).(bool)
	return !off
}

// Selection passes of a project's channels often run in the same second and
// repeat each other's parent lookups (an open-PR list plus a PR read each;
// fresh-eyes audit 11 Dec 2026). A parent found live in the last
// recentParentAge serves the next pass too; refusals and errors never do.
const recentParentAge = 5 * time.Second

type recentParent struct {
	pull reviewprovider.Pull
	at   time.Time
}

type recentParents struct {
	mu      sync.Mutex
	entries map[string]recentParent
}

func (p *recentParents) get(key string, now time.Time) (reviewprovider.Pull, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.entries[key]
	if !ok || entry.at.After(now) || now.Sub(entry.at) > recentParentAge {
		return reviewprovider.Pull{}, false
	}
	return entry.pull, true
}

func (p *recentParents) store(key string, pull reviewprovider.Pull, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries == nil || len(p.entries) >= 256 {
		p.entries = map[string]recentParent{}
	}
	p.entries[key] = recentParent{pull, at}
}
