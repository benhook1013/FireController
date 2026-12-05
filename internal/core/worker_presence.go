package core

import (
	"context"
	"database/sql"
	"maps"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	workerContactLimit                      = 8192
	workerContactPrincipalLimit             = 256
	workerContactRetention                  = time.Hour
	workerContactRegistrationLimit          = 8192
	workerContactPrincipalRegistrationLimit = 256
)

type workerContactKey struct{ project, worker, principal, client string }
type workerContactSubject struct{ project, worker string }

func (key workerContactKey) subject() workerContactSubject {
	return workerContactSubject{key.project, key.worker}
}

type workerContactEntry struct {
	lastSeen time.Time
	attached int
}
type workerContactRegistration struct {
	key      workerContactKey
	entry    *workerContactEntry
	lifetime context.Context
	stop     func() bool
}

type workerContactState struct {
	mu                     sync.Mutex
	nextExpiry             time.Time
	since                  time.Time
	entries                map[workerContactKey]*workerContactEntry
	entriesByPrincipal     map[string]map[workerContactKey]struct{}
	entriesByWorker        map[workerContactSubject]map[workerContactKey]struct{}
	registrations          map[*workerContactRegistration]struct{}
	workerRegistrations    map[workerContactSubject]map[*workerContactRegistration]struct{}
	principalRegistrations map[string]map[*workerContactRegistration]struct{}
	cleanupSlots           chan struct{}
	incomplete, closed     bool
}

func newWorkerContactState(now time.Time) workerContactState {
	return workerContactState{since: now, entries: make(map[workerContactKey]*workerContactEntry), entriesByPrincipal: make(map[string]map[workerContactKey]struct{}), entriesByWorker: make(map[workerContactSubject]map[workerContactKey]struct{}), registrations: make(map[*workerContactRegistration]struct{}), workerRegistrations: make(map[workerContactSubject]map[*workerContactRegistration]struct{}), principalRegistrations: make(map[string]map[*workerContactRegistration]struct{}), cleanupSlots: make(chan struct{}, workerContactRegistrationLimit)}
}

func validClientSession(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, c := range value {
		if c < '0' || c > '9' {
			if c < 'a' || c > 'f' {
				return false
			}
		}
	}
	return true
}

func contactKey(scope Scope) (workerContactKey, bool) {
	return workerContactKey{scope.ProjectID, scope.WorkerID, scope.PrincipalID, scope.clientSession}, scope.ProjectID != "" && scope.WorkerID != "" && scope.PrincipalID != "" && scope.sessionProject == "" && !scope.readOnly && validClientSession(scope.clientSession)
}

func (p *workerContactState) remove(key workerContactKey) {
	delete(p.entries, key)
	keys := p.entriesByPrincipal[key.principal]
	delete(keys, key)
	if len(keys) == 0 {
		delete(p.entriesByPrincipal, key.principal)
	}
	subject := key.subject()
	keys = p.entriesByWorker[subject]
	delete(keys, key)
	if len(keys) == 0 {
		delete(p.entriesByWorker, subject)
	}
}

func (p *workerContactState) insert(key workerContactKey, entry *workerContactEntry) {
	p.entries[key] = entry
	keys := p.entriesByPrincipal[key.principal]
	if keys == nil {
		keys = make(map[workerContactKey]struct{})
		p.entriesByPrincipal[key.principal] = keys
	}
	keys[key] = struct{}{}
	subject := key.subject()
	keys = p.entriesByWorker[subject]
	if keys == nil {
		keys = make(map[workerContactKey]struct{})
		p.entriesByWorker[subject] = keys
	}
	keys[key] = struct{}{}
}
func (p *workerContactState) expire(now time.Time) {
	if p.nextExpiry.After(now) {
		return
	}
	p.nextExpiry = now.Add(workerContactRetention)
	for key, entry := range p.entries {
		if entry.attached == 0 && !entry.lastSeen.After(now.Add(-workerContactRetention)) {
			p.remove(key)
		} else if expires := entry.lastSeen.Add(workerContactRetention); expires.After(now) && expires.Before(p.nextExpiry) {
			p.nextExpiry = expires
		}
	}
}

