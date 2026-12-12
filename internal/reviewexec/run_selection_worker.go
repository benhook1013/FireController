package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviews"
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
	pull       reviewprovider.Pull
	terminalAt string
	err        error
}

type selectionTerminalReader interface {
	PullWithTerminalTime(context.Context, string, int64) (reviewprovider.Pull, string, error)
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
	terminalReader, _ := r.reader.(selectionTerminalReader)
	for i, number := range numbers {
		completed[i] = make(chan struct{})
		if value, ok := r.pulls[repo][number]; ok {
			results[i].pull = value
			close(completed[i])
			continue
		}
		workers.Go(func() {
			defer close(completed[i])
			if terminalReader != nil {
				results[i].pull, results[i].terminalAt, results[i].err = terminalReader.PullWithTerminalTime(ctx, repo, number)
			} else {
				results[i].pull, results[i].err = r.reader.Pull(ctx, repo, number)
			}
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
	selectionOrder         []int64
	automaticBasisRevision int64
	state, reason          string
	sourceReason           string
	prefix                 []SourcePlan
	terminalTimes          map[int64]string
	number                 int64
	head                   string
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
		if automaticProjectRefused(err) {
			return err
		}
		var failure *core.Error
		if !errors.As(err, &failure) || failure.Code != "overloaded" {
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

func (e *Engine) chooseRun(ctx context.Context, r Run, repo int64, c Configuration, reader TargetReader) (runChoice, error) {
	return e.chooseRunWithSourceBudget(ctx, r, repo, c, reader, e.runSourceBudget)
}

func (e *Engine) chooseRunWithSourceBudget(ctx context.Context, r Run, repo int64, c Configuration, reader TargetReader, sourceBudget time.Duration) (runChoice, error) {
	if len(c.Queue) == 0 {
		return runChoice{state: "empty", reason: "queue_complete"}, nil
	}
	choice := runChoice{state: "empty", reason: "queue_complete"}
	sourceFailure := func(reason string) runChoice {
		choice.state, choice.reason, choice.sourceReason = "held", reason, reason
		return choice
	}
	queue := c.Queue
	if err := retryRunSelectionRead(ctx, func() error {
		return e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			choice.automaticBasisRevision, err = retainedAutomaticBasisRevision(ctx, tx, r)
			if err != nil {
				return err
			}
			queue, err = orderedConfiguredQueue(ctx, tx, r.ProjectID, c)
			return err
		})
	}); err != nil {
		return runChoice{}, err
	}
	choice.selectionOrder = slices.Clone(queue)
	reads := &runReads{reader: reader, repos: map[int64]reviewprovider.Repository{}, pulls: map[string]map[int64]reviewprovider.Pull{}}
	source := runSourceBudget{remaining: sourceBudget}
	var repository reviewprovider.Repository
	err := source.read(ctx, func(ctx context.Context) error {
		var err error
		repository, err = reads.Repository(ctx, repo)
		return err
	})
	if err != nil {
		return sourceFailure(runReason(err)), nil
	}
	if repository.ID != repo || !repositoryPattern(repository.FullName) || repository.DefaultBranch == "" {
		return sourceFailure("repository_changed"), nil
	}
	if index := slices.Index(queue, r.ExpectedPullNumber); index >= 0 {
		queue = queue[:index+1]
	}
	var window []runPullResult
	windowStart := 0
	for i, n := range queue {
		if err := ctx.Err(); err != nil {
			return runChoice{}, err
		}
		if i >= windowStart+len(window) {
			windowStart = i
			err = source.read(ctx, func(ctx context.Context) error {
				window = reads.pullWindow(ctx, repository.FullName, repository.ID, queue[i:min(i+4, len(queue))])
				return nil
			})
			if err != nil {
				return sourceFailure(runReason(err)), nil
			}
		}
		observed := window[i-windowStart]
		pull, err := observed.pull, observed.err
		if err != nil {
			return sourceFailure(runReason(err)), nil
		}
		if !sameTarget(pull, repo, n) || pull.State != "open" && pull.State != "closed" || pull.Merged && pull.State != "closed" {
			return sourceFailure("source_response_invalid"), nil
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
		if pull.State == "closed" {
			at := observed.terminalAt
			if at == "" && pull.Merged {
				// An ordinary same-read Pull can prove a merge, but cannot infer a closure time.
				at = pull.MergedAt
			}
			if at != "" {
				if choice.terminalTimes == nil {
					choice.terminalTimes = make(map[int64]string)
				}
				choice.terminalTimes[n] = at
			}
		}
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
				target, reason, err = e.runFront(ctx, tx, current, repo, choice.prefix)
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
			err := tx.QueryRowContext(ctx, `SELECT s.project_id,s.id,s.revision FROM review_selections s
 WHERE s.state='queued'
 AND (SELECT count(*) FROM review_operations WHERE state IN ('queued','preparing','posting','active','uncertain'))<?
 AND (SELECT count(*) FROM review_operations o WHERE o.project_id=s.project_id AND o.state IN ('queued','preparing','posting','active','uncertain'))<?
 ORDER BY s.created_at,s.id LIMIT 1`, requestGlobalCapacity, requestProjectCapacity).Scan(&project, &id, &expected)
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
	if err == nil && changed != "" {
		e.notifyOperation(changed)
	}
	if err != nil || selected == nil {
		return changed != "", err
	}
	r := *selected
	choice, readErr := e.chooseRun(ctx, r, repo, configuration, readers[configuration.CapabilityID])
	if ctx.Err() != nil {
		return true, nil
	}
	if readErr != nil {
		if automaticProjectRefused(readErr) {
			changed, err := e.holdRetainedFront(ctx, r)
			if err == nil && changed {
				e.notifyOperation(r.ID)
			}
			return true, err
		}
		var failure *core.Error
		if errors.As(readErr, &failure) && failure.Code == "local_read_unavailable" {
			// The basis read exhausted its bounded budget before producing a
			// usable snapshot. Retry only this exact claimed selection.
			return false, e.requeueClaimedRun(ctx, r) // ordinary idle delay under contention
		}
		return true, readErr
	}
	return e.finishRunChoice(ctx, r, repo, metadataPins, choice)
}

// Reset only the exact claim that could not finish. A different revision
// may have settled or been cancelled independently and must stay untouched.
func (e *Engine) requeueClaimedRun(ctx context.Context, r Run) error {
	return retryRunSelectionLocal(ctx, func() error {
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			current, err := readRun(ctx, tx, r.ProjectID, r.ID)
			if err != nil || current.State != "selecting" || current.Revision != r.Revision {
				return err
			}
			return updateRun(ctx, tx, current, "queued", "", "")
		})
	})
}

// Keep this malformed project held without stopping independent projects.
// Ordinary query and transaction errors still propagate.
func (e *Engine) holdRetainedFront(ctx context.Context, r Run) (bool, error) {
	changed := false
	err := retryRunSelectionLocal(ctx, func() error {
		changed = false
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			current, err := readRun(ctx, tx, r.ProjectID, r.ID)
			if err != nil || current.State != r.State || current.Revision != r.Revision {
				return err
			}
			if err := updateRun(ctx, tx, current, "held", "retained_front_unavailable", ""); err != nil {
				return err
			}
			changed = true
			return nil
		})
	})
	return changed && err == nil, err
}

// finishRunChoice validates and records a source selection in one local write.
func (e *Engine) finishRunChoice(ctx context.Context, r Run, repo int64, metadataPins map[int64]reviews.SourceMetadataPin, choice runChoice) (bool, error) {
	frontReadFailed := false
	err := retryRunSelectionLocal(ctx, func() error {
		frontReadFailed = false
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) (resultErr error) {
			current, err := readRun(ctx, tx, r.ProjectID, r.ID)
			if err != nil {
				return err
			}
			if current.State != r.State || current.Revision != r.Revision {
				return conflict()
			}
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
			if choice.automaticBasisRevision > 0 {
				revised, err := retainedAutomaticBasisRevision(ctx, tx, r)
				if err != nil {
					return err
				}
				if revised != choice.automaticBasisRevision {
					return updateRun(ctx, tx, current, "held", "selection_changed", "")
				}
			}
			if choice.selectionOrder != nil {
				ordered, err := orderedConfiguredQueue(ctx, tx, r.ProjectID, c)
				if err != nil {
					return err
				}
				if !slices.Equal(ordered, choice.selectionOrder) {
					return updateRun(ctx, tx, current, "held", "selection_changed", "")
				}
			}
			defer func() {
				if resultErr != nil {
					return
				}
				revised, err := retainedAutomaticBasisRevision(ctx, tx, r)
				if err != nil {
					resultErr = err
					return
				}
				if revised == 0 || revised != choice.automaticBasisRevision {
					return
				}
				var pull int64
				var state, reason string
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(o.pull_number,0),s.state,s.reason FROM review_selections s LEFT JOIN review_operations o ON o.id=s.operation_id WHERE s.id=? AND s.project_id=?`, r.ID, r.ProjectID).Scan(&pull, &state, &reason); err != nil {
					resultErr = err
					return
				}
				if state != "queued" && reason != "selection_changed" {
					resultErr = e.settleAutomaticBasis(ctx, tx, r, pull, pull == 0 && reason == "repository_changed")
				}
			}()
			if choice.state == "held" {
				for _, plan := range choice.prefix {
					if choice.sourceReason == "" && plan.SourceReason == "" {
						continue
					}
					pin, known := metadataPins[plan.Pull.Number]
					if !known {
						continue
					}
					_, continuous, sameDisplay, err := reviews.CheckSourceMetadataPin(ctx, tx, pin)
					if err != nil {
						return err
					}
					if !continuous || !sameDisplay {
						return updateRun(ctx, tx, current, "held", "selection_changed", "")
					}
				}
			}
			// The winner and every earlier verified source decision must
			// still describe the acquired prefix before publishing it.
			if choice.state == "selected" && choice.automaticBasisRevision > 0 {
				for _, plan := range choice.prefix {
					pin, known := metadataPins[plan.Pull.Number]
					if !known {
						continue
					}
					_, continuous, sameDisplay, err := reviews.CheckSourceMetadataPin(ctx, tx, pin)
					if err != nil {
						return err
					}
					if !continuous || (plan.Pull.Number != choice.number && plan.SourceReason != "" && !sameDisplay) {
						return updateRun(ctx, tx, current, "held", "selection_changed", "")
					}
				}
			}
			if err = publishSourcePlans(ctx, tx, core.Scope{ProjectID: current.ProjectID, PrincipalID: current.ActorID, WorkerID: current.WorkerID}, repo, metadataPins, choice.prefix, choice.terminalTimes); err != nil {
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
					_, reason, err := e.runFront(ctx, tx, current, repo, choice.prefix)
					if err != nil {
						frontReadFailed = true
						return err
					}
					if reason != choice.reason {
						return updateRun(ctx, tx, current, "held", "selection_changed", "")
					}
				}
				return updateRun(ctx, tx, current, "held", choice.reason, "")
			}
			front, reason, err := e.runFront(ctx, tx, current, repo, choice.prefix)
			if err != nil {
				frontReadFailed = true
				return err
			}
			if reason != "" {
				if choice.state == "selected" && choice.automaticBasisRevision > 0 && len(choice.prefix) < len(choice.selectionOrder) {
					// The winner no longer qualifies. We have not read the
					// rest of this queue, so do not consume the newer front.
					return updateRun(ctx, tx, current, "held", "selection_changed", "")
				}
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
			if choice.automaticBasisRevision > 0 {
				for _, plan := range choice.prefix {
					if plan.Pull.Number != choice.number {
						continue
					}
					matched, err := automaticSourceProjectionMatches(ctx, tx, r.ProjectID, plan)
					if err != nil {
						return err
					}
					if !matched {
						return updateRun(ctx, tx, current, "held", "selection_changed", "")
					}
					break
				}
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
			continuation, err := continuationForSelection(ctx, tx, current.ProjectID, current.ID)
			if err != nil {
				return err
			}
			if continuation != nil {
				result, err := tx.ExecContext(ctx, `UPDATE review_hosted_continuations SET child_operation=? WHERE project_id=? AND child_selection=? AND child_operation IS NULL`, receipt.ID, current.ProjectID, current.ID)
				if err != nil {
					return err
				}
				changed, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if changed != 1 {
					return conflict()
				}
			}
			if err := updateRun(ctx, tx, current, "selected", "", receipt.ID); err != nil {
				return err
			}

			return nil
		})
	})
	// A failed final read is returned directly by the write callback,
	// before any child request is enqueued. The transaction has not
	// committed. Do not reset a claim on write or commit ambiguity.
	var storageFailure *core.Error
	if automaticProjectRefused(err) {
		changed, holdErr := e.holdRetainedFront(ctx, r)
		if !changed {
			return true, holdErr
		}
		err = holdErr
	} else if err != nil && frontReadFailed && ctx.Err() == nil &&
		errors.As(core.NormalizeStorageError(err), &storageFailure) && storageFailure.Code == "overloaded" {
		return false, e.requeueClaimedRun(ctx, r)
	}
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
