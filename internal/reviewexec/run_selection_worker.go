package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviews"
	"math"
	"reflect"
	"slices"
	"sync"
	"time"
)

// runSourceBudget bounds cumulative source acquisition, excluding local SQL
// admission and its retry backoff. It lives only for one selection phase.
type runSourceBudget struct{ remaining time.Duration }

func (b *runSourceBudget) read(ctx context.Context, read func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.remaining <= 0 {
		return errRunSourceBudget
	}
	started := time.Now()
	sourceCtx, cancel := context.WithTimeout(ctx, b.remaining)
	defer cancel()
	err := read(sourceCtx)
	b.remaining -= time.Since(started)
	// A reader that returns success after its deadline still has no usable
	// source result. Parent cancellation wins; check before canceling our own
	// context, including elapsed exhaustion before timer delivery catches up.
	if err := ctx.Err(); err != nil {
		return err
	}
	if sourceCtx.Err() != nil {
		if errors.Is(sourceCtx.Err(), context.DeadlineExceeded) {
			return errRunSourceBudget
		}
		return sourceCtx.Err()
	}
	if b.remaining <= 0 {
		return errRunSourceBudget
	}
	return err
}

// runReads coalesces source identities only within one bounded selection phase.
type runReads struct {
	reader  TargetReader
	repos   map[int64]reviewprovider.Repository
	pulls   map[string]map[int64]reviewprovider.Pull
	parents map[string]reviewprovider.Pull
}

func (r *runReads) Repository(ctx context.Context, id int64) (reviewprovider.Repository, error) {
	if v, ok := r.repos[id]; ok {
		return v, nil
	}
	v, err := r.reader.Repository(ctx, id)
	if err == nil {
		r.repos[id] = v
	}
	return v, err
}
func (r *runReads) Pull(ctx context.Context, repo string, n int64) (reviewprovider.Pull, error) {
	if v, ok := r.pulls[repo][n]; ok {
		return v, nil
	}
	v, err := r.reader.Pull(ctx, repo, n)
	if err == nil {
		if r.pulls[repo] == nil {
			r.pulls[repo] = map[int64]reviewprovider.Pull{}
		}
		r.pulls[repo][n] = v
	}
	return v, err
}

type runPullResult struct {
	pull reviewprovider.Pull
	err  error
}

// At most four raw metadata GETs are in flight per selection (eight across its
// two workers). Results remain ordered; only joined successes enter phase-local
// caches. Lookahead never supplies a selection or publication by itself.
func (r *runReads) pullWindow(ctx context.Context, repo string, repositoryID int64, numbers []int64) []runPullResult {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]runPullResult, len(numbers))
	completed := make([]chan struct{}, len(numbers))
	var workers sync.WaitGroup
	for i, number := range numbers {
		completed[i] = make(chan struct{})
		if value, ok := r.pulls[repo][number]; ok {
			results[i].pull = value
			close(completed[i])
			continue
		}
		workers.Go(func() {
			defer close(completed[i])
			results[i].pull, results[i].err = r.reader.Pull(ctx, repo, number)
		})
	}
	consumed := len(numbers)
	for i, number := range numbers {
		select {
		case <-ctx.Done():
			consumed = i
		case <-completed[i]:
			result := results[i]
			if result.err == nil && sameTarget(result.pull, repositoryID, number) && result.pull.Merged && result.pull.State == "closed" {
				continue
			}
			// A live/closed-unmerged candidate (or ordered error) needs local
			// evaluation before any farther source work can matter. Cancel
			// discarded lookahead, including a slow reader, then join it.
			consumed = i + 1
		}
		cancel()
		break
	}
	workers.Wait()
	results = results[:consumed]
	for i, result := range results {
		if result.err == nil {
			if r.pulls[repo] == nil {
				r.pulls[repo] = map[int64]reviewprovider.Pull{}
			}
			r.pulls[repo][numbers[i]] = result.pull
		}
	}
	return results
}

func (r *runReads) ParentPull(ctx context.Context, repository, branch string) (reviewprovider.Pull, error) {
	key := repository + "\x00" + branch
	if value, ok := r.parents[key]; ok {
		return value, nil
	}
	reader, ok := r.reader.(ParentReader)
	if !ok {
		return reviewprovider.Pull{}, sourceHold("parent_unavailable")
	}
	value, err := reader.ParentPull(ctx, repository, branch)
	if err == nil {
		if r.parents == nil {
			r.parents = map[string]reviewprovider.Pull{}
		}
		r.parents[key] = value
		if value.Number > 0 {
			if r.pulls[repository] == nil {
				r.pulls[repository] = map[int64]reviewprovider.Pull{}
			}
			r.pulls[repository][value.Number] = value
		}
	}
	return value, err
}

type runChoice struct {
	state, reason            string
	sourceReason             string
	prefix                   []SourcePlan
	sourcePrefixComplete     bool
	number                   int64
	head                     string
	automaticQueueLimit      *int
	automaticGrantBlocked    bool
	claimAutomaticQueueLimit *int
	automaticBasisRevision   int64
	automaticPullScheduling  []int64
	automaticGrantRevisions  []int64
	automaticRouteSequence   int64
}