// Admission only follows successful authentication and current project/worker
// authorization. A capacity refusal never refuses the actual coordination call.
func (s *Store) observeWorkerContact(ctx context.Context, scope Scope) *workerContactRegistration {
	key, ok := contactKey(scope)
	if !ok || ctx.Err() != nil || ctx.Done() == nil {
		return nil
	}
	p := &s.workerContact
	p.mu.Lock()
	if p.closed || ctx.Err() != nil {
		p.mu.Unlock()
		return nil
	}
	now := time.Now()
	p.expire(now)
	// Cancellation can precede its asynchronous callback. Reclaim only
	// ended lifetimes before refusing a registration or evicting a key.
	sweep := func(registrations map[*workerContactRegistration]struct{}) {
		for reg := range registrations {
			if reg.lifetime.Err() != nil {
				reg.stop()
				p.retireRegistrationLocked(reg)
			}
		}
		p.expire(now)
	}
	needsEntry := p.entries[key] == nil
	principalRegs := p.principalRegistrations[key.principal]
	if len(principalRegs) >= workerContactPrincipalRegistrationLimit ||
		needsEntry && len(p.entriesByPrincipal[key.principal]) >= workerContactPrincipalLimit {
		sweep(principalRegs)
	}
	// Another principal's registrations cannot free this principal's
	// registration slot. Avoid a global sweep on those refusals.
	if ctx.Err() != nil {
		p.mu.Unlock()
		return nil
	}
	if len(principalRegs) >= workerContactPrincipalRegistrationLimit {
		p.incomplete = true
		p.mu.Unlock()
		return nil
	}
	// At the per-principal key limit only that principal can make room
	// for an entry. The global registration limit still needs a global sweep.
	if len(p.registrations) >= workerContactRegistrationLimit ||
		needsEntry && len(p.entries) >= workerContactLimit && len(p.entriesByPrincipal[key.principal]) < workerContactPrincipalLimit {
		sweep(p.registrations)
	}
	if ctx.Err() != nil {
		p.mu.Unlock()
		return nil
	}
	if len(p.registrations) >= workerContactRegistrationLimit || len(p.principalRegistrations[key.principal]) >= workerContactPrincipalRegistrationLimit ||
		len(p.cleanupSlots) >= cap(p.cleanupSlots) {
		p.incomplete = true
		p.mu.Unlock()
		return nil
	}
	entry := p.entries[key]
	if entry == nil {
		// An exhausted principal must reclaim one of its own inactive keys;
		// reclaiming someone else's would not admit the requested observation.
		if len(p.entries) >= workerContactLimit || len(p.entriesByPrincipal[key.principal]) >= workerContactPrincipalLimit {
			var oldest workerContactKey
			var candidate *workerContactEntry
			consider := func(existing workerContactKey, e *workerContactEntry) {
				if e.attached == 0 && (candidate == nil || e.lastSeen.Before(candidate.lastSeen)) {
					oldest, candidate = existing, e
				}
			}
			if keys := p.entriesByPrincipal[key.principal]; len(keys) >= workerContactPrincipalLimit {
				for existing := range keys {
					consider(existing, p.entries[existing])
				}
			} else {
				for existing, e := range p.entries {
					consider(existing, e)
				}
			}
			if candidate == nil {
				p.incomplete = true
				p.mu.Unlock()
				return nil
			}
			// Inactive keys contribute only their worker's latest contact, not
			// an exported connection count. Preserve completeness if that same
			// project/worker timestamp remains covered after reclamation.
			covered := oldest.project == key.project && oldest.worker == key.worker && !now.Before(candidate.lastSeen)
			if !covered {
				for existing := range p.entriesByWorker[oldest.subject()] {
					if retained := p.entries[existing]; existing != oldest && retained != nil && !retained.lastSeen.Before(candidate.lastSeen) {
						covered = true
						break
					}
				}
			}
			if !covered {
				p.incomplete = true
			}
			p.remove(oldest)
		}
		entry = &workerContactEntry{}
		p.insert(key, entry)
	}
	entry.lastSeen = now
	entry.attached++
	reg := &workerContactRegistration{key: key, entry: entry, lifetime: ctx}
	p.trackRegistrationLocked(reg)
	// An admission sweep can remove a canceled registration before its
	// callback acquires the tracker lock. Do not reuse its callback slot
	// until that callback is stopped or has finished cleanup.
	slots := p.cleanupSlots
	slots <- struct{}{}
	stop := context.AfterFunc(ctx, func() {
		defer func() { <-slots }()
		p.mu.Lock()
		defer p.mu.Unlock()
		p.retireRegistrationLocked(reg)
	})
	reg.stop = func() bool {
		if !stop() {
			return false
		}
		<-slots
		return true
	}
	p.mu.Unlock()
	return reg
}

