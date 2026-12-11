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

// Split replay can keep the inbox cursor fixed across many assignment pages.
// Cache only a lower bound on the age of a covered, append-only inbox suffix
// in this Store, partitioned by the same event profile as normal replay.
type inboxSuffixExpiryKey struct {
	project, worker string
	after           int64
	controller      bool
}

type inboxSuffixExpiryProof struct {
	through int64
	oldest  sql.NullFloat64
}

type inboxSuffixExpiryProofCache struct {
	mu    sync.Mutex
	items map[inboxSuffixExpiryKey]inboxSuffixExpiryProof
}

func (s *Store) readSplitInboxSuffixExpiry(ctx context.Context, tx *sql.Tx, scope Scope, after, head int64, cutoff string) (bool, error) {
	var days sql.NullFloat64
	if err := tx.QueryRowContext(ctx, "SELECT julianday(?)", cutoff).Scan(&days); err != nil {
		return false, err
	}
	if !days.Valid || after == head {
		return false, nil
	}
	profile := IncludesControllerInbox(ctx)
	key := inboxSuffixExpiryKey{project: scope.ProjectID, worker: scope.WorkerID, after: after, controller: profile}
	cache := &s.inboxSuffixProofs
	cache.mu.Lock()
	proof, found := cache.items[key]
	cache.mu.Unlock()
	start := after
	var earliest sql.NullFloat64
	if found && proof.through <= head && (!proof.oldest.Valid || days.Float64 <= proof.oldest.Float64) {
		start, earliest = proof.through, proof.oldest
	}
	if start < head {
		var oldest sql.NullFloat64
		query := "SELECT min(julianday(created_at)) FROM events WHERE project_id=? AND sequence>? AND sequence<=?"
		if !profile {
			query += ` AND (event_type NOT IN ('message.sent','message.seen','message.acknowledged') OR json_extract(payload_json,'$.origin_kind') IS NULL)`
		}
		// The age proof must exclude other workers' inbox-only import barriers.
		query += " AND (event_type<>? OR json_extract(payload_json,'$.recipient_worker_id')=?)"
		if err := tx.QueryRowContext(ctx, query, scope.ProjectID, start, head, inboxResyncEvent, scope.WorkerID).Scan(&oldest); err != nil {
			return false, err
		}
		if oldest.Valid && (!earliest.Valid || oldest.Float64 < earliest.Float64) {
			earliest = oldest
		}
	}
	if earliest.Valid && earliest.Float64 < days.Float64 {
		return true, nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.items == nil {
		cache.items = make(map[inboxSuffixExpiryKey]inboxSuffixExpiryProof)
	} else if _, exists := cache.items[key]; !exists && len(cache.items) >= maxAssignmentExpiryProofs {
		clear(cache.items)
	}
	if prior, ok := cache.items[key]; !ok || prior.through <= head {
		cache.items[key] = inboxSuffixExpiryProof{through: head, oldest: earliest}
	}
	return false, nil
}
