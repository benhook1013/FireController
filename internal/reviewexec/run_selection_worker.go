package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// selectionBudget is the one time model for a selection phase. Every limit a
// selection observes comes from here; nothing elsewhere compares against a
// default to decide which limits apply.
type selectionBudget struct {
	// perRead caps any one provider source boundary.
	perRead time.Duration
	// source is the cumulative provider-time allowance, excluding local SQL
	// admission and its retry backoff. With perFresh set it is the floor.
	source time.Duration
	// perFresh adds provider time per non-retained queue member, up to
	// sourceMax. Zero keeps the allowance fixed at source.
	perFresh  time.Duration
	sourceMax time.Duration
	// wall bounds the whole cancellation-aware computation, local reads
	// included. Expiry holds as selection_budget_exhausted. Zero means none.
	wall time.Duration
}

// selectionBudgets holds the explicit manual and automatic profiles.
type selectionBudgets struct{ manual, automatic selectionBudget }

// Fresh identity plus its possible parent lookup normally costs 0.7–1s in
// observed production, so automatic selection grants one second per fresh
// member between a 15s floor and a 30s ceiling, inside a 45s scan wall.
// Explicit/manual selection keeps its fixed 15s source allowance.
var defaultSelectionBudgets = selectionBudgets{
	manual:    selectionBudget{perRead: 15 * time.Second, source: 15 * time.Second},
	automatic: selectionBudget{perRead: 15 * time.Second, source: 15 * time.Second, perFresh: time.Second, sourceMax: 30 * time.Second, wall: 45 * time.Second},
}

// sourceFor returns the cumulative provider allowance for fresh members.
func (b selectionBudget) sourceFor(fresh int) time.Duration {
	if b.perFresh <= 0 {
		return b.source
	}
	return min(max(b.source, b.sourceMax), max(b.source, time.Duration(fresh)*b.perFresh))
}

// runSourceBudget tracks cumulative source acquisition for one selection
// phase. perRead caps each boundary; zero leaves only the remaining time.
type runSourceBudget struct{ remaining, perRead time.Duration }

func (b *runSourceBudget) read(ctx context.Context, read func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.remaining <= 0 {
		return errRunSourceBudget
	}
	started := time.Now()
	limit := b.remaining
	if b.perRead > 0 {
		limit = min(limit, b.perRead)
	}
	sourceCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := read(sourceCtx)
	elapsed := time.Since(started)
	b.remaining -= elapsed
	// A reader that returns success after its deadline still has no usable
	// source result. Parent cancellation wins; check before canceling our own
	// context, including elapsed exhaustion before timer delivery catches up.
	if err := ctx.Err(); err != nil {
		return err
	}
	if sourceCtx.Err() != nil {
		if errors.Is(sourceCtx.Err(), context.DeadlineExceeded) {
			if b.remaining <= 0 {
				return errRunSourceBudget
			}
			return context.DeadlineExceeded
		}
		return sourceCtx.Err()
	}
	if b.remaining <= 0 {
		return errRunSourceBudget
	}
	if elapsed >= limit {
		return context.DeadlineExceeded
	}
	return err
}

// runReads coalesces source identities only within one bounded selection phase.
type runReads struct {
	reader TargetReader
	// synced, when set, answers member reads from the lifecycle observer's
	// recent live reads; fromSync records which members it answered.
	synced   func(repository, number int64) (reviewprovider.Pull, bool)
	fromSync map[int64]bool
	// parentsShared, when set, shares recent live parent lookups across passes.
	parentsShared *recentParents
	// live counts member reads sent to the provider in this pass.
	live               atomic.Int64
	repos              map[int64]reviewprovider.Repository
	pulls              map[string]map[int64]reviewprovider.Pull
	parents            map[string]reviewprovider.Pull
	parentHint         *runParentHint
	parentMismatchRead bool
	// prefetched, when set by a test, runs after a speculative next read has
	// delivered its result, so ordering can be fixed without timing.
	prefetched func()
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
	if v, ok := r.syncedPull(repo, n); ok {
		return v, nil
	}
	r.live.Add(1)
	v, err := r.reader.Pull(ctx, repo, n)
	if err == nil {
		if r.pulls[repo] == nil {
			r.pulls[repo] = map[int64]reviewprovider.Pull{}
		}
		r.pulls[repo][n] = v
	}
	return v, err
}

