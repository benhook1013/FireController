package core

import (
	"container/heap"
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	workerContactLimit                      = 8192
	workerContactPrincipalLimit             = 256
	workerContactRetention                  = time.Hour
	workerContactRegistrationLimit          = 8192
	workerContactGlobalSweepInterval        = 100 * time.Millisecond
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

// workerContactMutex supports cancelable acquisition for reads that already
// hold a bounded database snapshot. Store construction initializes the lock.
type workerContactMutex chan struct{}

func (m workerContactMutex) Lock()   { m <- struct{}{} }
func (m workerContactMutex) Unlock() { <-m }
func (m workerContactMutex) lockContext(ctx context.Context) bool {
	return m.lockUntil(ctx.Done(), nil)
}

func (m workerContactMutex) lockUntil(admission, lifetime <-chan struct{}) bool {
	select {
	case m <- struct{}{}:
		return true
	case <-admission:
		return false
	case <-lifetime:
		return false
	}
}

// Presence buckets shrink after a substantial drop so one live item cannot
// indefinitely retain a peak allocation. Rebuilding at quarter occupancy
// amortizes copies across removals without oscillating around a capacity edge.
type presenceBucket[T comparable] struct {
	members map[T]struct{}
	peak    int
}

func addPresenceMember[K, T comparable](buckets map[K]presenceBucket[T], key K, member T) {
	b := buckets[key]
	if b.members == nil {
		b.members = make(map[T]struct{})
	}
	b.members[member] = struct{}{}
	b.peak = max(b.peak, len(b.members))
	buckets[key] = b
}

func removePresenceMember[K, T comparable](buckets map[K]presenceBucket[T], key K, member T) {
	b := buckets[key]
	delete(b.members, member)
	n := len(b.members)
	if n == 0 {
		delete(buckets, key)
	} else if b.peak > 64 && n <= b.peak/4 {
		compact := make(map[T]struct{}, n)
		maps.Copy(compact, b.members)
		buckets[key] = presenceBucket[T]{members: compact, peak: n}
	}
}

type workerContactState struct {
	mu                     workerContactMutex
	nextGlobalSweep        time.Time
	nextCoverageSweep      time.Time
	detachedExpiry         presenceHeap
	since                  time.Time
	entries                map[workerContactKey]*workerContactEntry
	entriesByPrincipal     map[string]presenceBucket[workerContactKey]
	entriesByWorker        map[workerContactSubject]presenceBucket[workerContactKey]
	eviction               presenceEvictionIndex
	registrations          map[*workerContactRegistration]struct{}
	workerRegistrations    map[workerContactSubject]presenceBucket[*workerContactRegistration]
	principalRegistrations map[string]presenceBucket[*workerContactRegistration]
	cleanupSlots           chan struct{}
	incomplete             atomic.Bool
	closed                 bool
}

func newWorkerContactState(now time.Time) workerContactState {
	return workerContactState{mu: make(workerContactMutex, 1), since: now, entries: make(map[workerContactKey]*workerContactEntry), entriesByPrincipal: make(map[string]presenceBucket[workerContactKey]), entriesByWorker: make(map[workerContactSubject]presenceBucket[workerContactKey]), registrations: make(map[*workerContactRegistration]struct{}), workerRegistrations: make(map[workerContactSubject]presenceBucket[*workerContactRegistration]), principalRegistrations: make(map[string]presenceBucket[*workerContactRegistration]), cleanupSlots: make(chan struct{}, workerContactRegistrationLimit)}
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
	p.detachedExpiry.discard(key)
	p.eviction.update(key, nil)
	delete(p.entries, key)
	removePresenceMember(p.entriesByPrincipal, key.principal, key)
	removePresenceMember(p.entriesByWorker, key.subject(), key)
}

func (p *workerContactState) insert(key workerContactKey, entry *workerContactEntry) {
	p.entries[key] = entry
	addPresenceMember(p.entriesByPrincipal, key.principal, key)
	addPresenceMember(p.entriesByWorker, key.subject(), key)
	p.eviction.update(key, entry)
	p.scheduleDetachedExpiry(key, entry)
}

func (p *workerContactState) setContact(key workerContactKey, at time.Time, attached int) {
	entry := p.entries[key]
	entry.lastSeen, entry.attached = at, attached
	p.eviction.update(key, entry)
	p.scheduleDetachedExpiry(key, entry)
}

func (p *workerContactState) scheduleDetachedExpiry(key workerContactKey, entry *workerContactEntry) {
	if entry.attached != 0 {
		p.detachedExpiry.discard(key)
		return
	}
	p.detachedExpiry.set(presenceHeapItem{key: key, at: entry.lastSeen.Add(workerContactRetention)})
}

func (p *workerContactState) expire(now time.Time) {
	for p.detachedExpiry.Len() > 0 {
		next := p.detachedExpiry.items[0]
		if next.at.After(now) {
			return
		}
		p.remove(next.key)
	}
}

// Admission only follows successful authentication and current project/worker
// authorization. A capacity refusal never refuses the actual coordination call.
func (s *Store) observeWorkerContact(ctx context.Context, scope Scope) *workerContactRegistration {
	return s.observeWorkerContactWithAdmission(nil, ctx, scope)
}

var errWorkerContactDeadline = errors.New("worker contact admission budget expired")

type workerContactAdmissionContext struct {
	context.Context
	deadline                                 time.Time
	parentDone, streamDone, registrationDone <-chan struct{}
	cancel                                   context.CancelCauseFunc
	ownDeadline                              bool
	endedBeforeDeadline                      atomic.Bool
	mu                                       sync.Mutex // serializes the first expiry/lifetime sample and manual cancellation
	stopped, expired, missedLive             bool
}

func (c *workerContactAdmissionContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *workerContactAdmissionContext) Err() error {
	err := c.Context.Err()
	if err != nil && context.Cause(c.Context) == errWorkerContactDeadline {
		return context.DeadlineExceeded
	}
	return err
}

func (c *workerContactAdmissionContext) missedLiveContact() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.missedLive
}