func (p *workerContactState) trackRegistrationLocked(reg *workerContactRegistration) {
	key := reg.key
	p.registrations[reg] = struct{}{}
	subject := key.subject()
	workerRegs := p.workerRegistrations[subject]
	if workerRegs == nil {
		workerRegs = make(map[*workerContactRegistration]struct{})
		p.workerRegistrations[subject] = workerRegs
	}
	workerRegs[reg] = struct{}{}
	registrations := p.principalRegistrations[key.principal]
	if registrations == nil {
		registrations = make(map[*workerContactRegistration]struct{})
		p.principalRegistrations[key.principal] = registrations
	}
	registrations[reg] = struct{}{}
}

// The callback and admission-time sweep share this one-time release.
func (p *workerContactState) retireRegistrationLocked(reg *workerContactRegistration) {
	if _, tracked := p.registrations[reg]; !tracked {
		return
	}
	delete(p.registrations, reg)
	subject := reg.key.subject()
	workerRegs := p.workerRegistrations[subject]
	delete(workerRegs, reg)
	if len(workerRegs) == 0 {
		delete(p.workerRegistrations, subject)
	}
	principal := reg.key.principal
	registrations := p.principalRegistrations[principal]
	delete(registrations, reg)
	if len(registrations) == 0 {
		delete(p.principalRegistrations, principal)
	}
	p.releaseLocked(reg.key, reg.entry)
}

func (p *workerContactState) release(key workerContactKey, entry *workerContactEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseLocked(key, entry)
}

func (p *workerContactState) releaseLocked(key workerContactKey, entry *workerContactEntry) {
	if p.entries[key] == entry && entry.attached > 0 {
		entry.attached--
		if entry.attached == 0 && entry.lastSeen.Add(workerContactRetention).Before(p.nextExpiry) {
			p.nextExpiry = entry.lastSeen.Add(workerContactRetention)
		}
	}
}

func (s *Store) touchWorkerContact(scope Scope) {
	s.touchWorkerContactAt(scope, time.Now)
}

func (s *Store) touchWorkerContactAt(scope Scope, clock func() time.Time) {
	reg := scope.workerContact
	key, ok := contactKey(scope)
	if !ok || reg == nil || reg.key != key {
		return
	}
	p := &s.workerContact
	p.mu.Lock()
	defer p.mu.Unlock()
	// Sharing a contact key does not share a request lifetime. In particular,
	// a replacement request cannot make a delayed delivery from an old one live.
	if _, live := p.registrations[reg]; !live {
		return
	}
	if entry := p.entries[key]; entry != nil && entry.attached > 0 {
		// Sample before the final lifetime check, so cancellation cannot
		// leave a post-lifetime timestamp in the presence record.
		at := clock()
		if reg.lifetime.Err() == nil {
			entry.lastSeen = at
		}
	}
}

func (s *Store) closeWorkerContact() {
	p := &s.workerContact
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for reg := range p.registrations {
		reg.stop()
	}
	clear(p.registrations)
	clear(p.principalRegistrations)
	clear(p.workerRegistrations)
	clear(p.entries)
	clear(p.entriesByPrincipal)
	clear(p.entriesByWorker)
}

type WorkerPresenceItem struct {
	WorkerID   string     `json:"worker_id"`
	Attached   bool       `json:"attached"`
	LastSeenAt *time.Time `json:"last_seen_at"`
}
type WorkerPresence struct {
	ProjectID     string    `json:"project_id"`
	EvaluatedAt   time.Time `json:"evaluated_at"`
	ObservedSince time.Time `json:"observed_since"`
	// Complete is conservative process-wide observation coverage since
	// ObservedSince. A storage-capacity gap in any project leaves it false
	// until restart. Items remain scoped to this selected project.
	Complete bool                 `json:"complete"`
	Items    []WorkerPresenceItem `json:"items"`
}

// ValidateWorkerPresenceIDs validates the identity list used by the owning read.
// IDs are local worker identities, never client/principal connection labels.
func ValidateWorkerPresenceIDs(ids []string) error {
	invalid := Fail("validation_failed", "Select 1-100 distinct valid worker identities.", 400)
	if len(ids) < 1 || len(ids) > 100 {
		return invalid
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		// Creation uses generated IDs; supported earlier layouts also
		// preserve opaque IDs. The authorized membership query, not the ID's
		// spelling, establishes that it is a worker in this project.
		if id == "" || len(id) > 128 || !utf8.ValidString(id) || strings.IndexFunc(id, func(r rune) bool {
			return unicode.IsControl(r)
		}) >= 0 || seen[id] {
			return invalid
		}
		seen[id] = true
	}
	return nil
}