// syncedPull serves a member from the lifecycle observer's recent live read
// and caches it for this pass like a live read. Only the repository whose ID
// the pass already resolved can match.
func (r *runReads) syncedPull(repo string, n int64) (reviewprovider.Pull, bool) {
	if r.synced == nil {
		return reviewprovider.Pull{}, false
	}
	var id int64
	for repositoryID, repository := range r.repos {
		if repository.FullName == repo {
			id = repositoryID
		}
	}
	if id == 0 {
		return reviewprovider.Pull{}, false
	}
	v, ok := r.synced(id, n)
	if !ok || !sameTarget(v, id, n) {
		return reviewprovider.Pull{}, false
	}
	if r.pulls[repo] == nil {
		r.pulls[repo] = map[int64]reviewprovider.Pull{}
	}
	r.pulls[repo][n] = v
	r.fromSync[n] = true
	return v, true
}

func (r *runReads) RefreshParentMismatch(ctx context.Context, old SourcePlan) (SourcePlan, bool, error) {
	if r.parentMismatchRead {
		return old, false, nil
	}
	r.parentMismatchRead = true
	fresh, verified, err := ReadParentMismatchRefresh(ctx, r.reader, old)
	if verified {
		r.pulls[old.Repository.FullName][old.Pull.Number] = fresh.Pull
	}
	return fresh, verified, err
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
		if value, ok := r.syncedPull(repo, number); ok {
			results[i].pull = value
			close(completed[i])
			continue
		}
		r.live.Add(1)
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
	for i, result := range results {
		// A successfully joined lookahead read is reusable only when the
		// ordered walk later reaches that identity and checks local authority.
		if result.err == nil && sameTarget(result.pull, repositoryID, numbers[i]) {
			if r.pulls[repo] == nil {
				r.pulls[repo] = map[int64]reviewprovider.Pull{}
			}
			r.pulls[repo][numbers[i]] = result.pull
		}
	}
	return results[:consumed]
}

// runParentHint authorizes no source or admission shortcut. It permits one raw
// next metadata read during an already required uncached parent read.
type runParentHint struct {
	repository                  string
	repositoryID, current, next int64
	head, base, branch          string
}

func (r *runReads) ParentPull(ctx context.Context, repository, branch string) (reviewprovider.Pull, error) {
	hint := r.parentHint
	r.parentHint = nil // One call only, including cache hits and refused bindings.

	key := repository + "\x00" + branch
	if value, ok := r.parents[key]; ok {
		return value, nil
	}
	if r.parentsShared != nil {
		if value, ok := r.parentsShared.get(key, time.Now()); ok {
			r.cacheParent(key, repository, value)
			if value.Number > 0 {
				// Not read in this pass: verified live if it becomes the choice.
				r.fromSync[value.Number] = true
			}
			return value, nil
		}
	}
	reader, ok := r.reader.(ParentReader)
	if !ok {
		return reviewprovider.Pull{}, sourceHold("parent_unavailable")
	}

	type joinedMetadata struct {
		runPullResult
		completedLive bool
	}
	var pending chan joinedMetadata
	var cancel context.CancelFunc
	if hint != nil && hint.repository == repository && hint.branch == branch {
		current, found := r.pulls[repository][hint.current]
		_, cached := r.pulls[repository][hint.next]
		if found && !cached && hint.next != hint.current && sameTarget(current, hint.repositoryID, hint.current) &&
			current.State == "open" && !current.Merged && (current.IsDraft == nil || !*current.IsDraft) &&
			current.HeadSHA == hint.head && current.BaseSHA == hint.base && current.BaseRef == hint.branch && ctx.Err() == nil {
			var nextCtx context.Context
			nextCtx, cancel = context.WithCancel(ctx)
			defer cancel()
			pending = make(chan joinedMetadata, 1)
			go func() {
				pull, err := r.reader.Pull(nextCtx, repository, hint.next)
				pending <- joinedMetadata{runPullResult: runPullResult{pull: pull, err: err}, completedLive: nextCtx.Err() == nil}
				if r.prefetched != nil {
					r.prefetched()
				}
			}()
		}
	}
	value, err := reader.ParentPull(ctx, repository, branch)
	if pending != nil {
		cancel()
		next := <-pending // No map access until both readers have joined.
		if err == nil && ctx.Err() == nil && next.completedLive && next.err == nil && sameTarget(next.pull, hint.repositoryID, hint.next) && value.Number != hint.next {
			if r.pulls[repository] == nil {
				r.pulls[repository] = map[int64]reviewprovider.Pull{}
			}
			r.pulls[repository][hint.next] = next.pull
		}
	}

	if err == nil {
		r.cacheParent(key, repository, value)
		if r.parentsShared != nil && ctx.Err() == nil {
			r.parentsShared.store(key, value, time.Now())
		}
	}
	return value, err
}

