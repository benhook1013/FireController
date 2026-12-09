package core

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

const maxAssignmentExpiryProofs = 128

type assignmentExpiryProofKey struct {
	project, worker string
	through         int64
}

type assignmentExpiryProof struct {
	after  int64
	cutoff string
	at     time.Time
}

// Proofs describe append-only history visible in one open Store. A restart
// discards them, and a supported restore opens a new Store and cursor lineage.
// They neither authorize a read nor replace the fresh clock sample.
type assignmentExpiryProofCache struct {
	mu    sync.Mutex
	items map[assignmentExpiryProofKey]assignmentExpiryProof
}

func (c *assignmentExpiryProofCache) find(key assignmentExpiryProofKey, after int64) (assignmentExpiryProof, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	proof, ok := c.items[key]
	return proof, ok && proof.after <= after
}

func (c *assignmentExpiryProofCache) remember(key assignmentExpiryProofKey, next assignmentExpiryProof) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, exists := c.items[key]; exists {
		if old.after <= next.after && !old.at.Before(next.at) {
			return
		}
	} else if len(c.items) == maxAssignmentExpiryProofs {
		// Eviction loses only an optimization. Keep a hard memory bound and
		// never evict or mutate the retained SQLite history.
		clear(c.items)
	}
	if c.items == nil {
		c.items = make(map[assignmentExpiryProofKey]assignmentExpiryProof)
	}
	c.items[key] = next
}

// Only the existing authorized replay read calls this with an interval from
// its retained snapshot. In particular, uncommitted writes can't seed proof
// for an allocator position that could later be reused after rollback.
func (s *Store) readAssignmentGapExpiry(ctx context.Context, tx *sql.Tx, scope Scope, after, through int64, cutoff string) (bool, error) {
	at, err := time.Parse(time.RFC3339Nano, cutoff)
	if err != nil || after >= through {
		return messageReplayAssignmentExpired(ctx, tx, scope, after, through, cutoff)
	}
	key := assignmentExpiryProofKey{project: scope.ProjectID, worker: scope.WorkerID, through: through}
	previous := ""
	if proof, ok := s.assignmentProofs.find(key, after); ok {
		// The old proof covers an equal or stronger cutoff after a clock
		// step back. For an advancing cutoff seek only the new age band.
		if !at.After(proof.at) {
			return false, nil
		}
		previous = proof.cutoff
	}
	expired, err := messageReplayAssignmentExpiredSince(ctx, tx, scope, after, through, cutoff, previous)
	if err == nil && !expired {
		s.assignmentProofs.remember(key, assignmentExpiryProof{after: after, cutoff: cutoff, at: at})
	}
	return expired, err
}
