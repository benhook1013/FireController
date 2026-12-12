package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// LifecycleSyncOptions are trusted process configuration, never browser or
// worker instructions. Clock and wait injection make cadence proof deterministic.
type LifecycleSyncOptions struct {
	// CadenceShadow explicitly enables aggregate diagnostics; it never changes cadence.
	CadenceShadow bool
	// BatchMetadata is opt-in; ordinary cadence and individual hints are unchanged.
	BatchMetadata bool
	// QualifyMetadataPair admits one natural diagnostic per account; never publishes probe facts.
	QualifyMetadataPair bool
	// BatchCIWitnesses is opt-in; no daemon configuration enables it by default.
	BatchCIWitnesses  bool
	QualifyCIBatching bool
	Now               func() time.Time
	Wait              func(context.Context, time.Duration) error
	// WebhookHints means signed GitHub webhooks wake the metadata and CI lanes, so
	// periodic polling of open pull requests is only a slow fallback.
	WebhookHints                                             bool
	OpenInterval, ClosedInterval, MergedInterval, CIInterval time.Duration
	ScanInterval                                             time.Duration
	// StatePath, when set, keeps the observed schedule across a graceful
	// restart (see lifecycle_persist.go). Empty keeps it in memory only.
	StatePath string
}

func lifecycleOptions(options []LifecycleSyncOptions) (LifecycleSyncOptions, error) {
	// Merged pull requests are terminal and closed ones rarely reopen; webhook
	// hints still wake either lane, so periodic polling of them is nearly off.
	c := LifecycleSyncOptions{Now: time.Now, Wait: lifecycleWait, OpenInterval: time.Minute, ClosedInterval: time.Hour, MergedInterval: 30 * 24 * time.Hour, CIInterval: 5 * time.Minute, ScanInterval: time.Second}
	if len(options) > 1 {
		return c, invalid()
	}
	if len(options) == 1 {
		o := options[0]
		if o.WebhookHints {
			c.WebhookHints = true
			c.OpenInterval, c.CIInterval = webhookFallbackOpenInterval, webhookFallbackCIInterval
		}
		c.CadenceShadow = o.CadenceShadow
		c.BatchMetadata = o.BatchMetadata
		c.QualifyMetadataPair = o.QualifyMetadataPair
		if c.BatchMetadata && c.QualifyMetadataPair {
			return c, invalid()
		}
		c.StatePath = o.StatePath
		c.BatchCIWitnesses = o.BatchCIWitnesses
		c.QualifyCIBatching = o.QualifyCIBatching
		if c.BatchCIWitnesses && c.QualifyCIBatching {
			return c, invalid()
		}
		if o.Now != nil {
			c.Now = o.Now
		}
		if o.Wait != nil {
			c.Wait = o.Wait
		}
		for _, p := range []struct {
			dst   *time.Duration
			value time.Duration
		}{{&c.OpenInterval, o.OpenInterval}, {&c.ClosedInterval, o.ClosedInterval}, {&c.MergedInterval, o.MergedInterval}, {&c.CIInterval, o.CIInterval}, {&c.ScanInterval, o.ScanInterval}} {
			if p.value < 0 {
				return c, invalid()
			}
			if p.value > 0 {
				*p.dst = p.value
			}
		}
	}
	return c, nil
}

const (
	webhookFallbackOpenInterval = 10 * time.Minute
	webhookFallbackCIInterval   = 15 * time.Minute
)

func lifecycleWait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type lifecycleKey struct {
	project string
	number  int64
}
type lifecycleDue struct {
	hints                                              [2]lifecycleHint
	checkedAt, successAt, ciCheckedAt, hostedCheckedAt time.Time
	ciError, hostedError                               string
	hostedHead, hostedState                            string
	baseSHA, baseRef                                   string
	lastErrorCode                                      string
	next, ci, enrichmentNext                           time.Time
	head                                               string
	ciHead, ciBaseSHA, ciBaseRef                       string
	ciCommit                                           string
	ciGateRef, ciGateState                             string
	ciRequiredChecks, ciFailedChecks                   int64
	// ciRequiredNames lists the required check contexts the current verdict
	// was judged on, each followed by a NUL ("" when unknown; "\x00" for
	// none), keeping lifecycleDue comparable. Webhook admission uses them to
	// skip events about other checks.
	ciRequiredNames                                      string
	enrichmentHead, enrichmentBaseSHA, enrichmentBaseRef string
	enrichmentError                                      string
	// merged records the last successful metadata read found the PR merged.
	merged bool
}
type lifecycleAccount struct {
	lastErrorCode string
	until         time.Time
	backoff       time.Duration
}
type lifecycleLane uint8