func (r *runReads) cacheParent(key, repository string, value reviewprovider.Pull) {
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

type runChoice struct {
	decisions     []SelectionCandidateDecision
	orderedQueue  []int64
	state, reason string
	sourceReason  string
	sourceElapsed time.Duration
	prefix        []SourcePlan
	pausedSuffix  []int64
	number        int64
	head          string
	expectedHeld  bool
	// automaticBasisRevision is the channel basis revision an automatic
	// selection started from; zero for explicit selections.
	automaticBasisRevision int64
}

// localRetryAttempts bounds retries of one overloaded local write (about 17
// seconds of backoff). A write that keeps overrunning its budget returns the
// overload to its caller, which reschedules, instead of spinning forever.
var localRetryAttempts = 20

// retryRunSelectionLocal retains completed source reads while only retrying
// transient local admission. Each transaction keeps its own bounded context.
func retryRunSelectionLocal(ctx context.Context, local func() error) error {
	delay := 100 * time.Millisecond
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := local()
		var failure *core.Error
		if automaticProjectRefused(err) || !errors.As(err, &failure) || failure.Code != "overloaded" || attempt >= localRetryAttempts {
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

func selectionActionRefused(err error) bool {
	var failure *core.Error
	return automaticProjectRefused(err) || errors.As(err, &failure) &&
		(failure.Code == "local_read_unavailable" || failure.Code == "validation_failed")
}

func (e *Engine) chooseRun(ctx context.Context, r Run, repo int64, c Configuration, reader TargetReader) (runChoice, error) {
	var automatic bool
	var basisRevision int64
	err := retryRunSelectionRead(ctx, func() error {
		return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE project_id=? AND selection_id=?)`, r.ProjectID, r.ID).Scan(&automatic); err != nil || !automatic {
				return err
			}
			var err error
			basisRevision, err = automaticChannelBasisRevision(ctx, tx, r.ProjectID, r.Channel)
			return err
		})
	})
	if err != nil {
		return runChoice{}, err
	}
	budget := e.selection.manual
	if automatic {
		budget = e.selection.automatic
	}
	choice, err := e.chooseRunWithBudget(ctx, r, repo, c, reader, budget)
	choice.automaticBasisRevision = basisRevision
	return choice, err
}

// chooseRunWithBudget applies the budget's wall, if any, around one scan.
func (e *Engine) chooseRunWithBudget(ctx context.Context, r Run, repo int64, c Configuration, reader TargetReader, budget selectionBudget) (runChoice, error) {
	choice, err := e.chooseRunOnce(ctx, r, repo, c, reader, budget)
	if errors.Is(err, errSyncedPullStale) {
		// The chosen PR moved since the observer read it: walk again live.
		return e.chooseRunOnce(context.WithValue(ctx, noSyncedPullsKey{}, true), r, repo, c, reader, budget)
	}
	return choice, err
}

func (e *Engine) chooseRunOnce(ctx context.Context, r Run, repo int64, c Configuration, reader TargetReader, budget selectionBudget) (runChoice, error) {
	if budget.wall <= 0 {
		return e.scanRun(ctx, r, repo, c, reader, budget)
	}
	scanCtx, cancel := context.WithTimeout(ctx, budget.wall)
	defer cancel()
	choice, err := e.scanRun(scanCtx, r, repo, c, reader, budget)
	if ctx.Err() == nil && errors.Is(scanCtx.Err(), context.DeadlineExceeded) {
		choice.state, choice.reason, choice.sourceReason = "held", "selection_budget_exhausted", "selection_budget_exhausted"
		choice.number, choice.head = 0, ""
		return choice, nil
	}
	return choice, err
}

func (e *Engine) scanRun(ctx context.Context, r Run, repo int64, c Configuration, reader TargetReader, budget selectionBudget) (result runChoice, resultErr error) {
	trace := &decisionTrace{}
	ctx = context.WithValue(ctx, decisionTraceKey{}, trace)
	defer func() { result.decisions = trace.candidates }()
	if len(c.Queue) == 0 {
		return runChoice{state: "empty", reason: "queue_complete"}, nil
	}
	reads := &runReads{reader: reader, repos: map[int64]reviewprovider.Repository{}, pulls: map[string]map[int64]reviewprovider.Pull{}, fromSync: map[int64]bool{}}
	if syncedPullsAllowed(ctx) {
		reads.synced = func(repository, number int64) (reviewprovider.Pull, bool) {
			return e.syncedPulls.get(repository, number, time.Now())
		}
		reads.parentsShared = &e.recentParents
	}
	defer func() {
		slog.Info("review selection pull reads", "repository_id", repo, "synced", len(reads.fromSync), "live", reads.live.Load(),
			"synced_allowed", reads.synced != nil, "state", result.state, "stale", errors.Is(resultErr, errSyncedPullStale))
	}()
	sourceBudget := budget.source
	source := runSourceBudget{remaining: sourceBudget, perRead: budget.perRead}
	defer func() {
		result.sourceElapsed = sourceBudget - source.remaining
	}()
	ctx = reviewprovider.WithGitHubCaller(ctx, "review_selection")
	var repository reviewprovider.Repository
	err := source.read(ctx, func(ctx context.Context) error {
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
		if len(trace.candidates) > 0 {
			i := len(trace.candidates) - 1
			trace.candidates[i].Outcome = "unknown"
			trace.candidates[i].Reason = reason
		}
		return choice
	}
	var queue []int64
	var history map[int64]SourcePlan
	var knownLive map[int64]bool
	err = retryRunSelectionRead(ctx, func() error {
		return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			queue, err = orderedConfiguredQueue(ctx, tx, r.ProjectID, c)
			if err != nil {
				return err
			}
			choice.orderedQueue = queue
			if index := slices.Index(queue, r.ExpectedPullNumber); index >= 0 {
				queue = queue[:index+1]
			}
			knownLive = map[int64]bool{}
			history, err = readRunHistoryHints(ctx, tx, r.ProjectID, repo, queue, knownLive)
			return err
		})
	})
	if err != nil {
		return runChoice{}, err
	}
	if budget.perFresh > 0 {
		fresh := 0
		for _, number := range queue {
			if _, retained := history[number]; !retained {
				fresh++
			}
		}
		allowance := budget.sourceFor(fresh)
		source.remaining += allowance - sourceBudget
		sourceBudget = allowance
	}
	windows := map[int64]runPullResult{}
	// Probe an unknown region before speculating. Only a freshly verified
	// merged prefix earns parallel lookahead; a live boundary resets it.
	windowWidth := 1
	for i, n := range queue {
		traceDecision(ctx, n, "", "unknown", "source_pending", 0)
		if err := ctx.Err(); err != nil {
			return runChoice{}, err
		}
		plan, retained := history[n]
		neededParent := false
		for _, previous := range choice.prefix {
			if previous.ParentPullNumber == n {
				neededParent = true
				break
			}
		}
		if !retained || neededParent {
			var paused bool
			err = retryRunSelectionRead(ctx, func() error {
				return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
					control, err := readPullScheduling(ctx, tx, r.ProjectID, n)
					paused = control.Paused
					return err
				})
			})
			if err != nil {
				return runChoice{}, err
			}
			if paused && !neededParent {
				plan = SourcePlan{Repository: repository, Pull: reviewprovider.Pull{RepositoryID: repo, Number: n}, SourceReason: "pull_scheduling_paused", schedulingPaused: true}
			} else {
				if _, fetched := windows[n]; !fetched {
					// History and paused controls are barriers, never permission
					// for speculative reads. Future control damage only stops
					// lookahead; the ordered member retains its normal checks.
					numbers := []int64{n}
					window := min(i+windowWidth, len(queue))
					// A retained open state is only a conservative performance hint.
					// Do not launch suffix reads that the ordered live result will
					// immediately cancel and potentially fetch again. A stale hint
					// merely loses parallelism; it cannot skip a fresh source read.
					if len(queue) <= 2 || knownLive[n] {
						window = i + 1
					}
					for j := i + 1; j < window; j++ {
						next := queue[j]
						if _, retained := history[next]; retained {
							break
						}
						var blocked bool
						controlErr := retryRunSelectionRead(ctx, func() error {
							return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
								control, err := readPullScheduling(ctx, tx, r.ProjectID, next)
								blocked = control.Paused
								return err
							})
						})
						if controlErr != nil || blocked {
							break
						}
						numbers = append(numbers, next)
					}
					err = source.read(ctx, func(ctx context.Context) error {
						for j, result := range reads.pullWindow(ctx, repository.FullName, repo, numbers) {
							windows[numbers[j]] = result
							windowWidth = 1
							if result.err == nil && sameTarget(result.pull, repo, numbers[j]) && result.pull.Merged && result.pull.State == "closed" {
								windowWidth = 4
							}
						}
						return nil
					})
					if err != nil {
						return sourceFailure(runReason(err)), nil
					}
				}
				if result, fetched := windows[n]; fetched && result.err != nil {
					return sourceFailure(runReason(result.err)), nil
				}
				// Local round completion is only a performance hint. It never skips
				// current source resolution or the ordinary local/final admission checks.
				// A reopened round may select this PR; the unused next read has no authority.
				if !retained && c.Mode == "stacked" && i+1 < len(queue) {
					current, fresh := reads.pulls[repository.FullName][n]
					next := queue[i+1]
					_, historical := history[next]
					_, cached := reads.pulls[repository.FullName][next]
					_, windowed := windows[next]
					if fresh && sameTarget(current, repo, n) && current.State == "open" && !current.Merged &&
						(current.IsDraft == nil || !*current.IsDraft) && current.BaseRef != repository.DefaultBranch &&
						!historical && !cached && !windowed {
						eligible := false
						hintErr := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
							rounds, err := readRoundControl(ctx, tx, r.ProjectID, n, r.Channel)
							if err != nil {
								return err
							}
							control, err := readPullScheduling(ctx, tx, r.ProjectID, next)
							eligible = err == nil && !control.Paused && rounds.Configured && (rounds.Closed || roundDone(rounds))
							return err
						})
						if hintErr == nil && eligible {
							reads.parentHint = &runParentHint{repository: repository.FullName, repositoryID: repo, current: n, next: next, head: current.HeadSHA, base: current.BaseSHA, branch: current.BaseRef}
						}
					}
				}
				plan, err = readRunPlan(ctx, &source, reads, repo, c, r.Channel, n)
				reads.parentHint = nil

				if err != nil {
					return sourceFailure(runReason(err)), nil
				}
			}
		}
		if plan.retainedMerged || plan.schedulingPaused {
			windowWidth = 1
		}
		choice.prefix = append(choice.prefix, plan)
		if plan.retainedMerged && !neededParent && plan.ParentPullNumber == 0 && n != r.ExpectedPullNumber && i+1 < len(queue) {
			next := queue[i+1]
			nextPlan := history[next]
			if nextPlan.retainedMerged && nextPlan.ParentPullNumber == 0 && !slices.ContainsFunc(choice.prefix, func(p SourcePlan) bool { return p.ParentPullNumber == next }) {
				// This next entry needs no source read. At the end of the
				// retained block, evaluate obligations for the whole ordered
				// prefix before reading the next live or required-parent entry.
				continue
			}
		}
		if err = e.resolveRunParents(ctx, &source, reads, repo, c, r.Channel, choice.prefix); err != nil {
			return sourceFailure(runReason(err)), nil
		}
		var target int64
		var reason string
		bindingHeld := false
		expectedHeld := false
		pausedSuffix := false
		err = retryRunSelectionRead(ctx, func() error {
			target, reason = 0, ""
			bindingHeld = false
			expectedHeld = false
			pausedSuffix = false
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
				front, err := e.evaluateFront(ctx, tx, current, repo, choice.prefix, true)
				if err != nil {
					return err
				}
				if front.state == "ready" {
					target = front.plan.Pull.Number
				} else if front.state != "complete" {
					reason = front.reason
					expectedHeld = front.holdsPull(current.ExpectedPullNumber)
				}
				if reason != "" && !expectedHeld && !globalFrontHold(reason) {
					pausedSuffix, err = pausedRunSuffix(ctx, tx, r.ProjectID, choice.prefix, queue[i+1:])
					return err
				}
				return nil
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
			if pausedSuffix {
				choice.pausedSuffix = slices.Clone(queue[i+1:])
				if r.ExpectedPullNumber != 0 {
					choice.reason = "expected_pr_mismatch"
				}
				return choice, nil
			}
			if bindingHeld || expectedHeld || globalFrontHold(reason) {
				choice.expectedHeld = expectedHeld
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
			if reads.fromSync[target] {
				// Only the PR about to be chosen is re-read live. Any
				// difference discards the synced walk and repeats it live.
				var live reviewprovider.Pull
				err = source.read(ctx, func(ctx context.Context) error {
					var err error
					reads.live.Add(1)
					live, err = reader.Pull(ctx, repository.FullName, target)
					return err
				})
				if err != nil {
					return sourceFailure(runReason(err)), nil
				}
				if !sameSelectionPull(reads.pulls[repository.FullName][target], live) {
					e.syncedPulls.drop(repo, target)
					return runChoice{}, errSyncedPullStale
				}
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
	if r.ExpectedPullNumber != 0 {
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
						worked, err = e.runNext(workerCtx, owned)
					}
					worked = worked || generated
					if err != nil {
						if workerCtx.Err() != nil {
							return
						}
						// The public failure is generic; keep its safe cause class.
						slog.ErrorContext(workerCtx, "Review selection worker failed", "error_code", workerFailureCode(err), "automatic_plan", generated)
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
func (e *Engine) runNext(ctx context.Context, readers map[string]TargetReader) (bool, error) {
	var selected *Run
	var configuration Configuration
	var metadataPins map[int64]reviews.SourceMetadataPin
	var repo int64
	var changed string
	var project, id string
	var expected int64
	err := retryRunSelectionLocal(ctx, func() error {
		project, id, expected = "", "", 0
		return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			// Request capacity is a scheduling constraint, not a terminal hold.
			// Skip saturated projects before source work so they cannot occupy
			// both selection workers or repeatedly reacquire provider facts.
			err := nextFairSelection(ctx, tx).Scan(&project, &id, &expected)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		})
	})
	if err != nil || id == "" {
		return false, err
	}
	err = retryRunSelectionLocal(ctx, func() error {
		// A rolled-back claim cannot retain a selected pointer or notification.
		selected, changed = nil, ""
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			r, err := readRun(ctx, tx, project, id)
			if err != nil {
				return err
			}
			if r.State == "queued" && expected == 0 {
				return runUnavailable()
			}
			if r.State != "queued" || r.Revision != expected {
				return nil
			}
			var nextProject, nextID string
			var nextRevision int64
			fairErr := nextFairSelection(ctx, tx).Scan(&nextProject, &nextID, &nextRevision)
			if errors.Is(fairErr, sql.ErrNoRows) {
				return nil
			}
			if fairErr != nil {
				return fairErr
			}
			if nextProject != project || nextID != id || nextRevision != expected {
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
				metadataPins, err = reviews.PinSourceMetadata(ctx, tx, r.ProjectID, configuration.Queue)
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
	if selectionActionRefused(err) {
		return e.refuseSelectionAction(ctx, Run{ProjectID: project, ID: id, Revision: expected, State: "queued"}, err)
	}
	if err == nil && changed != "" {
		e.notifyOperation(changed)
	}
	if err != nil || selected == nil {
		return changed != "", err
	}
	r := *selected
	started := time.Now()
	choice, readErr := e.chooseRun(ctx, r, repo, configuration, readers[configuration.CapabilityID])
	selectionElapsed := time.Since(started)
	defer func() {
		logSlowRunSelection(ctx, r, choice, len(configuration.Queue), started, selectionElapsed, time.Since(started)-selectionElapsed)
	}()
	if ctx.Err() != nil {
		return true, nil
	}
	if selectionActionRefused(readErr) {
		// Earlier history/pause reads have no complete source prefix to publish.
		// Retain the exact selecting revision as a local hold, not a worker error.
		return e.refuseSelectionAction(ctx, r, readErr)
	}
	if readErr != nil {
		return true, readErr
	}
	worked, err := e.finishRunChoice(ctx, r, repo, metadataPins, choice)
	if selectionActionRefused(err) {
		return e.refuseSelectionAction(ctx, r, err)
	}
	return worked, err
}

func logSlowRunSelection(ctx context.Context, r Run, choice runChoice, queueSize int, claimedAt time.Time, selectionElapsed, settlementElapsed time.Duration) {
	total := selectionElapsed + settlementElapsed
	created, createdErr := time.Parse(time.RFC3339Nano, r.CreatedAt)
	queued, queuedErr := time.Parse(time.RFC3339Nano, r.UpdatedAt)
	admissionKnown := createdErr == nil && queuedErr == nil && !created.IsZero() &&
		!queued.Before(created) && !claimedAt.Before(queued)
	if total < 10*time.Second && (!admissionKnown || claimedAt.Sub(queued) < 10*time.Second) {
		return
	}
	fields := []any{
		"project_id", r.ProjectID, "selection_id", r.ID, "channel", r.Channel,
		"queue_size", queueSize, "evaluated_prefix", len(choice.prefix),
		"duration_ms", total.Milliseconds(), "source_read_ms", choice.sourceElapsed.Milliseconds(),
		"local_selection_ms", (selectionElapsed - choice.sourceElapsed).Milliseconds(),
		"settlement_ms", settlementElapsed.Milliseconds(),
		"admission_timing_known", admissionKnown,
	}
	if admissionKnown {
		fields = append(fields, "queued_to_claim_ms", claimedAt.Sub(queued).Milliseconds(),
			"accepted_to_claim_ms", claimedAt.Sub(created).Milliseconds())
	}
	slog.WarnContext(ctx, "Review selection was slow", fields...)
}

func (e *Engine) refuseSelectionAction(ctx context.Context, r Run, cause error) (bool, error) {
	var failure *core.Error
	code := "local_refusal"
	if errors.As(cause, &failure) {
		code = failure.Code
	}
	slog.WarnContext(ctx, "Review selection refused locally", "project_id", r.ProjectID,
		"selection_id", r.ID, "channel", r.Channel, "code", code)
	return e.holdRunLocalRefusal(ctx, r)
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
			var automatic bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE project_id=? AND selection_id=?)`, current.ProjectID, current.ID).Scan(&automatic); err != nil {
				return err
			}
			reason := "local_read_unavailable"
			if automatic {
				reason = "automatic_scheduling_unavailable"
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
			defer func() {
				if resultErr == nil && bindingValidated {
					var pull int64
					var state, reason string
					if err := tx.QueryRowContext(ctx, `SELECT COALESCE(o.pull_number,0),s.state,s.reason FROM review_selections s LEFT JOIN review_operations o ON o.id=s.operation_id WHERE s.id=? AND s.project_id=?`, r.ID, r.ProjectID).Scan(&pull, &state, &reason); err != nil {
						resultErr = err
						return
					}
					// A requeued selection has not finished evaluating its basis.
					settle := state != "queued" && reason != "selection_changed"
					if settle && choice.automaticBasisRevision != 0 {
						// Retain an older result and any selected child as history,
						// but never mark a lane rearmed during this selection served.
						var current int64
						current, resultErr = automaticChannelBasisRevision(ctx, tx, r.ProjectID, r.Channel)
						settle = resultErr == nil && current == choice.automaticBasisRevision
					}
					if settle {
						// A repository mismatch proves no new source facts: keep the
						// original suppression only if the accepted basis is still current.
						resultErr = e.settleAutomaticBasis(ctx, tx, r, pull, pull == 0 && reason == "repository_changed")
					}
				}
				if automaticProjectRefused(resultErr) {
					var automatic bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE selection_id=? AND project_id=?)`, r.ID, r.ProjectID).Scan(&automatic); err != nil {
						resultErr = err
						return
					}
					if !automatic {
						return // Explicit selections retain their original error and rollback.
					}
					// Settlement is part of atomic selection. Discard any source,
					// child and event writes before retaining a local hold. The
					// accepted basis stays intact for tick/restart suppression.
					if _, err := tx.ExecContext(ctx, `ROLLBACK TO review_selection_finish`); err != nil {
						resultErr = err
						return
					}
					resultErr = updateRun(ctx, tx, current, "held", "automatic_scheduling_unavailable", "")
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
			if choice.orderedQueue != nil {
				order, err := orderedConfiguredQueue(ctx, tx, current.ProjectID, c)
				if err != nil {
					return err
				}
				if !slices.Equal(order, choice.orderedQueue) {
					return updateRun(ctx, tx, current, "held", "selection_changed", "")
				}
			}
			validHistory, err := runHistoryCurrent(ctx, tx, current, repo, c, choice)
			if err != nil {
				return err
			}
			if !validHistory {
				return updateRun(ctx, tx, current, "held", "selection_changed", "")
			}
			if len(choice.pausedSuffix) > 0 {
				paused, err := pausedRunSuffix(ctx, tx, current.ProjectID, choice.prefix, choice.pausedSuffix)
				if err != nil {
					return err
				}
				if !paused {
					return updateRun(ctx, tx, current, "held", "selection_changed", "")
				}
			}
			if err = publishSourcePlans(ctx, tx, core.Scope{ProjectID: current.ProjectID, PrincipalID: current.ActorID, WorkerID: current.WorkerID}, repo, metadataPins, choice.prefix); err != nil {
				return err
			}
			if err = writeFrontFrame(ctx, tx, current, repo, c, choice); err != nil {
				return err
			}
			if choice.state == "held" {
				if choice.sourceReason == "" && !globalFrontHold(choice.reason) && choice.reason != "expected_pr_mismatch" && choice.reason != "source_prefix_incomplete" && choice.reason != "local_read_unavailable" {
					// Local readiness may have changed after chooseRun's read,
					// even for a later PR masked by the first held reason. Do not
					// settle that newer eligible basis behind a
					// stale hold. A fresh ordinary selection must reacquire source
					// facts rather than dispatch directly from this recheck.
					front, err := e.evaluateFront(ctx, tx, current, repo, choice.prefix, true)
					if err != nil {
						return err
					}
					if front.reason != choice.reason || choice.expectedHeld && !front.holdsPull(current.ExpectedPullNumber) {
						return updateRun(ctx, tx, current, "held", "selection_changed", "")
					}
				}
				return updateRun(ctx, tx, current, "held", choice.reason, "")
			}
			front, reason, err := e.runFront(ctx, tx, current, repo, choice.prefix)
			if err != nil {
				return err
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
			receipt, err := e.enqueueRequestTx(ctx, tx, attribution, Request{ExpectedConfigurationRevision: current.ConfigurationRevision, PullNumber: choice.number, HeadSHA: choice.head, Channel: current.Channel}, current.CapabilityFingerprint)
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
			continuation, err := continuationForSelection(ctx, tx, current.ProjectID, current.ID)
			if err != nil {
				return err
			}
			if continuation != nil {
				result, err := tx.ExecContext(ctx, `UPDATE review_hosted_continuations SET child_operation=? WHERE project_id=? AND child_selection=? AND child_operation IS NULL`, receipt.ID, current.ProjectID, current.ID)
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if n != 1 {
					return conflict()
				}
			}
			if _, err = tx.ExecContext(ctx, `RELEASE review_selection_child`); err != nil {
				return err
			}
			var automatic bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE project_id=? AND selection_id=?)`, current.ProjectID, current.ID).Scan(&automatic); err != nil {
				return err
			}
			if !automatic {
				if err := e.followExplicitWork(ctx, tx, attribution, choice.number); err != nil {
					return err
				}
			}
			return updateRun(ctx, tx, current, "selected", "", receipt.ID)
		})
	})
	if err == nil {
		// The scheduler result is already committed. Diagnostic storage failure
		// cannot roll back admission, source settlement, or the child operation.
		at, id, project, channel, candidates := time.Now(), r.ID, r.ProjectID, r.Channel, choice.decisions
		e.recordDecisionHistory(project, channel, func(ctx context.Context, tx *sql.Tx) error {
			var state, reason string
			var selected int64
			if err := tx.QueryRowContext(ctx, `SELECT s.state,s.reason,COALESCE(o.pull_number,0) FROM review_selections s LEFT JOIN review_operations o ON o.id=s.operation_id WHERE s.id=? AND s.project_id=?`, id, project).Scan(&state, &reason, &selected); err != nil {
				return err
			}
			return writeSelectionDecision(ctx, tx, project, channel, SelectionDecision{Phase: "selection", SelectionID: id, Outcome: state, Reason: reason, SelectedPullNumber: selected, Candidates: candidates}, at)
		})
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

// Selection fairness is separate from actual provider review concurrency. New
// projects precede projects already scanning; otherwise enqueue/requeue order wins. A completed scan cannot
// reclaim a slot ahead of an already queued competing project. Rechecking this same order inside the writer fences claim races.
func nextFairSelection(ctx context.Context, tx *sql.Tx) *sql.Row {
	return tx.QueryRowContext(ctx, `WITH eligible AS (
 SELECT s.* FROM review_selections s WHERE s.state='queued'
 AND (SELECT count(*) FROM review_operations WHERE state IN ('queued','preparing','posting','active','uncertain'))<?
 AND (SELECT count(*) FROM review_operations o WHERE o.project_id=s.project_id AND o.state IN ('queued','preparing','posting','active','uncertain'))<?
 ), manual AS (SELECT EXISTS(SELECT 1 FROM eligible e WHERE NOT EXISTS(SELECT 1 FROM review_automatic_selections a WHERE a.project_id=e.project_id AND a.selection_id=e.id)) AS waiting)
 SELECT s.project_id,s.id,`+selectionClaimRevision+` FROM eligible s CROSS JOIN manual
 ORDER BY CASE WHEN manual.waiting THEN 0 ELSE EXISTS(SELECT 1 FROM review_selections a WHERE a.project_id=s.project_id AND a.state='selecting') END,
 CASE WHEN manual.waiting THEN 0 ELSE julianday(s.updated_at) END,
 CASE WHEN manual.waiting THEN '' ELSE `+subMillisecondOrderSQL("s.updated_at")+` END,
 s.created_at,s.id LIMIT 1`, requestGlobalCapacity, requestProjectCapacity)
}

// workerFailureCode names an error's safe class without its message.
func workerFailureCode(err error) string {
	var failure *core.Error
	switch {
	case errors.As(err, &failure):
		return failure.Code
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	default:
		return fmt.Sprintf("%T", err)
	}
}