// retryRunSelectionLocal retains completed source reads while only retrying
// transient local admission. Each transaction keeps its own bounded context.
func retryRunSelectionLocal(ctx context.Context, local func() error) error {
	delay := 100 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := local()
		var failure *core.Error
		if automaticProjectRefused(err) || !errors.As(err, &failure) || failure.Code != "overloaded" {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, time.Second)
	}
}

// retryRunSelectionRead preserves brief contention recovery without letting a
// repeatedly expired prefix read retain a selection worker indefinitely.
func retryRunSelectionRead(ctx context.Context, local func() error) error {
	attempts := 0
	return retryRunSelectionLocal(ctx, func() error {
		err := local()
		attempts++
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var failure *core.Error
		if attempts >= 3 && errors.As(err, &failure) && failure.Code == "overloaded" {
			return core.Fail("local_read_unavailable", "Local selection verification remained unavailable after bounded retries.", 503)
		}
		return err
	})
}

// The source hold must not settle PR-local revisions that were not read.
func readAutomaticPullSchedulingRevisions(ctx context.Context, tx *sql.Tx, project string, pulls []int64, tolerateUnreadable bool) ([]int64, error) {
	return readAutomaticPullSchedulingRevisionsBound(ctx, tx, project, pulls, tolerateUnreadable, nil)
}

func readAutomaticPullSchedulingRevisionsBound(ctx context.Context, tx *sql.Tx, project string, pulls []int64, tolerateUnreadable bool, expected []int64) ([]int64, error) {
	revisions := make([]int64, 0, len(pulls))
	for i, pull := range pulls {
		current, err := readPullScheduling(ctx, tx, project, pull)
		if err != nil {
			var local *pullSchedulingStateError
			if !tolerateUnreadable || !errors.As(err, &local) || local.project != project || local.pull != pull ||
				(expected != nil && (i >= len(expected) || expected[i] != -1)) {
				return nil, err
			}
			revisions = append(revisions, -1)
			continue
		}
		revisions = append(revisions, current.Revision)
	}
	return revisions, nil
}

// Read the exact round grants included in a source choice's pull basis.
func readAutomaticGrantRevisions(ctx context.Context, tx *sql.Tx, project, channel string, pulls []int64) ([]int64, error) {
	revisions := make([]int64, 0, len(pulls))
	for _, pull := range pulls {
		revision, readable, err := automaticGrantRevision(ctx, tx, project, channel, pull)
		if err != nil {
			return nil, err
		}
		if !readable {
			return nil, schedulingUnavailable()
		}
		revisions = append(revisions, revision)
	}
	return revisions, nil
}

func automaticGrantRevision(ctx context.Context, tx *sql.Tx, project, channel string, pull int64) (int64, bool, error) {
	pause, err := readPullScheduling(ctx, tx, project, pull)
	if err != nil {
		var local *pullSchedulingStateError
		if !errors.As(err, &local) || local.project != project || local.pull != pull {
			return 0, false, err
		}
		return -3, true, nil
	}
	if pause.Paused {
		return -2, true, nil
	}
	var native any
	err = tx.QueryRowContext(ctx, `SELECT grant_revision FROM review_round_controls WHERE project_id=? AND channel=? AND pull_number=?`, project, channel, pull).Scan(&native)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, true, nil
	}
	if err != nil {
		return 0, false, err
	}
	revision, ok := native.(int64)
	return revision, ok && revision >= 0, nil
}