const (
	lifecycleMetadata lifecycleLane = iota
	lifecycleEnrichment
	healthyHostedInterval = 5 * time.Minute
)

type lifecycleLaneSchedule struct {
	lastProject string
	lastPull    map[string]int64
	projects    map[string]bool
	accounts    map[string]bool
}
type lifecycleSchedule struct {
	ciFailureLogBusy             map[string]bool
	qualificationClaimed         map[string]bool
	metadataQualificationClaimed map[string]bool
	sharing                      lifecycleSharingTelemetry
	batching                     lifecycleBatchTelemetry
	shadowNext                   time.Time
	demandShadowNext             time.Time
	readers                      map[string]TargetReader
	watches                      map[ciWatchKey]*ciWatchEntry
	watchers                     map[*ciWatchSubscription]bool
	watchPrincipals              map[string]int
	watchTurn                    bool
	startedAt                    time.Time
	claim                        chan struct{}
	mu                           sync.Mutex
	lanes                        [2]lifecycleLaneSchedule
	due                          map[lifecycleKey]lifecycleDue
	accounts                     map[string]lifecycleAccount
	options                      LifecycleSyncOptions
}
type lifecycleTarget struct {
	cohortOwned        bool
	ciPreparedBatch    bool
	prepared           *lifecyclePrepared
	cohort             *reviewprovider.CIGateCohort
	watch              *ciWatchClaim
	hintGeneration     uint64
	retainCIHint       bool
	forceCI            bool
	ciOnly             bool
	project, account   string
	repositoryName     string
	repository, number int64
	configuration      Configuration
	fingerprint        string
	pins               map[int64]reviews.SourceMetadataPin
	reader             TargetReader
	due                lifecycleDue
	lane               lifecycleLane
	comparison         lifecycleComparison
	wakeComparison     lifecycleComparison
	hostedRefusal      string
}

type lifecycleComparison struct{ head, baseSHA, baseRef, state string }

func newLifecycleSchedule(c LifecycleSyncOptions) *lifecycleSchedule {
	s := &lifecycleSchedule{startedAt: c.Now(), claim: make(chan struct{}, 1), due: map[lifecycleKey]lifecycleDue{}, accounts: map[string]lifecycleAccount{}, options: c}
	for i := range s.lanes {
		s.lanes[i] = lifecycleLaneSchedule{lastPull: map[string]int64{}, projects: map[string]bool{}, accounts: map[string]bool{}}
	}
	return s
}

// StartLifecycleSync observes only already visible, configured PRs. It creates
// no requests, actor receipts, reviews or allowance observations. Review pause
// deliberately does not participate; the daemon retains its restore hold gate.
func (e *Engine) StartLifecycleSync(ctx context.Context, readers map[string]TargetReader, options ...LifecycleSyncOptions) (<-chan error, error) {
	if ctx == nil || e == nil || e.store == nil {
		return nil, invalid()
	}
	c, err := lifecycleOptions(options)
	if err != nil {
		return nil, err
	}
	if len(readers) == 0 || e.publishAttempt == nil {
		return nil, nil
	}
	owned := make(map[string]TargetReader, len(readers))
	for id, r := range readers {
		if _, ok := e.capabilities[id]; !ok || r == nil || reflect.ValueOf(r).Kind() == reflect.Pointer && reflect.ValueOf(r).IsNil() {
			return nil, invalid()
		}
		owned[id] = r
	}
	e.lifecycleMu.Lock()
	if !e.lifecycleRunning.CompareAndSwap(false, true) {
		e.lifecycleMu.Unlock()
		return nil, conflict()
	}
	s := newLifecycleSchedule(c)
	s.readers = owned
	if restored := s.restore(c.StatePath); restored > 0 {
		restored = e.dropStaleRestored(ctx, s)
		slog.Info("lifecycle schedule restored", "pulls", restored)
	}
	e.lifecycleSchedule = s
	e.lifecycleMu.Unlock()
	done := make(chan error, 1)
	go func() {
		workerCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		results := make(chan error, 4)
		// Reserve cheap workers: no number of slow initial CI/history reads can
		// occupy all four slots and prevent lifecycle checks from progressing.
		for i := range 4 {
			lane := lifecycleLane(i / 2)
			go func() { results <- e.lifecycleLoop(workerCtx, owned, s, lane) }()
		}
		var first error
		for range 4 {
			if err := <-results; err != nil && first == nil {
				first = err
				cancel()
			}
		}
		e.lifecycleMu.Lock()
		e.lifecycleRunning.Store(false)
		e.lifecycleMu.Unlock()
		s.saveLogged(c.StatePath)
		s.mu.Lock()
		for sub := range s.watchers {
			select {
			case sub.changed <- struct{}{}:
			default:
			}
		}
		s.mu.Unlock()
		done <- first
		close(done)
	}()
	return done, nil
}