// Enforce the same admission boundary if a caller observes the absolute
// deadline before the timer callback gets to publish cancellation.
func (c *workerContactAdmissionContext) expireIfDue(now time.Time) {
	if !now.Before(c.deadline) {
		c.expire()
	}
}

func (c *workerContactAdmissionContext) expire() {
	c.mu.Lock()
	if c.stopped || c.expired {
		c.mu.Unlock()
		return
	}
	c.expired = true
	// A closed lifetime alone gives no ordering: both signals may have
	// become ready before this callback (or the waiter) was scheduled.
	// Fail conservatively unless a lifetime end was observed before the
	// admission boundary, or an earlier parent deadline owns the budget.
	c.missedLive = c.ownDeadline && !c.endedBeforeDeadline.Load()
	var cause error = errWorkerContactDeadline
	select {
	case <-c.parentDone:
		if c.ownDeadline {
			cause = nil
		}
	default:
	}
	c.mu.Unlock()
	c.cancel(cause)
}

func (c *workerContactAdmissionContext) noteLifetimeEnd() {
	if time.Now().Before(c.deadline) {
		c.endedBeforeDeadline.Store(true)
	}
}

func (c *workerContactAdmissionContext) observeLifetimeEnd() {
	select {
	case <-c.parentDone:
	case <-c.streamDone:
	case <-c.registrationDone:
	case <-c.Done():
		select {
		case <-c.parentDone:
		case <-c.streamDone:
		case <-c.registrationDone:
		default:
			return
		}
	}
	c.noteLifetimeEnd()
}

func workerContactAdmissionError(admission context.Context) error {
	if admission == nil {
		return nil
	}
	now := time.Now()
	if budget, ok := admission.(*workerContactAdmissionContext); ok {
		budget.expireIfDue(now)
	}
	return mutationDeadlineError(admission, now)
}

// WorkerContactAdmissionContext bounds admission and preserves evidence of an
// earlier lifetime end, without assuming it when both signals arrive late.
func WorkerContactAdmissionContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return workerContactBudget(parent, timeout, nil, nil)
}