// The route writer atomically journals every route revision with its
// projection. A project-scoped watermark also covers routes on stack parents
// discovered later during source I/O; it never includes another project.
func automaticRouteSequence(ctx context.Context, tx *sql.Tx, project string) (int64, error) {
	var sequence int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence),0) FROM events
		WHERE project_id=? AND event_type GLOB 'review.route.*'`, project).Scan(&sequence)
	return sequence, err
}

func (e *Engine) chooseRun(ctx context.Context, r Run, repo int64, c Configuration, reader TargetReader) (runChoice, error) {
	return e.chooseRunWithSourceBudget(ctx, r, repo, c, reader, e.runSourceBudget)
}

func (e *Engine) chooseRunWithSourceBudget(ctx context.Context, r Run, repo int64, c Configuration, reader TargetReader, sourceBudget time.Duration) (result runChoice, resultErr error) {
	var automaticQueueLimit *int
	var grantBlocked bool

	var basisRevision, routeSequence int64
	var pullScheduling, grantRevisions []int64
	defer func() {
		result.automaticQueueLimit = automaticQueueLimit
		result.automaticGrantBlocked = grantBlocked
		result.automaticBasisRevision = basisRevision
		result.automaticPullScheduling = pullScheduling
		result.automaticGrantRevisions = grantRevisions
		result.automaticRouteSequence = routeSequence
		if grantBlocked && resultErr == nil && result.state == "empty" {
			result.state = "held"
			result.reason, result.sourceReason = "automatic_scheduling_unavailable", "automatic_scheduling_unavailable"
		}
	}()
	// Bound source work before metadata lookahead. Local suppression still
	// rechecks the live prefix at admission if queued work changes afterward.
	limit, automatic := len(c.Queue), false
	err := retryRunSelectionRead(ctx, func() error {
		// An expired snapshot must not shorten a later retry's input.
		limit, automatic, basisRevision = len(c.Queue), false, 0
		grantBlocked = false
		pullScheduling, grantRevisions = nil, nil
		routeSequence = 0
		return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			attribution, err := automaticSelectionBinding(ctx, tx, r)
			if err != nil {
				return err
			}
			automatic = attribution.revision != 0
			if !automatic {
				return nil
			}
			limit, grantBlocked, err = e.automaticQueuedPrefixBounds(ctx, tx, r.ProjectID, c, r.Channel)
			if err != nil {
				return err
			}
			if limit < 0 || limit > len(c.Queue) {
				return schedulingUnavailable()
			}
			basisRevision, err = automaticChannelBasisRevision(ctx, tx, r.ProjectID, r.Channel)
			if err != nil {
				return err
			}
			pullScheduling, err = readAutomaticPullSchedulingRevisions(ctx, tx, r.ProjectID, c.Queue[:limit], true)
			if err != nil {
				return err
			}
			grantRevisions, err = readAutomaticGrantRevisions(ctx, tx, r.ProjectID, r.Channel, c.Queue[:limit])
			if err != nil {
				return err
			}
			routeSequence, err = automaticRouteSequence(ctx, tx, r.ProjectID)
			return err
		})
	})
	if err != nil {
		return runChoice{}, err
	}
	if automatic {
		automaticQueueLimit = &limit
	}
	c.Queue = c.Queue[:limit]
	if len(c.Queue) == 0 {
		return runChoice{state: "empty", reason: "queue_complete"}, nil
	}
	reads := &runReads{reader: reader, repos: map[int64]reviewprovider.Repository{}, pulls: map[string]map[int64]reviewprovider.Pull{}}
	source := runSourceBudget{remaining: sourceBudget}
	var repository reviewprovider.Repository
	err = source.read(ctx, func(ctx context.Context) error {
		var err error
		repository, err = reads.Repository(ctx, repo)
		return err
	})
	if err != nil {
		return runChoice{state: "held", reason: runReason(err), sourceReason: runReason(err)}, nil
	}
	if repository.ID != repo || !repositoryPattern(repository.FullName) || repository.DefaultBranch == "" {
		return runChoice{state: "held", reason: "repository_changed", sourceReason: "repository_changed"}, nil
	}
	choice := runChoice{state: "empty", reason: "queue_complete"}
	sourceFailure := func(reason string) runChoice {
		choice.state, choice.reason, choice.sourceReason = "held", reason, reason
		return choice
	}
	queue := c.Queue
	if index := slices.Index(queue, r.ExpectedPullNumber); index >= 0 {
		queue = queue[:index+1]
	}
	var window []runPullResult
	windowStart := 0
	windowSize := 4
	for i, n := range queue {
		if err := ctx.Err(); err != nil {
			return runChoice{}, err
		}
		if i >= windowStart+len(window) {
			windowStart = i
			err = source.read(ctx, func(ctx context.Context) error {
				window = reads.pullWindow(ctx, repository.FullName, repository.ID, queue[i:min(i+windowSize, len(queue))])
				return nil
			})
			if err != nil {
				return sourceFailure(runReason(err)), nil
			}
		}
		pull, err := window[i-windowStart].pull, window[i-windowStart].err
		if err != nil {
			return sourceFailure(runReason(err)), nil
		}
		if !sameTarget(pull, repo, n) || pull.State != "open" && pull.State != "closed" || pull.Merged && pull.State != "closed" {
			return sourceFailure("source_response_invalid"), nil
		}
		// Fresh lifecycle guides only speculative width, never eligibility or
		// coverage. Live tails otherwise repeatedly cancel and refetch three
		// successors per candidate. Resume batching when merged history resumes.
		windowSize = 1
		if pull.Merged {
			windowSize = 4
		}
		plan := SourcePlan{Repository: repository, Pull: pull, ParentSHA: pull.BaseSHA, ObservedAt: stamp()}
		if !pull.Merged && pull.State == "open" {
			err = source.read(ctx, func(ctx context.Context) error {
				var err error
				plan, err = ResolveSource(ctx, reads, repo, c, Request{PullNumber: n, HeadSHA: pull.HeadSHA, Channel: r.Channel})
				return err
			})
			if err != nil {
				reason := runReason(err)
				var refusal *core.Error
				if !errors.As(err, &refusal) || refusal.Code != "review_held" || !perPullSourceHold(reason) {
					return sourceFailure(reason), nil
				}
				// The failed comparison stays an explicit held row. It supplies
				// no coverage, but cannot block an unrelated verified candidate.
				plan = SourcePlan{Repository: repository, Pull: pull, ParentSHA: pull.BaseSHA, ObservedAt: stamp(), SourceReason: reason}
			}
		}
		choice.prefix = append(choice.prefix, plan)
		choice.sourcePrefixComplete = i == len(queue)-1
		var target int64
		var reason string
		bindingHeld := false
		err = retryRunSelectionRead(ctx, func() error {
			target, reason = 0, ""
			bindingHeld = false
			return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
				current, err := readRun(ctx, tx, r.ProjectID, r.ID)
				if err != nil {
					return err
				}
				if current.State != r.State || current.Revision != r.Revision {
					return conflict()
				}
				_, nowRepo, bindingReason, err := e.runBinding(ctx, tx, current)
				if err != nil {
					return err
				}
				if bindingReason == "" && nowRepo != repo {
					bindingReason = "repository_changed"
				}
				if bindingReason != "" {
					reason = bindingReason
					bindingHeld = true
					return nil
				}
				target, reason, err = e.runFront(ctx, tx, current, repo, choice.prefix, i == len(queue)-1)
				return err
			})
		})
		if err != nil {
			var failure *core.Error
			if errors.As(err, &failure) && failure.Code == "local_read_unavailable" {
				choice.state, choice.reason = "held", "local_read_unavailable"
				return choice, nil
			}
			return runChoice{}, err
		}
		if reason != "" {
			choice.state, choice.reason = "held", reason
			if bindingHeld || globalFrontHold(reason) {
				return choice, nil
			}
			continue
		}
		choice.state, choice.reason = "empty", "queue_complete"
		if target != 0 {
			if r.ExpectedPullNumber != 0 && r.ExpectedPullNumber != target {
				choice.state, choice.reason = "held", "expected_pr_mismatch"
				return choice, nil
			}
			choice.state, choice.reason, choice.number = "selected", "", target
			for _, selected := range choice.prefix {
				if selected.Pull.Number == target {
					choice.head = selected.Pull.HeadSHA
					break
				}
			}
			return choice, nil
		}
	}
	if r.ExpectedPullNumber != 0 && (choice.state == "empty" || !slices.Contains(c.Queue, r.ExpectedPullNumber)) {
		choice.state, choice.reason = "held", "expected_pr_mismatch"
	}
	return choice, nil
}
func repositoryPattern(value string) bool { return repository.MatchString(value) }

func (e *Engine) StartReviewRuns(ctx context.Context, readers map[string]TargetReader) (<-chan error, error) {
	if ctx == nil {
		return nil, invalid()
	}
	owned := map[string]TargetReader{}
	for id, reader := range readers {
		if reader == nil || reflect.ValueOf(reader).Kind() == reflect.Pointer && reflect.ValueOf(reader).IsNil() {
			return nil, invalid()
		}
		if _, ok := e.capabilities[id]; !ok {
			return nil, invalid()
		}
		owned[id] = reader
	}
	if !e.runRunning.CompareAndSwap(false, true) {
		return nil, conflict()
	}
	if len(owned) == 0 {
		defer e.runRunning.Store(false)
		return nil, e.RecoverReviewRuns(ctx)
	}
	if err := e.RecoverReviewRuns(ctx); err != nil {
		e.runRunning.Store(false)
		return nil, err
	}
	done := make(chan error, 1)
	go func() {
		defer e.runRunning.Store(false)
		workerCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var wg sync.WaitGroup
		fail := make(chan error, 1)
		for range 2 {
			wg.Go(func() {
				timer := time.NewTimer(0)
				defer timer.Stop()
				var cursor runCandidateCursor
				for {
					select {
					case <-workerCtx.Done():
						return
					case <-e.runWake:
					case <-timer.C:
					}
					if workerCtx.Err() != nil {
						return
					}
					generated, err := e.coordinateAutomaticHosted(workerCtx, owned)
					var worked bool
					if err == nil {
						worked, err = e.runNextInDrain(workerCtx, owned, &cursor)
					}
					worked = worked || generated
					if err != nil {
						if workerCtx.Err() != nil {
							return
						}
						select {
						case fail <- core.Fail("review_selection_persistence_failed", "Review selection stopped because local state could not be recorded; restart to recover pending reads.", 503):
						default:
						}
						cancel()
						return
					}
					if worked {
						timer.Reset(0)
					} else {
						cursor = runCandidateCursor{}
						timer.Reset(500 * time.Millisecond)
					}
				}
			})
		}
		wg.Wait()
		select {
		case err := <-fail:
			done <- err
		default:
			done <- nil
		}
		close(done)
	}()
	return done, nil
}

type runCandidateCursor struct {
	priority             int64
	accountAt, accountID any
	createdAt            any
	id                   any
	throughSequence      int64
	hasHorizon           bool
}

func (e *Engine) runNext(ctx context.Context, readers map[string]TargetReader) (bool, error) {
	return e.runNextInDrain(ctx, readers, &runCandidateCursor{})
}

func (e *Engine) runNextInDrain(ctx context.Context, readers map[string]TargetReader, cursor *runCandidateCursor) (bool, error) {
	for {
		worked, err := e.runNextCandidate(ctx, readers, cursor)
		if !selectionCustodyUnproved(err) {
			return worked, err
		}
		// Keep the refused linked row intact. The query advances strictly beyond
		// this row for this scan; unrelated rows must not lose their workers.
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
}

func (e *Engine) runNextCandidate(ctx context.Context, readers map[string]TargetReader, cursor *runCandidateCursor) (bool, error) {
	var selected *Run
	var configuration Configuration
	var metadataPins map[int64]reviews.SourceMetadataPin
	var claimAutomaticQueueLimit *int
	var repo int64
	var changed string
	var project, id string
	var nativeProject, nativeID, nativeCreatedAt any
	var candidatePriority int64
	var accountAt, accountID any
	accounts := make(map[string]string)
	for _, capability := range e.capabilities {
		if capability.Fingerprint == "" || capability.Provider == "" || capability.Account == "" {
			continue
		}
		account := automaticAccountKey(capability)
		if prior, exists := accounts[capability.Fingerprint]; exists && prior != account {
			accounts[capability.Fingerprint] = ""
			continue
		}
		accounts[capability.Fingerprint] = account
	}
	accountJSON, _ := json.Marshal(accounts) // map[string]string is always JSON encodable.
	var quarantined bool
	var expected int64
	err := retryRunSelectionLocal(ctx, func() error {
		project, id, expected = "", "", 0
		nativeProject, nativeID, nativeCreatedAt = nil, nil, nil
		return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			// A drain pass covers the selections already accepted at its start.
			// Later accepted work is eligible on the next pass.
			if !cursor.hasHorizon {
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence),0) FROM events`).Scan(&cursor.throughSequence); err != nil {
					return err
				}
				cursor.hasHorizon = true
			}
			// Request capacity is a scheduling constraint, not a terminal hold.
			// Skip saturated projects before source work so they cannot occupy
			// both selection workers or repeatedly reacquire provider facts.
			// A linked selection with a non-native key cannot prove custody.
			// Leave it intact and allow unrelated selections to proceed.
			err := tx.QueryRowContext(ctx, `WITH eligible AS (
 SELECT s.*,a.value AS installed_account,
 CASE WHEN a.value<>'' AND lower(p.repository)=? THEN 0 ELSE 1 END AS run_priority
 FROM review_selections s LEFT JOIN projects p ON p.id=s.project_id
 LEFT JOIN json_each(?) a ON s.channel='cli' AND a.key=s.capability_fingerprint AND a.value<>''
 WHERE s.state='queued'
 AND NOT EXISTS (SELECT 1 FROM events later WHERE later.project_id=s.project_id AND later.resource_id=s.id
  AND later.event_type='review.selection_requested' AND later.revision=1 AND later.sequence>?)
 AND (s.operation_id IS NULL OR (typeof(s.project_id)='text' AND typeof(s.id)='text'))
 AND (SELECT count(*) FROM review_operations WHERE state IN ('queued','preparing','posting','active','uncertain'))<?
 AND (SELECT count(*) FROM review_operations o WHERE o.project_id=s.project_id AND o.state IN ('queued','preparing','posting','active','uncertain'))<?
 ), candidates AS (
 SELECT *,
 FIRST_VALUE(created_at) OVER account_order AS account_at,
 FIRST_VALUE(id) OVER account_order AS account_id
 FROM eligible
 WINDOW account_order AS (
 PARTITION BY installed_account, CASE WHEN installed_account IS NULL THEN id END ORDER BY created_at,id
 )
 )
 SELECT s.project_id,s.id,`+selectionClaimRevision+`,s.created_at,s.run_priority,s.account_at,s.account_id FROM candidates s
 WHERE (? IS NULL OR (s.account_at,s.account_id,s.run_priority,s.created_at,s.id)>(?,?,?,?,?))
 ORDER BY s.account_at,s.account_id,s.run_priority,s.created_at,s.id LIMIT 1`, preferredCLIRepository, string(accountJSON), cursor.throughSequence, requestGlobalCapacity, requestProjectCapacity,
				cursor.id, cursor.accountAt, cursor.accountID, cursor.priority, cursor.createdAt, cursor.id).
				Scan(&nativeProject, &nativeID, &expected, &nativeCreatedAt, &candidatePriority, &accountAt, &accountID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		})
	})
	if err != nil || nativeID == nil {
		return false, err
	}
	cursor.priority, cursor.createdAt, cursor.id = candidatePriority, nativeCreatedAt, nativeID
	cursor.accountAt, cursor.accountID = accountAt, accountID
	var projectOK, idOK bool
	project, projectOK = nativeProject.(string)
	id, idOK = nativeID.(string)
	if !projectOK || !idOK {
		err = retryRunSelectionLocal(ctx, func() error {
			quarantined = false
			return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				var err error
				quarantined, err = quarantineNativeSelection(ctx, tx, nativeProject, nativeID, "queued", expected)
				return err
			})
		})
		return quarantined, err
	}
	err = retryRunSelectionLocal(ctx, func() error {
		// A rolled-back claim cannot retain a selected pointer or notification.
		selected, changed, quarantined = nil, "", false
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if expected == 0 {
				// An exhausted native revision cannot be advanced. Keep the
				// exact row isolated rather than stopping both selection workers.
				var err error
				quarantined, err = quarantineNativeSelection(ctx, tx, project, id, "queued", expected)
				return err
			}
			r, err := readRun(ctx, tx, project, id)
			if err != nil {
				return err
			}
			if r.State != "queued" || r.Revision != expected {
				return nil
			}
			var reason string
			configuration, repo, reason, err = e.runBinding(ctx, tx, r)
			if err != nil {
				return err
			}
			if reason == "" && readers[configuration.CapabilityID] == nil {
				reason = "source_reader_unavailable"
			}
			changed = r.ID
			if reason != "" {
				return updateRun(ctx, tx, r, "held", reason, "")
			}
			if e.publishAttempt != nil {
				queue := configuration.Queue
				attribution, err := automaticSelectionBinding(ctx, tx, r)
				if err != nil {
					return err
				}
				if attribution.revision != 0 {
					limit, err := e.automaticHostedQueuedPrefixChannel(ctx, tx, r.ProjectID, configuration, r.Channel)
					if err != nil {
						return err
					}
					claimAutomaticQueueLimit = &limit
					queue = queue[:limit]
				}
				metadataPins, err = reviews.PinSourceMetadata(ctx, tx, r.ProjectID, queue)
				if err != nil {
					return err
				}
			}
			if err = updateRun(ctx, tx, r, "selecting", "", ""); err != nil {
				return err
			}
			r.State = "selecting"
			r.Revision++
			selected = &r
			return nil
		})
	})
	if automaticProjectRefused(err) {
		return e.holdRunLocalRefusal(ctx, Run{ProjectID: project, ID: id, Revision: expected, State: "queued"})
	}
	if err == nil {
		if changed != "" {
			e.notifyOperation(changed)
		} else if quarantined {
			e.notifyOperation(id)
		}
	}
	if err != nil || selected == nil {
		return err == nil && (changed != "" || quarantined), err
	}
	r := *selected
	choice, readErr := e.chooseRun(ctx, r, repo, configuration, readers[configuration.CapabilityID])
	if ctx.Err() != nil {
		return true, nil
	}
	var readFailure *core.Error
	if automaticProjectRefused(readErr) || (errors.As(readErr, &readFailure) && readFailure.Code == "local_read_unavailable") {
		return e.holdRunLocalRefusal(ctx, r)
	}
	if readErr != nil {
		return true, readErr
	}
	choice.claimAutomaticQueueLimit = claimAutomaticQueueLimit
	worked, err := e.finishRunChoice(ctx, r, repo, metadataPins, choice)
	var localFront *finishFrontLocalRefusal
	if automaticProjectRefused(err) || errors.As(err, &localFront) {
		return e.holdRunLocalRefusal(ctx, r)
	}
	return worked, err
}