func (e *Engine) lifecycleLoop(ctx context.Context, readers map[string]TargetReader, s *lifecycleSchedule, lane lifecycleLane) error {
	for ctx.Err() == nil {
		var target *lifecycleTarget
		err := retrySourceRefreshLocal(ctx, func() error { var err error; target, err = e.claimLifecycleLane(ctx, readers, s, lane); return err })
		if err == nil && target != nil {
			err = e.observeLifecycleCohort(ctx, *target, readers, s)
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			// The refusal below is deliberately generic; keep the cause in the
			// operator log, or a stuck CI observer cannot be diagnosed.
			slog.Warn("lifecycle sync stopped", "claimed", target != nil, "error", err)
			return core.Fail("lifecycle_sync_persistence_failed", "Automatic source observation stopped because local state is unavailable.", 503)
		}
		if target == nil {
			if err = s.options.Wait(ctx, s.options.ScanInterval); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
	return nil
}

func (e *Engine) claimLifecycleLane(ctx context.Context, readers map[string]TargetReader, s *lifecycleSchedule, lane lifecycleLane) (*lifecycleTarget, error) {
	return e.claimLifecycleMember(ctx, readers, s, lane, nil)
}

func (e *Engine) claimLifecycleMember(ctx context.Context, readers map[string]TargetReader, s *lifecycleSchedule, lane lifecycleLane, owner *lifecycleTarget) (*lifecycleTarget, error) {
	select {
	case s.claim <- struct{}{}:
		defer func() { <-s.claim }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	last := s.lanes[lane].lastProject
	watchFirst := owner == nil && lane == lifecycleEnrichment && s.watchTurn
	s.mu.Unlock()
	if watchFirst {
		if target, err := e.claimCIWatch(ctx, readers, s); target != nil || err != nil {
			if target != nil {
				s.mu.Lock()
				s.watchTurn = false
				s.mu.Unlock()
			}
			return target, err
		}
	}
	type project struct {
		id, repositoryName   string
		revision, repository int64
		config               Configuration
		invalid              bool
	}
	var projects []project
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT p.id,c.revision,c.body_json,p.github_repository_id,p.repository FROM projects p JOIN review_execution_config c ON c.project_id=p.id AND c.revision=(SELECT MAX(current.revision) FROM review_execution_config current WHERE current.project_id=p.id) ORDER BY (p.id<=?),p.id LIMIT 64`, last)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p project
			var body any
			if err = rows.Scan(&p.id, &p.revision, &body, &p.repository, &p.repositoryName); err != nil {
				return err
			}
			p.config, err = readLifecycleConfigurationBody(ctx, tx, p.id, body)
			p.invalid = err != nil
			projects = append(projects, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if owner != nil && p.id != owner.project {
			continue
		}
		s.mu.Lock()
		s.lanes[lane].lastProject = p.id
		s.mu.Unlock()
		if p.invalid {
			continue
		}
		cap, ok := e.capabilities[p.config.CapabilityID]
		if !ok || readers[p.config.CapabilityID] == nil || e.validateConfiguration(p.config) != nil {
			continue
		}
		if lane == lifecycleEnrichment {
			_, ci := readers[p.config.CapabilityID].(sourceCIReader)
			_, gateCI := readers[p.config.CapabilityID].(ciGateReader)
			ci = ci || gateCI
			_, hosted := readers[p.config.CapabilityID].(ExternalHostedReader)
			if !ci && !hosted {
				continue
			}
		}
		account := cap.Provider + "\x00" + cap.Account
		now := s.options.Now()
		s.mu.Lock()
		a := s.accounts[account]
		busy := s.lanes[lane].projects[p.id] || s.lanes[lane].accounts[account] || now.Before(a.until)
		s.mu.Unlock()
		if owner != nil {
			busy = account != owner.account || p.config.CapabilityID != owner.configuration.CapabilityID || cap.Fingerprint != owner.fingerprint || !reflect.DeepEqual(p.config, owner.configuration) || now.Before(a.until)
		}
		if busy {
			continue
		}
		var numbers []int64
		err = e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `SELECT c.number FROM json_each(?2) q
 JOIN review_current_pulls c ON c.project_id=?1 AND c.number=q.value
 WHERE NOT EXISTS (SELECT 1 FROM review_current_retired r WHERE r.project_id=c.project_id AND r.number=c.number)
 ORDER BY q.key`, p.id, encoded(p.config.Queue))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var n int64
				if err = rows.Scan(&n); err != nil {
					return err
				}
				numbers = append(numbers, n)
			}
			return rows.Err()
		})
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		// Preserve hint generations while either lane still owns a project claim.
		if !s.lanes[lifecycleMetadata].projects[p.id] && !s.lanes[lifecycleEnrichment].projects[p.id] {
			visible := make(map[int64]bool, len(numbers))
			for _, number := range numbers {
				visible[number] = true
			}
			for k := range s.due {
				if k.project == p.id && !visible[k.number] {
					delete(s.due, k)
				}
			}
		}
		start := slices.Index(numbers, s.lanes[lane].lastPull[p.id]) + 1
		var number int64
		var due lifecycleDue
		var hinted bool
		var ordinaryDue bool
		for offset := range len(numbers) {
			n := numbers[(start+offset)%len(numbers)]
			d := s.due[lifecycleKey{p.id, n}]
			if owner != nil && (n == owner.number || lane == lifecycleEnrichment && !periodicCohortDue(d, now) || lane == lifecycleMetadata && !periodicMetadataDue(d, now)) {
				continue
			}
			next := d.next
			changed := false
			if lane == lifecycleEnrichment {
				next = d.enrichmentNext
				changed = d.head != "" && (d.head != d.enrichmentHead || d.baseSHA != d.enrichmentBaseSHA || d.baseRef != d.enrichmentBaseRef)
			}
			hint := d.hints[lane]
			eventDue := hint.wanted != hint.done && (hint.attemptAt.IsZero() || !now.Before(hint.attemptAt.Add(5*time.Second)))
			if changed || !now.Before(next) || eventDue {
				number, due = n, d
				hinted = eventDue
				ordinaryDue = changed || !now.Before(next)
				break
			}
		}
		s.mu.Unlock()
		if number == 0 {
			continue
		}
		var pins map[int64]reviews.SourceMetadataPin
		var comparison lifecycleComparison
		_, hosted := readers[p.config.CapabilityID].(ExternalHostedReader)
		checkFrontier := hosted && lane == lifecycleEnrichment && !(hinted && !ordinaryDue)
		pin := func(ctx context.Context, tx *sql.Tx) error {
			var err error
			pins, err = reviews.PinSourceMetadata(ctx, tx, p.id, []int64{number})
			if err == nil && len(pins) > 0 {
				comparison, err = readLifecycleComparison(ctx, tx, p.id, number)
			}
			return err
		}
		hostedRefusal := ""
		refuseFrontier := func(err error) bool {
			var failure *core.Error
			if errors.As(err, &failure) && (failure.Code == "observation_conflict" || failure.Code == "validation_failed") {
				hostedRefusal = failure.Code
				return true
			}
			return false
		}
		var frontierReady bool
		err = e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if err := pin(ctx, tx); err != nil || len(pins) == 0 || !checkFrontier {
				return err
			}
			var err error
			frontierReady, err = reviews.ExternalHostedFrontierReady(ctx, tx, p.id, p.repository, number)
			if refuseFrontier(err) {
				return nil
			}
			return err
		})
		if err == nil && len(pins) > 0 && checkFrontier && !frontierReady && hostedRefusal == "" {
			err = e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				if err := pin(ctx, tx); err != nil || len(pins) == 0 {
					return err
				}
				_, err := reviews.InitializeExternalHostedFrontier(ctx, tx, p.id, p.repository, number)
				return err
			})
			if refuseFrontier(err) {
				err = e.readAdmission(ctx, pin)
			}
		}
		if err != nil {
			if ctx.Err() == nil && lifecycleStoredStateCode(err, p.id, number) != "" {
				s.holdStoredState(p.id, number, lane, lifecycleComparison{head: due.head, baseSHA: due.baseSHA, baseRef: due.baseRef}, err)
				s.mu.Lock()
				s.lanes[lane].lastPull[p.id] = number
				if hinted {
					// This failed claim consumed only its selected hint. Leaving it
					// pending would bypass the malformed target's retry cadence.
					key := lifecycleKey{p.id, number}
					current := s.due[key]
					current.hints[lane].done = max(current.hints[lane].done, due.hints[lane].wanted)
					current.hints[lane].attemptAt = now
					s.due[key] = current
				}
				s.mu.Unlock()
				continue
			}
			return nil, err
		}

		if len(pins) == 0 {
			continue
		}
		s.mu.Lock()
		// The other lane may establish account cooldown while source pins are read.
		now = s.options.Now()
		if now.Before(s.accounts[account].until) {
			s.mu.Unlock()
			continue
		}
		if hinted && lane == lifecycleEnrichment && due.hints[lane].head != comparison.head {
			// The CI event selected an older stored head. Do not spend reads on
			// a later comparison merely because that event was queued first.
			key := lifecycleKey{p.id, number}
			current := s.due[key]
			current.hints[lane].done = max(current.hints[lane].done, due.hints[lane].wanted)
			s.due[key] = current
			if !ordinaryDue {
				s.mu.Unlock()
				continue
			}
			hinted = false
		}
		generation := uint64(0)
		if hinted {
			generation = due.hints[lane].wanted
			key := lifecycleKey{p.id, number}
			current := s.due[key]
			current.hints[lane].attemptAt = now
			s.due[key] = current
		}
		s.lanes[lane].projects[p.id] = true
		s.lanes[lane].accounts[account] = true
		s.lanes[lane].lastPull[p.id] = number
		if lane == lifecycleEnrichment {
			// Idle workers cannot spend the next watch's turn while another
			// claim owns its project/account. Only admitted work advances it.
			s.watchTurn = true
		}
		s.mu.Unlock()
		return &lifecycleTarget{project: p.id, account: account, repository: p.repository, repositoryName: p.repositoryName, number: number, configuration: p.config, fingerprint: cap.Fingerprint, hostedRefusal: hostedRefusal, pins: pins, reader: readers[p.config.CapabilityID], due: due, lane: lane, comparison: comparison, wakeComparison: lifecycleComparison{head: due.head, baseSHA: due.baseSHA, baseRef: due.baseRef}, hintGeneration: generation, forceCI: hinted && lane == lifecycleEnrichment, ciOnly: hinted && lane == lifecycleEnrichment && !ordinaryDue}, nil
	}
	if owner == nil && lane == lifecycleEnrichment && !watchFirst {
		target, err := e.claimCIWatch(ctx, readers, s)
		if target != nil {
			s.mu.Lock()
			s.watchTurn = false
			s.mu.Unlock()
		}
		return target, err
	}
	return nil, nil
}

func lifecycleProviderDelay(err error, previous time.Duration) time.Duration {
	if !reviewprovider.GitHubBackoffEligible(err) {
		return 0
	}
	delay := min(max(previous*2, 30*time.Second), 5*time.Minute)
	var failure *reviewprovider.Error
	if errors.As(err, &failure) && failure.RetryAfterSeconds > 0 {
		delay = max(delay, time.Duration(min(failure.RetryAfterSeconds, int64(24*time.Hour/time.Second)))*time.Second)
	}
	return delay
}

func (s *lifecycleSchedule) finish(target lifecycleTarget, state, head string, ci, published bool, providerErr error) {
	now := s.options.Now()
	interval := s.options.OpenInterval
	if state == "closed" {
		interval = s.options.ClosedInterval
	}
	if state == "merged" {
		interval = s.options.MergedInterval
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	errorCode, delay := s.finishAccountLocked(target, providerErr, now)
	interval = max(interval, delay)
	// Merge only fields owned by this lane. The other lane may have completed
	// after this target was claimed; copying its old due snapshot would lose it.
	key := lifecycleKey{target.project, target.number}
	due := s.due[key]
	// A hint delivered while provider work runs has a later generation. Finish
	// only the claimed generation, preserving that later request for another tick.
	if !target.retainCIHint {
		due.hints[target.lane].done = max(due.hints[target.lane].done, target.hintGeneration)
	}
	if target.lane == lifecycleMetadata {
		due.checkedAt, due.lastErrorCode, due.next = now, errorCode, now.Add(interval)
		if state != "" && providerErr == nil {
			due.merged = state == "merged"
		}
		if published {
			due.successAt = target.due.successAt
			due.head, due.baseSHA, due.baseRef = head, target.due.baseSHA, target.due.baseRef
			if due.ciHead != head || due.ciBaseSHA != due.baseSHA || due.ciBaseRef != due.baseRef {
				due.ciCommit = ""
			}
		}
	} else {
		if !target.ciOnly {
			due.enrichmentNext = now.Add(interval)
			due.enrichmentError = errorCode
		} else if lifecycleLocalErrorCode(providerErr) != "" || published && ci && strings.HasPrefix(due.enrichmentError, "controller_") {
			due.enrichmentError = errorCode
		}
		// Consume only the scheduler comparison that caused this claim,
		// including when nothing publishes. A newer comparison or webhook
		// generation arriving in flight must remain eligible for its own turn.
		due.enrichmentHead, due.enrichmentBaseSHA, due.enrichmentBaseRef = target.wakeComparison.head, target.wakeComparison.baseSHA, target.wakeComparison.baseRef
		if published && ci {
			due.ci = now.Add(s.options.CIInterval)
			due.ciHead, due.ciBaseSHA, due.ciBaseRef = head, target.due.baseSHA, target.due.baseRef
			due.ciCommit = target.due.ciCommit
			due.ciGateRef, due.ciGateState = target.due.ciGateRef, target.due.ciGateState
			due.ciRequiredChecks, due.ciFailedChecks = target.due.ciRequiredChecks, target.due.ciFailedChecks
			due.ciRequiredNames = target.due.ciRequiredNames
			due.ciCheckedAt, due.ciError = target.due.ciCheckedAt, target.due.ciError
		}
		if published && !target.ciOnly && !target.due.hostedCheckedAt.IsZero() {
			due.hostedCheckedAt, due.hostedError = target.due.hostedCheckedAt, target.due.hostedError
			due.hostedHead, due.hostedState = target.due.hostedHead, target.due.hostedState
		}
		if published && !target.ciOnly && state == "open" && providerErr == nil && !due.hostedCheckedAt.IsZero() && due.hostedError == "" {
			// An unchanged, healthy comparison has no enrichment work until
			// either evidence deadline. Webhook hints and moved comparisons
			// can still claim the lane before this fallback.
			due.enrichmentNext = due.hostedCheckedAt.Add(healthyHostedInterval)
			if !due.ci.IsZero() && due.ci.Before(due.enrichmentNext) {
				due.enrichmentNext = due.ci
			}
			if earliest := now.Add(interval); earliest.After(due.enrichmentNext) {
				due.enrichmentNext = earliest
			}
		}
	}
	s.due[key] = due
}

func readLifecycleComparison(ctx context.Context, tx *sql.Tx, project string, number int64) (lifecycleComparison, error) {
	var c lifecycleComparison
	err := tx.QueryRowContext(ctx, `SELECT v.head_sha,v.base_sha,v.base_ref,v.state FROM review_current_pulls p JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision WHERE p.project_id=? AND p.number=?`, project, number).Scan(&c.head, &c.baseSHA, &c.baseRef, &c.state)
	return c, err
}

func (s *lifecycleSchedule) finishAccountLocked(target lifecycleTarget, providerErr error, now time.Time) (string, time.Duration) {
	var delay time.Duration
	a := s.accounts[target.account]
	if !target.cohortOwned {
		delete(s.lanes[target.lane].projects, target.project)
		delete(s.lanes[target.lane].accounts, target.account)
	}
	errorCode := lifecycleErrorCode(providerErr)
	if reviewprovider.GitHubBackoffEligible(providerErr) {
		a.lastErrorCode = errorCode
		a.backoff = lifecycleProviderDelay(providerErr, a.backoff)
		a.until = maxObservationTime(a.until, now.Add(a.backoff))
		delay = a.backoff
		slog.Warn("GitHub observer account cooldown", "project_id", target.project, "pull", target.number,
			"reason", errorCode, "delay_ms", delay.Milliseconds())
	} else {
		if code := lifecycleLocalErrorCode(providerErr); code != "" {
			slog.Info("Controller observer check interrupted", "project_id", target.project, "pull", target.number,
				"reason", code, "shared_cooldown_applied", false)
		}
		if !now.Before(a.until) {
			a = lifecycleAccount{}
		}
	}
	s.accounts[target.account] = a
	return errorCode, delay
}

// The claim guard covers bounded local selection and pins only, never provider
// I/O. Project and account reservations prevent duplicate ticks or slot hogging.
func (e *Engine) claimLifecycle(ctx context.Context, readers map[string]TargetReader, s *lifecycleSchedule) (*lifecycleTarget, error) {
	return e.claimLifecycleLane(ctx, readers, s, lifecycleMetadata)
}