func workerContactBudget(parent context.Context, timeout time.Duration, streamDone, registrationDone <-chan struct{}) (context.Context, context.CancelFunc) {
	parentDone := parent.Done()
	// Capture definite pre-budget closure before construction can be delayed.
	endedBeforeStart := false
	select {
	case <-parentDone:
		endedBeforeStart = true
	case <-streamDone:
		endedBeforeStart = true
	case <-registrationDone:
		endedBeforeStart = true
	default:
	}
	deadline := time.Now().Add(timeout)
	ownDeadline := true
	if earlier, ok := parent.Deadline(); ok && !deadline.Before(earlier) {
		deadline = earlier
		ownDeadline = false
	}
	child, cancel := context.WithCancelCause(parent)
	c := &workerContactAdmissionContext{
		Context: child, deadline: deadline, parentDone: parentDone, streamDone: streamDone,
		registrationDone: registrationDone, cancel: cancel, ownDeadline: ownDeadline,
	}
	c.endedBeforeDeadline.Store(endedBeforeStart)
	var timer *time.Timer
	if remaining := time.Until(deadline); remaining > 0 {
		if ownDeadline && (c.parentDone != nil || streamDone != nil || registrationDone != nil) {
			// Separate lifetime observation from the timer callback. The
			// observer is bounded by this admission context, including when
			// the caller finishes admission before either signal.
			// Observe already-closed lifetimes in the caller before scheduling.
			select {
			case <-c.parentDone:
				c.noteLifetimeEnd()
			case <-streamDone:
				c.noteLifetimeEnd()
			case <-registrationDone:
				c.noteLifetimeEnd()
			default:
				go c.observeLifetimeEnd()
			}
		}
		timer = time.AfterFunc(time.Until(deadline), c.expire)
	} else {
		c.expire()
	}
	return c, func() {
		if timer != nil {
			timer.Stop()
		}
		c.mu.Lock()
		c.stopped = true
		c.mu.Unlock()
		cancel(nil)
	}
}

const workerControlContactTimeout = 10 * time.Millisecond

// ScopeForWorkerControl bounds authorization and optional contact admission
// independently. Neither budget governs the mutation or receipt recovery.
func (s *Store) ScopeForWorkerControl(r *http.Request) (Scope, error) {
	request := r.Context()
	authCtx, cancelAuth := WorkerRetirementReadContext(request)
	scope, err := s.authorizedProjectScope(r.WithContext(authCtx), "write")
	deadlineErr := mutationDeadlineError(authCtx, time.Now())
	cancelAuth()
	if err != nil {
		return Scope{}, err
	}
	if deadlineErr != nil {
		return Scope{}, storageError(deadlineErr)
	}

	scope.workerContact = s.observeBoundedWorkerContact(request, scope)
	return scope, nil
}