// ReadWorkerPresence resolves all requested memberships in one bounded query
// inside one current-authorized read snapshot, then samples ephemeral data.
func (s *Store) ReadWorkerPresence(ctx context.Context, scope Scope, ids []string) (WorkerPresence, error) {
	if err := ValidateWorkerPresenceIDs(ids); err != nil {
		return WorkerPresence{}, err
	}
	ids = append([]string(nil), ids...)
	var result WorkerPresence
	err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		args := make([]any, 1, len(ids)+1)
		args[0] = scope.ProjectID
		for _, id := range ids {
			args = append(args, id)
		}
		rows, err := tx.QueryContext(ctx, "SELECT id FROM workers WHERE project_id=? AND id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", args...)
		if err != nil {
			return storageError(err)
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				return storageError(err)
			}
			count++
		}
		if err = rows.Err(); err != nil {
			return storageError(err)
		}
		if count != len(ids) {
			return Fail("not_found", "A selected worker is unavailable in this project.", 404)
		}
		// Authorization and membership are established in this snapshot.
		// Finish all SQL before taking the short-lived tracker lock.
		if err := rows.Close(); err != nil {
			return storageError(err)
		}
		view, err := s.sampleWorkerPresence(scope.ProjectID, ids)
		result = view
		return err
	})
	if err != nil {
		return WorkerPresence{}, err
	}
	return result, nil
}

func (s *Store) sampleWorkerPresence(projectID string, ids []string) (WorkerPresence, error) {
	p := &s.workerContact
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return WorkerPresence{}, Fail("overloaded", "Worker presence is unavailable while the service is closing.", 503)
	}
	positions := make(map[string]int, len(ids))
	for i, id := range ids {
		positions[id] = i
	}
	// The tracker lock keeps membership fixed, but a context can be canceled
	// before its cleanup callback obtains that lock. During a locked scan a
	// contact can only move from live to canceled, so two identical key sets
	// bracket a consistent instant. Bound the retry work under churn.
	scan := func(keys map[workerContactKey]struct{}) {
		clear(keys)
		for _, id := range ids {
			for reg := range p.workerRegistrations[workerContactSubject{projectID, id}] {
				if reg.lifetime.Err() == nil {
					keys[reg.key] = struct{}{}
				}
			}
		}
	}
	liveKeys, verifyKeys := make(map[workerContactKey]struct{}), make(map[workerContactKey]struct{})
	scan(liveKeys)
	var now time.Time
	for attempts := 0; attempts < 3; attempts++ {
		evaluated := time.Now()
		scan(verifyKeys)
		if maps.Equal(liveKeys, verifyKeys) {
			now = evaluated
			break
		}
		liveKeys, verifyKeys = verifyKeys, liveKeys
	}
	if now.IsZero() {
		return WorkerPresence{}, Fail("overloaded", "Worker presence changed during sampling; retry the read.", 503)
	}
	result := WorkerPresence{ProjectID: projectID, EvaluatedAt: now.UTC(), ObservedSince: p.since.UTC(), Complete: !p.incomplete, Items: make([]WorkerPresenceItem, len(ids))}
	for i, id := range ids {
		result.Items[i].WorkerID = id
	}
	for key := range liveKeys {
		result.Items[positions[key.worker]].Attached = true
	}
	cutoff := now.Add(-workerContactRetention)
	for index, id := range ids {
		for key := range p.entriesByWorker[workerContactSubject{projectID, id}] {
			entry := p.entries[key]
			// A canceled request may still be awaiting cleanup. Only a
			// genuinely live registration retains an old timestamp.
			if _, live := liveKeys[key]; !live && !entry.lastSeen.After(cutoff) {
				if entry.attached == 0 {
					p.remove(key)
				}
				continue
			}
			item := &result.Items[index]
			if item.LastSeenAt == nil || entry.lastSeen.After(*item.LastSeenAt) {
				at := entry.lastSeen
				item.LastSeenAt = &at
			}
		}
	}
	// Compare internal instants with their elapsed-time clocks first. Normalize
	// the chosen timestamp only when constructing its wire representation.
	for i := range result.Items {
		if at := result.Items[i].LastSeenAt; at != nil {
			utc := at.UTC()
			result.Items[i].LastSeenAt = &utc
		}
	}
	return result, nil
}