// A validated retained-data refusal belongs to this selection, not the worker
// pool. Persist only the hold after the failed claim/finish transaction rolled
// back. Explicit requests retain local-read attribution, never automatic intent.
func (e *Engine) holdRunLocalRefusal(ctx context.Context, expected Run) (bool, error) {
	changed := false
	err := retryRunSelectionLocal(ctx, func() error {
		changed = false
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			current, err := readRun(ctx, tx, expected.ProjectID, expected.ID)
			if automaticProjectRefused(err) || err == nil && current.Revision == math.MaxInt64 {
				claim := expected
				if claim.Revision < 1 || claim.Revision == math.MaxInt64 {
					claim.Revision = 0
				}
				changed, err = quarantineSelection(ctx, tx, claim)
				return err
			}
			if err != nil {
				return err
			}
			if current.State != expected.State || current.Revision != expected.Revision {
				return nil
			}
			reason, err := selectionLocalHoldReason(ctx, tx, current)
			if err != nil {
				return err
			}
			if err = updateRun(ctx, tx, current, "held", reason, ""); err != nil {
				return err
			}
			changed = true
			return nil
		})
	})
	if err == nil && changed {
		e.notifyOperation(expected.ID)
	}
	return changed, err
}

// finishRunChoice validates and records a source selection in one local write.
// A local refusal at the last front recheck must first roll back the
// provisional frame. The selection worker can then persist only a guarded hold.
type finishFrontLocalRefusal struct{ error }