// The request's admission deadline may be shorter than the authorized
// contact lifetime, for example when authenticating a long-lived stream.
func (s *Store) observeWorkerContactWithAdmission(admission, ctx context.Context, scope Scope) *workerContactRegistration {
	p := &s.workerContact
	canceled := func() bool {
		stopped := ctx.Err() != nil
		failed := workerContactAdmissionError(admission) != nil
		if budget, ok := admission.(*workerContactAdmissionContext); ok && budget.parentDone == ctx.Done() {
			if budget.missedLiveContact() {
				p.incomplete.Store(true)
				return true
			}
		} else if failed && !stopped && mutationDeadlineError(ctx, time.Now()) == nil {
			// Untagged callers retain the live-only check.
			p.incomplete.Store(true)
		}
		return stopped || failed
	}
	var admissionDone <-chan struct{}
	if admission != nil {
		admissionDone = admission.Done()
	}
	key, ok := contactKey(scope)
	if !ok || ctx.Done() == nil || canceled() {
		return nil
	}
	if !p.mu.lockUntil(admissionDone, ctx.Done()) {
		canceled()
		return nil
	}
	if p.closed || canceled() {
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
	principalRegs := p.principalRegistrations[key.principal].members
	if len(principalRegs) >= workerContactPrincipalRegistrationLimit ||
		needsEntry && len(p.entriesByPrincipal[key.principal].members) >= workerContactPrincipalLimit {
		sweep(principalRegs)
	}
	// Another principal's registrations cannot free this principal's
	// registration slot. Avoid a global sweep on those refusals.
	if canceled() {
		p.mu.Unlock()
		return nil
	}
	if len(p.principalRegistrations[key.principal].members) >= workerContactPrincipalRegistrationLimit {
		p.incomplete.Store(true)
		p.mu.Unlock()
		return nil
	}
	// At the per-principal key limit only that principal can make room
	// for an entry. The global registration limit still needs a global sweep.
	if globalSweepNeeded := len(p.registrations) >= workerContactRegistrationLimit ||
		needsEntry && len(p.entries) >= workerContactLimit && len(p.entriesByPrincipal[key.principal].members) < workerContactPrincipalLimit; globalSweepNeeded && !now.Before(p.nextGlobalSweep) {
		// The cancellation callbacks release slots independently. Scanning
		// ahead of them only periodically avoids repeating a full live scan
		// for each request at capacity.
		sweep(p.registrations)
		p.nextGlobalSweep = now.Add(workerContactGlobalSweepInterval)
	}
	if canceled() {
		p.mu.Unlock()
		return nil
	}
	if len(p.registrations) >= workerContactRegistrationLimit || len(p.principalRegistrations[key.principal].members) >= workerContactPrincipalRegistrationLimit ||
		len(p.cleanupSlots) >= cap(p.cleanupSlots) {
		p.incomplete.Store(true)
		p.mu.Unlock()
		return nil
	}
	entry := p.entries[key]
	if entry == nil {
		// An exhausted principal must reclaim one of its own inactive keys;
		// reclaiming someone else's would not admit the requested observation.
		principalFull := len(p.entriesByPrincipal[key.principal].members) >= workerContactPrincipalLimit
		if len(p.entries) >= workerContactLimit || principalFull {
			victim, found, covered := p.evictionCandidate(key, now)
			if !covered {
				switch {
				case principalFull:
					// Cancellation can race the earlier principal sample.
					// Recheck only this bounded principal before dropping coverage.
					sweep(p.principalRegistrations[key.principal].members)
				case !now.Before(p.nextCoverageSweep):
					// Give delayed cleanup one urgent chance independently of
					// ordinary capacity sweeps, but bound repeated global scans.
					sweep(p.registrations)
					p.nextCoverageSweep = now.Add(workerContactGlobalSweepInterval)
					p.nextGlobalSweep = p.nextCoverageSweep
				default:
					// Without a fresh recheck, preserve an existing worker's
					// only observation. Refuse just this registration, not
					// the authorized call; the missing contact leaves a gap.
					if !canceled() {
						p.incomplete.Store(true)
					}
					p.mu.Unlock()
					return nil
				}
				principalFull = len(p.entriesByPrincipal[key.principal].members) >= workerContactPrincipalLimit
				victim, found, covered = p.evictionCandidate(key, now)
			}
			if canceled() {
				p.mu.Unlock()
				return nil
			}
			// The special sweep can also expire an ended observation and
			// make room without any eviction.
			if len(p.entries) >= workerContactLimit || principalFull {
				if !found {
					p.incomplete.Store(true)
					p.mu.Unlock()
					return nil
				}
				if !covered {
					p.incomplete.Store(true)
				}
				p.remove(victim)
			}
		}
		entry = &workerContactEntry{lastSeen: now, attached: 1}
		p.insert(key, entry)
	} else {
		p.setContact(key, now, entry.attached+1)
	}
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

// evictionCandidate prefers the oldest inactive entry whose removal cannot
// lose a worker's latest timestamp. An exhausted principal must reclaim its
// own key; only that bounded bucket is walked. Global admission uses indexes.
func (p *workerContactState) evictionCandidate(incoming workerContactKey, now time.Time) (workerContactKey, bool, bool) {
	keys := p.entriesByPrincipal[incoming.principal].members
	if len(keys) < workerContactPrincipalLimit {
		return p.eviction.candidate(incoming, now)
	}
	var fallback, covered workerContactKey
	var oldest, oldestCovered *workerContactEntry
	for key := range keys {
		entry := p.entries[key]
		if entry.attached != 0 {
			continue
		}
		if oldest == nil || entry.lastSeen.Before(oldest.lastSeen) {
			fallback, oldest = key, entry
		}
		subject := key.subject()
		if (oldestCovered == nil || entry.lastSeen.Before(oldestCovered.lastSeen)) &&
			(subject == incoming.subject() && !now.Before(entry.lastSeen) ||
				p.eviction.workers[subject].preservesCoverage(key)) {
			covered, oldestCovered = key, entry
		}
	}
	if oldestCovered != nil {
		return covered, true, true
	}
	return fallback, oldest != nil, false
}

func (p *workerContactState) trackRegistrationLocked(reg *workerContactRegistration) {
	key := reg.key
	p.registrations[reg] = struct{}{}
	addPresenceMember(p.workerRegistrations, key.subject(), reg)
	addPresenceMember(p.principalRegistrations, key.principal, reg)
}

// The callback and admission-time sweep share this one-time release.
func (p *workerContactState) retireRegistrationLocked(reg *workerContactRegistration) {
	if _, tracked := p.registrations[reg]; !tracked {
		return
	}
	delete(p.registrations, reg)
	removePresenceMember(p.workerRegistrations, reg.key.subject(), reg)
	removePresenceMember(p.principalRegistrations, reg.key.principal, reg)
	p.releaseLocked(reg.key, reg.entry)
}

func (p *workerContactState) release(key workerContactKey, entry *workerContactEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseLocked(key, entry)
}

func (p *workerContactState) releaseLocked(key workerContactKey, entry *workerContactEntry) {
	if p.entries[key] == entry && entry.attached > 0 {
		p.setContact(key, entry.lastSeen, entry.attached-1)
	}
}

func (s *Store) touchWorkerContact(ctx context.Context, scope Scope) {
	s.touchWorkerContactAt(ctx, scope, time.Now)
}

func (s *Store) touchWorkerContactAt(ctx context.Context, scope Scope, clock func() time.Time) {
	s.touchWorkerContactWithAdmission(ctx, ctx, scope, clock)
}

// Refresh callers use the registration lifetime, or a child of it, as ctx.
// A tagged admission timer derived from that contact context preserves which
// ended first, even if the refresh observes both endings together.
func (s *Store) touchWorkerContactWithAdmission(admission, ctx context.Context, scope Scope, clock func() time.Time) {
	reg := scope.workerContact
	key, ok := contactKey(scope)
	if !ok || reg == nil || reg.key != key {
		return
	}
	p := &s.workerContact
	canceled := func() bool {
		admissionErr := workerContactAdmissionError(admission)
		if budget, ok := admission.(*workerContactAdmissionContext); ok && budget.parentDone == ctx.Done() {
			if budget.missedLiveContact() {
				p.incomplete.Store(true)
				return true
			}
		} else if admissionErr == context.DeadlineExceeded && mutationDeadlineError(ctx, time.Now()) == nil && mutationDeadlineError(reg.lifetime, time.Now()) == nil {
			p.incomplete.Store(true)
		}
		return admissionErr != nil || ctx.Err() != nil || reg.lifetime.Err() != nil
	}
	if !p.mu.lockUntil(admission.Done(), reg.lifetime.Done()) {
		canceled()
		return
	}
	defer p.mu.Unlock()
	// Sharing a contact key does not share a request lifetime. In particular,
	// a replacement request cannot make a delayed delivery from an old one live.
	// Record a missed admission budget even if the ended registration has
	// already been removed before this refresh acquired the lock.
	if canceled() {
		return
	}
	if _, live := p.registrations[reg]; !live {
		return
	}
	if entry := p.entries[key]; entry != nil && entry.attached > 0 {
		// Sample before the final lifetime check, so cancellation cannot
		// leave a post-lifetime timestamp in the presence record.
		at := clock()
		if !canceled() {
			p.setContact(key, at, entry.attached)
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
	p.eviction = presenceEvictionIndex{}
	p.detachedExpiry = presenceHeap{}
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

// ValidateWorkerPresenceIDs applies the transport grammar for worker selectors.
// The owning storage read can also look up bounded opaque retained identities.
func ValidateWorkerPresenceIDs(ids []string) error {
	return validateWorkerPresenceIDs(ids, 128, false)
}

// The per-ID bound also bounds aggregate input since at most 100 are accepted.
// Tabs and non-ASCII controls can occur in opaque retained IDs.
const maxRetainedWorkerPresenceIDBytes = 4096

// ValidateRetainedWorkerID checks the identity of an existing worker, not a
// request selector or the size of a notice containing that identity.
func ValidateRetainedWorkerID(id string) error {
	return validateWorkerPresenceIDs([]string{id}, maxRetainedWorkerPresenceIDBytes, true)
}

func validateWorkerPresenceIDs(ids []string, maxBytes int, allowOpaqueRetained bool) error {
	invalid := Fail("validation_failed", "Select 1-100 distinct valid worker identities.", 400)
	if len(ids) < 1 || len(ids) > 100 {
		return invalid
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		// Creation uses generated IDs; supported earlier layouts also
		// preserve opaque IDs. The authorized membership query, not the ID's
		// spelling, establishes that it is a worker in this project.
		if id == "" || len(id) > maxBytes || !utf8.ValidString(id) || strings.IndexFunc(id, func(r rune) bool {
			if allowOpaqueRetained {
				return (r < ' ' && r != '\t') || r == 0x7f
			}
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
	if err := validateWorkerPresenceIDs(ids, maxRetainedWorkerPresenceIDBytes, true); err != nil {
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
		view, err := s.sampleWorkerPresence(ctx, scope.ProjectID, ids)
		result = view
		return err
	})
	if err != nil {
		return WorkerPresence{}, err
	}
	return result, nil
}

func (s *Store) sampleWorkerPresence(ctx context.Context, projectID string, ids []string) (WorkerPresence, error) {
	p := &s.workerContact
	if !p.mu.lockContext(ctx) {
		return WorkerPresence{}, ctx.Err()
	}
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return WorkerPresence{}, err
	}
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
			for reg := range p.workerRegistrations[workerContactSubject{projectID, id}].members {
				if reg.lifetime.Err() == nil {
					keys[reg.key] = struct{}{}
				}
			}
		}
	}
	liveKeys, verifyKeys := make(map[workerContactKey]struct{}), make(map[workerContactKey]struct{})
	scan(liveKeys)
	var now time.Time
	var complete bool
	for attempts := 0; attempts < 3; attempts++ {
		// A refused admission can set the sticky gap outside this lock.
		// Bracket the sample with both the gap flag and live keys.
		incomplete := p.incomplete.Load()
		evaluated := time.Now()
		scan(verifyKeys)
		if incomplete == p.incomplete.Load() && maps.Equal(liveKeys, verifyKeys) {
			complete = !incomplete
			now = evaluated
			break
		}
		liveKeys, verifyKeys = verifyKeys, liveKeys
	}
	if now.IsZero() {
		return WorkerPresence{}, Fail("overloaded", "Worker presence changed during sampling; retry the read.", 503)
	}
	result := WorkerPresence{ProjectID: projectID, EvaluatedAt: now.UTC(), ObservedSince: p.since.UTC(), Complete: complete, Items: make([]WorkerPresenceItem, len(ids))}
	for i, id := range ids {
		result.Items[i].WorkerID = id
	}
	for key := range liveKeys {
		result.Items[positions[key.worker]].Attached = true
	}
	cutoff := now.Add(-workerContactRetention)
	for index, id := range ids {
		for key := range p.entriesByWorker[workerContactSubject{projectID, id}].members {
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

type presenceHeapItem struct {
	key workerContactKey
	at  time.Time
}

// One indexed node per eligible key. Updates and evictions never retain stale
// generations, so the index stays bounded by the contact entry limits.
type presenceHeap struct {
	items  []presenceHeapItem
	index  map[workerContactKey]int
	newest bool
}

func (h presenceHeap) Len() int { return len(h.items) }
func (h presenceHeap) Less(i, j int) bool {
	if h.newest {
		return h.items[i].at.After(h.items[j].at)
	}
	return h.items[i].at.Before(h.items[j].at)
}
func (h presenceHeap) Swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	h.index[h.items[i].key], h.index[h.items[j].key] = i, j
}
func (h *presenceHeap) Push(x any) {
	item := x.(presenceHeapItem)
	if h.index == nil {
		h.index = make(map[workerContactKey]int)
	}
	h.index[item.key] = h.Len()
	h.items = append(h.items, item)
}
func (h *presenceHeap) Pop() any {
	n := h.Len() - 1
	item := h.items[n]
	h.items[n] = presenceHeapItem{}
	h.items = h.items[:n]
	delete(h.index, item.key)
	if n == 0 {
		h.items, h.index = nil, nil
	} else if cap(h.items) > 64 && n <= cap(h.items)/4 {
		// Preserve heap order but release the old backing array and map
		// after a large drop in occupancy. The quarter-full threshold
		// amortizes copying under ordinary admission and expiry churn.
		items := make([]presenceHeapItem, n)
		copy(items, h.items)
		h.items = items
		h.index = make(map[workerContactKey]int, n)
		for i, current := range items {
			h.index[current.key] = i
		}
	}
	return item
}
func (h *presenceHeap) set(item presenceHeapItem) {
	if i, found := h.index[item.key]; found {
		h.items[i] = item
		heap.Fix(h, i)
		return
	}
	heap.Push(h, item)
}
func (h *presenceHeap) discard(key workerContactKey) {
	if i, found := h.index[key]; found {
		heap.Remove(h, i)
	}
}

type presenceWorkerEviction struct {
	inactive                            presenceHeap
	latest                              presenceHeap
	candidate                           presenceHeapItem
	inactiveCandidate, coveredCandidate bool
}

// Only a worker's unique newest entry can lose coverage on eviction. If the
// oldest inactive entry is that unique newest entry, this worker contributes
// no ordinary coverage-preserving candidate.
func (g *presenceWorkerEviction) preservesCoverage(key workerContactKey) bool {
	if len(g.latest.items) == 0 {
		return false
	}
	x := g.latest.items
	return x[0].key != key || len(x) > 1 && x[1].at.Equal(x[0].at) || len(x) > 2 && x[2].at.Equal(x[0].at)
}

type presenceEvictionIndex struct {
	workers  map[workerContactSubject]*presenceWorkerEviction
	fallback presenceHeap
	covered  presenceHeap
}

// Update only the changed worker's two candidate contributions. All
// activity and registration changes holding the tracker lock go through here.
func (p *presenceEvictionIndex) update(key workerContactKey, entry *workerContactEntry) {
	subject := key.subject()
	g := p.workers[subject]
	if g == nil {
		if entry == nil {
			return
		}
		if p.workers == nil {
			p.workers = make(map[workerContactSubject]*presenceWorkerEviction)
		}
		g = &presenceWorkerEviction{latest: presenceHeap{newest: true}}
		p.workers[subject] = g
	}
	if entry == nil {
		g.latest.discard(key)
		g.inactive.discard(key)
	} else {
		item := presenceHeapItem{key, entry.lastSeen}
		g.latest.set(item)
		if entry.attached == 0 {
			g.inactive.set(item)
		} else {
			g.inactive.discard(key)
		}
	}
	var candidate presenceHeapItem
	inactive := g.inactive.Len() != 0
	covered := false
	if inactive {
		candidate = g.inactive.items[0]
		covered = g.preservesCoverage(candidate.key)
	}
	syncPresenceCandidate(&p.fallback, g.candidate, g.inactiveCandidate, candidate, inactive)
	syncPresenceCandidate(&p.covered, g.candidate, g.coveredCandidate, candidate, covered)
	g.candidate, g.inactiveCandidate, g.coveredCandidate = candidate, inactive, covered
	if g.latest.Len() == 0 {
		delete(p.workers, subject)
	}
}

func syncPresenceCandidate(h *presenceHeap, before presenceHeapItem, had bool, after presenceHeapItem, has bool) {
	if had && (!has || before.key != after.key) {
		h.discard(before.key)
	}
	if has && (!had || before.key != after.key || !before.at.Equal(after.at)) {
		h.set(after)
	}
}

func (p *presenceEvictionIndex) candidate(incoming workerContactKey, now time.Time) (workerContactKey, bool, bool) {
	if p.fallback.Len() == 0 {
		return workerContactKey{}, false, false
	}
	var oldest presenceHeapItem
	preserves := p.covered.Len() != 0
	if preserves {
		oldest = p.covered.items[0]
	}
	// The incoming observation can also replace the latest contact for its
	// own worker, provided its sample does not move that worker backward.
	if g := p.workers[incoming.subject()]; g != nil && g.inactive.Len() != 0 {
		sameWorker := g.inactive.items[0]
		if !now.Before(sameWorker.at) && (!preserves || sameWorker.at.Before(oldest.at)) {
			oldest, preserves = sameWorker, true
		}
	}
	if !preserves {
		oldest = p.fallback.items[0]
	}
	return oldest.key, true, preserves
}