func finishFrontReadError(r Run, err error) error {
	var pause *pullSchedulingStateError
	var failure *core.Error
	if (errors.As(err, &pause) && pause.project == r.ProjectID && pause.pull > 0) ||
		(errors.As(err, &failure) && failure.Code == "local_read_unavailable") {
		return &finishFrontLocalRefusal{err}
	}
	return err
}

func (e *Engine) finishRunChoice(ctx context.Context, r Run, repo int64, metadataPins map[int64]reviews.SourceMetadataPin, choice runChoice) (bool, error) {
	err := retryRunSelectionLocal(ctx, func() error {
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) (resultErr error) {
			current, err := readRun(ctx, tx, r.ProjectID, r.ID)
			if err != nil {
				return err
			}
			if current.State != r.State || current.Revision != r.Revision {
				return conflict()
			}
			if _, err = tx.ExecContext(ctx, `SAVEPOINT review_selection_finish`); err != nil {
				return err
			}
			bindingValidated := false
			zeroPrefixHold := false
			var boundPrefix []int64
			defer func() {
				if resultErr == nil && bindingValidated {
					var pull int64
					var state, reason string
					if err := tx.QueryRowContext(ctx, `SELECT COALESCE(o.pull_number,0),s.state,s.reason FROM review_selections s LEFT JOIN review_operations o ON o.id=s.operation_id WHERE s.id=? AND s.project_id=?`, r.ID, r.ProjectID).Scan(&pull, &state, &reason); err != nil {
						resultErr = err
						return
					}
					// An incomplete local front read never evaluated this
					// basis, even if grant identity matches. Do not mark it served.
					settle := !zeroPrefixHold && state != "queued" && reason != "selection_changed" && reason != "local_read_unavailable" &&
						!(state == "held" && globalFrontHold(reason))
					if settle && choice.automaticQueueLimit != nil && choice.automaticBasisRevision != 0 {
						var currentBasis int64
						currentBasis, resultErr = automaticChannelBasisRevision(ctx, tx, r.ProjectID, r.Channel)
						// Retain an older result and any selected child as history.
						// It must not mark a newly rearmed lane basis served.
						settle = resultErr == nil && currentBasis == choice.automaticBasisRevision
						if settle {
							var routeSequence int64
							routeSequence, resultErr = automaticRouteSequence(ctx, tx, r.ProjectID)
							settle = resultErr == nil && routeSequence == choice.automaticRouteSequence
						}
						if settle {
							var revisions []int64
							// A newly unreadable row must roll back the provisional
							// front frame; it is not equivalent to an ordinary revision change.
							revisions, resultErr = readAutomaticPullSchedulingRevisionsBound(ctx, tx, r.ProjectID, boundPrefix, true, choice.automaticPullScheduling)
							settle = resultErr == nil && slices.Equal(revisions, choice.automaticPullScheduling)
							if settle {
								grants, err := readAutomaticGrantRevisions(ctx, tx, r.ProjectID, r.Channel, boundPrefix)
								resultErr = err
								settle = err == nil && slices.Equal(grants, choice.automaticGrantRevisions)
							}
						}
					}
					// An automatic result may acknowledge only source plans it evaluated.
					if settle && choice.automaticQueueLimit != nil {
						index := slices.IndexFunc(choice.prefix, func(plan SourcePlan) bool { return plan.Pull.Number == pull })
						settle = pull == 0 || (index >= 0 && choice.prefix[index].Pull.HeadSHA == choice.head)
						for _, plan := range choice.prefix {
							if !settle {
								break
							}
							evaluated := plan.Pull
							retained, err := currentReviewPull(ctx, tx, r.ProjectID, evaluated.Number)
							switch {
							case missingCurrentPull(err):
								// An entry without a pinned projection may be new.
								_, pinned := metadataPins[evaluated.Number]
								settle = !pinned
							case err != nil:
								resultErr, settle = err, false
							default:
								settle = retained.HeadSHA == evaluated.HeadSHA &&
									retained.BaseSHA == evaluated.BaseSHA && retained.BaseRef == evaluated.BaseRef
							}
						}
					}
					// A source hold did not evaluate the live workspace facts.
					if settle && !(pull == 0 && choice.sourceReason != "") {
						complete := choice.automaticQueueLimit == nil ||
							(choice.sourcePrefixComplete && len(choice.prefix) == len(boundPrefix))
						resultErr = e.settleAutomaticBasis(ctx, tx, r, pull, complete, pull == 0 && reason == "repository_changed")
					}
				}
				if automaticProjectRefused(resultErr) {
					reason, err := selectionLocalHoldReason(ctx, tx, current)
					if err != nil {
						resultErr = err
						return
					}
					if reason != "automatic_scheduling_unavailable" {
						return // Explicit selections retain their original error and rollback.
					}
					// Settlement is part of atomic selection. Discard any source,
					// child and event writes before retaining a local hold. The
					// accepted basis stays intact for tick/restart suppression.
					if _, err := tx.ExecContext(ctx, `ROLLBACK TO review_selection_finish`); err != nil {
						resultErr = err
						return
					}
					resultErr = updateRun(ctx, tx, current, "held", reason, "")
				}
				if resultErr == nil {
					_, resultErr = tx.ExecContext(ctx, `RELEASE review_selection_finish`)
				}
			}()
			c, nowRepo, reason, err := e.runBinding(ctx, tx, current)
			if err != nil {
				return err
			}
			if reason == "" && nowRepo != repo {
				reason = "repository_changed"
			}
			if reason != "" {
				return updateRun(ctx, tx, current, "held", reason, "")
			}
			bindingValidated = true
			if choice.automaticQueueLimit != nil {
				// The existing binding pins the configured queue. If its
				// waiting boundary moved while reading source, do not settle
				// stale source bounds without an ordinary fresh read.
				limit, blocked, err := e.automaticQueuedPrefixBounds(ctx, tx, r.ProjectID, c, r.Channel)
				if err != nil {
					return err
				}
				if blocked != choice.automaticGrantBlocked {
					// Equal numeric prefixes need not carry the same grant proof.
					bindingValidated = false
					return updateRun(ctx, tx, current, "held", "automatic_scheduling_unavailable", "")
				}
				if limit != *choice.automaticQueueLimit || (choice.claimAutomaticQueueLimit != nil && limit > *choice.claimAutomaticQueueLimit) {
					return updateRun(ctx, tx, current, "held", "selection_changed", "")
				}
				boundPrefix = c.Queue[:limit]
				if choice.state == "selected" && choice.automaticBasisRevision != 0 {
					grants, err := readAutomaticGrantRevisions(ctx, tx, r.ProjectID, r.Channel, boundPrefix)
					if err != nil {
						return err
					}
					if !slices.Equal(grants, choice.automaticGrantRevisions) {
						return updateRun(ctx, tx, current, "held", "selection_changed", "")
					}
					routeSequence, err := automaticRouteSequence(ctx, tx, r.ProjectID)
					if err != nil {
						return err
					}
					if routeSequence != choice.automaticRouteSequence {
						// Do not commit a child whose freshly evaluated basis
						// cannot be attributed after a concurrent route edit.
						return updateRun(ctx, tx, current, "held", "selection_changed", "")
					}
				}
				if current.Channel == "hosted" && choice.state == "selected" {
					initial := false
					if current.Revision >= 4 {
						var err error
						initial, err = automaticSourceInitialRead(ctx, tx, current)
						if err != nil {
							return err
						}
					}
					if !initial {
						revisions, err := readAutomaticPullSchedulingRevisionsBound(ctx, tx, r.ProjectID, boundPrefix, true, choice.automaticPullScheduling)
						if err != nil {
							return err
						}
						if !slices.Equal(revisions, choice.automaticPullScheduling) {
							return updateRun(ctx, tx, current, "held", "selection_changed", "")
						}
					}
				}
			}
			if err = publishSourcePlans(ctx, tx, core.Scope{ProjectID: current.ProjectID, PrincipalID: current.ActorID, WorkerID: current.WorkerID}, repo, metadataPins, choice.prefix); err != nil {
				return err
			}
			zeroPrefixHold = choice.automaticQueueLimit != nil &&
				*choice.automaticQueueLimit == 0 && len(c.Queue) > 0 && len(choice.prefix) == 0
			if zeroPrefixHold && choice.state == "empty" && choice.reason == "queue_complete" {
				return updateRun(ctx, tx, current, "empty", "queue_complete", "")
			}
			if !zeroPrefixHold {
				if err = writeFrontFrame(ctx, tx, current, repo, c, choice); err != nil {
					return err
				}
			}
			if choice.state == "held" {
				if choice.sourceReason == "" && !globalFrontHold(choice.reason) && choice.reason != "expected_pr_mismatch" && choice.reason != "source_prefix_incomplete" && choice.reason != "local_read_unavailable" {
					// Local readiness may have changed after chooseRun's read,
					// even for a later PR masked by the first held reason. Do not
					// settle that newer eligible basis behind a
					// stale hold. A fresh ordinary selection must reacquire source
					// facts rather than dispatch directly from this recheck.
					_, reason, err := e.runFront(ctx, tx, current, repo, choice.prefix, true)
					if err != nil {
						return finishFrontReadError(current, err)
					}
					if reason != choice.reason {
						return updateRun(ctx, tx, current, "held", "selection_changed", "")
					}
				}
				return updateRun(ctx, tx, current, "held", choice.reason, "")
			}
			front, reason, err := e.runFront(ctx, tx, current, repo, choice.prefix, choice.sourcePrefixComplete)
			if err != nil {
				return finishFrontReadError(current, err)
			}
			if choice.state == "selected" && front != choice.number && !choice.sourcePrefixComplete && !globalFrontHold(reason) {
				// The selected pull ended the first source read early. A
				// changed front cannot acknowledge unseen pulls as served.
				return updateRun(ctx, tx, current, "held", "selection_changed", "")
			}
			if reason != "" {
				return updateRun(ctx, tx, current, "held", reason, "")
			}
			if front != choice.number {
				return updateRun(ctx, tx, current, "held", "selection_changed", "")
			}
			if choice.state == "empty" {
				return updateRun(ctx, tx, current, "empty", "queue_complete", "")
			}
			if !slices.Contains(c.Queue, choice.number) {
				return updateRun(ctx, tx, current, "held", "configuration_changed", "")
			}
			// This scope is trusted attribution only, following the current checks above.
			attribution := core.Scope{ProjectID: current.ProjectID, PrincipalID: current.ActorID, WorkerID: current.WorkerID}
			if _, err = tx.ExecContext(ctx, `SAVEPOINT review_selection_child`); err != nil {
				return err
			}
			receipt, err := e.enqueueRequestTx(ctx, tx, attribution, Request{ExpectedConfigurationRevision: current.ConfigurationRevision, PullNumber: choice.number, HeadSHA: choice.head, Channel: current.Channel})
			if err != nil {
				var failure *core.Error
				if !errors.As(err, &failure) || (failure.Status != 409 && failure.Code != "overloaded") {
					return err
				}
				if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO review_selection_child`); rollbackErr != nil {
					return rollbackErr
				}
				if _, releaseErr := tx.ExecContext(ctx, `RELEASE review_selection_child`); releaseErr != nil {
					return releaseErr
				}
				if failure.Code == "overloaded" {
					// Capacity filled after candidate admission. Yield this worker;
					// the next eligible pass rechecks binding and acquires fresh
					// source facts before attempting the same selection's child.
					return updateRun(ctx, tx, current, "queued", "", "")
				}
				return updateRun(ctx, tx, current, "held", failure.Code, "")
			}
			if _, err = tx.ExecContext(ctx, `RELEASE review_selection_child`); err != nil {
				return err
			}
			return updateRun(ctx, tx, current, "selected", "", receipt.ID)
		})
	})
	if err == nil {
		e.notifyOperation(r.ID)
		select {
		case e.wake <- struct{}{}:
		default:
		}
	}
	return true, err
}

// Only comparison-local refusals can be skipped for another independent PR.
// Transport, account and configuration failures retain the global source hold.
func perPullSourceHold(reason string) bool {
	switch reason {
	case "pull_draft", "parent_moved", "parent_unavailable", "parent_identity_changed", "default_base_changed", "target_changed":
		return true
	}
	return false
}
