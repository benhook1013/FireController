package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	sqlite3 "modernc.org/sqlite/lib"
)

// Preparation is the adapter's verified exact target and action body. Preparing
// may read providers and local Git, but must not post or spend a review. Hosted
// preparation may issue its separately journaled, fixed non-review allowance
// query; neither that query nor its reply grants final dispatch permission.
type Preparation struct {
	Anchor Anchor
	Intent string
}

// Result describes external execution only. Completed is not policy credit or
// merge readiness. The adapter must retain its bounded capture/evidence before
// returning a proven terminal result; unresolved outcomes return uncertain.
type Result struct {
	State, Reason, ExternalID string
}

// Driver is an in-process operator-selected adapter, never a client-provided
// command. The journal records intent before Dispatch can perform its action.
type Driver interface {
	Prepare(context.Context, Operation, Configuration, Attempt) (Preparation, error)
	Dispatch(context.Context, Operation, Attempt, func(context.Context, string) error) (Result, error)
}

// Start validates and owns one supervisor, committing crash recovery before
// returning success. The owner calls it before accepting requests, then waits
// for the single terminal result and closed channel during shutdown.
func (e *Engine) Start(ctx context.Context, drivers map[string]Driver) (<-chan error, error) {
	if ctx == nil {
		return nil, invalid()
	}
	owned := make(map[string]Driver, len(drivers))
	for id, d := range drivers {
		if d == nil || reflect.ValueOf(d).Kind() == reflect.Pointer && reflect.ValueOf(d).IsNil() {
			return nil, invalid()
		}
		if _, ok := e.capabilities[id]; !ok {
			return nil, invalid()
		}
		owned[id] = d
	}
	for id := range e.capabilities {
		if owned[id] == nil {
			return nil, invalid()
		}
	}
	if !e.running.CompareAndSwap(false, true) {
		return nil, conflict()
	}
	skipped, err := e.reconcilePreparingDrivers(ctx, owned)
	if err != nil {
		e.running.Store(false)
		return nil, err
	}
	if err := e.recoverInterrupted(ctx, skipped); err != nil {
		e.running.Store(false)
		return nil, err
	}
	done := make(chan error, 1)
	go func() {
		err := e.supervise(ctx, owned, skipped)
		e.running.Store(false)
		done <- err
		close(done)
	}()
	return done, nil
}

// supervise owns two finite work slots. A shared probe permit lets either idle
// worker probe retained Draft waits without occupying both workers. Provider
// waits never hold a database transaction. Unreadable startup CLI recovery
// sources have a separate serialized retry owner, not a provider work slot.
func (e *Engine) supervise(ctx context.Context, owned map[string]Driver, skipped map[string]bool) error {
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	failures := make(chan error, 1)
	var workers sync.WaitGroup
	workers.Go(func() {
		if err := e.retrySkippedCLIPreparations(workCtx, skipped); err != nil && workCtx.Err() == nil {
			select {
			case failures <- err:
			default:
			}
			cancelWork()
		}
	})
	for worker := range 2 {
		workers.Go(func() {
			timer := time.NewTimer(0)
			defer timer.Stop()
			for {
				select {
				case <-workCtx.Done():
					return
				case <-e.wake:
				case <-timer.C:
				}
				if workCtx.Err() != nil {
					return
				}
				if err := e.processNextInLane(workCtx, owned, worker); err != nil {
					select {
					case failures <- err:
					default:
					}
					cancelWork()
					return
				}
				timer.Reset(500 * time.Millisecond)
			}
		})
	}
	workers.Wait()
	select {
	case err := <-failures:
		return err
	default:
		return nil
	}
}

func (e *Engine) pending(ctx context.Context) ([]Operation, error) {
	return e.pendingForWorker(ctx, true)
}

type pendingScanPosition struct{ createdAt, id string }

type pendingExhaustion struct {
	beforeTimedOut, timedOut, afterFullBatch pendingScanPosition
}

// Record the slow row only after retaining the prefix replay cursor. A Draft
// probe does not advance the ordinary cursor and may be the only returned item.
func retainPendingExhaustion(advance func(pendingScanPosition), cursor pendingScanPosition, firstOrdinary *pendingScanPosition, before, timedOut pendingScanPosition, receipt *pendingExhaustion) {
	if firstOrdinary != nil {
		cursor = *firstOrdinary
	}
	advance(cursor)
	if receipt != nil {
		*receipt = pendingExhaustion{beforeTimedOut: before, timedOut: timedOut}
	}
}

// Expiry can surface as an empty, row-local unavailable classification. A
// nonempty successful validation stays eligible for guarded admission.
func pendingCandidateReadError(ctx context.Context, o Operation, err error, chargeEmptyExpiry bool) error {
	if err == nil && o.ID == "" && chargeEmptyExpiry {
		return ctx.Err()
	}
	return pendingScanError(ctx, err)
}

func (e *Engine) finishPendingBatch(worker int, receipt pendingExhaustion, examined, overloaded bool) {
	if !examined || overloaded {
		return
	}
	if receipt.timedOut != (pendingScanPosition{}) {
		e.rewindTimedOutPendingCandidate(worker, receipt.beforeTimedOut, receipt.timedOut)
		return
	}
	if receipt.afterFullBatch != (pendingScanPosition{}) {
		e.pendingScanMu.Lock()
		e.pendingScanCursor[worker] = receipt.afterFullBatch
		e.pendingScanMu.Unlock()
	}
}

// Allow a candidate whose remaining snapshot budget ran out one fresh retry.
// A second timeout rotates past it for this traversal only; the normal wrap
// revisits it without changing eligibility or the queued operation.
func (e *Engine) rewindTimedOutPendingCandidate(worker int, before, candidate pendingScanPosition) {
	e.pendingScanMu.Lock()
	defer e.pendingScanMu.Unlock()
	if e.pendingScanTimeout[worker] == candidate {
		e.pendingScanTimeout[worker] = pendingScanPosition{}
		e.pendingScanCursor[worker] = candidate
		return
	}
	e.pendingScanTimeout[worker] = candidate
	e.pendingScanCursor[worker] = before
}

func (e *Engine) pendingCandidateHasFreshRetry(worker int, candidate pendingScanPosition) bool {
	e.pendingScanMu.Lock()
	defer e.pendingScanMu.Unlock()
	return e.pendingScanTimeout[worker] == candidate
}

// A completed candidate validation ends its timeout streak, including when
// current admission says there is no eligible work for that row.
func (e *Engine) finishPendingCandidateValidation(worker int, candidate pendingScanPosition) {
	e.pendingScanMu.Lock()
	defer e.pendingScanMu.Unlock()
	if e.pendingScanTimeout[worker] == candidate {
		e.pendingScanTimeout[worker] = pendingScanPosition{}
	}
}

// Transaction rollback caused by this scan's own deadline is not a storage
// outage. Preserve unrelated failures even if the deadline happens concurrently.
func pendingScanError(ctx context.Context, err error) error {
	if ctx.Err() != nil && (errors.Is(err, sql.ErrTxDone) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return ctx.Err()
	}
	return err
}

func (e *Engine) pendingForWorker(ctx context.Context, probeDrafts bool) ([]Operation, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return e.scanPendingForWorker(ctx, probeDrafts, 256)
}

// scanPendingForWorker separates bounded batch traversal from the worker budget.
// Callers supply the snapshot deadline and maximum ordinary candidates.
func (e *Engine) scanPendingForWorker(ctx context.Context, probeDrafts bool, batchLimit int) ([]Operation, error) {
	worker := 0
	if probeDrafts {
		worker = 1
	}
	return e.scanPendingInLane(ctx, probeDrafts, batchLimit, worker, nil)
}

// Bound quota prefiltering independently for each account and for the whole
// scan. A lookup that cannot finish is not evidence of an account hold.
const (
	pendingCLIQuotaBudget     = 250 * time.Millisecond
	pendingCLIQuotaPerAccount = 100 * time.Millisecond
)

func pendingCLIQuotaCheck(scan, budget context.Context, check func(context.Context) (bool, error)) (bool, error) {
	if err := scan.Err(); err != nil {
		return false, err
	}
	if budget.Err() != nil {
		return false, nil // Unexamined accounts remain eligible for final admission.
	}
	account, cancel := context.WithTimeout(budget, pendingCLIQuotaPerAccount)
	defer cancel()
	held, err := check(account)
	if scan.Err() == nil && account.Err() == context.DeadlineExceeded {
		var coded interface{ Code() int }
		if errors.Is(err, context.DeadlineExceeded) ||
			(errors.As(err, &coded) && coded.Code()&0xff == sqlite3.SQLITE_INTERRUPT) {
			return false, nil
		}
	}
	return held, err
}

func (e *Engine) scanPendingInLane(ctx context.Context, probeDrafts bool, batchLimit, worker int, receipt *pendingExhaustion) ([]Operation, error) {
	return e.scanPendingWithQuotaBudget(ctx, probeDrafts, batchLimit, worker, receipt, pendingCLIQuotaBudget)
}

func (e *Engine) scanPendingWithQuotaBudget(ctx context.Context, probeDrafts bool, batchLimit, worker int, receipt *pendingExhaustion, quotaBudget time.Duration) (operations []Operation, resultErr error) {
	// SQL may report ErrTxDone after the scan deadline rolls back its transaction.
	defer func() {
		resultErr = pendingScanError(ctx, resultErr)
	}()
	// Snapshot candidates and reservations together, without entering writer
	// admission. StartAttempt still rechecks reservations transactionally.
	tx, err := e.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := e.sampleExecutionTime()
	args := make([]any, 0, 5*len(e.capabilities)+1)
	type accountKey struct{ provider, account string }
	quotaHeld := make(map[accountKey]bool)
	// The child bounds only statements. The parent owns the read-only
	// transaction so a quota timeout leaves the same snapshot usable.
	quotaCtx, cancelQuota := context.WithTimeout(ctx, quotaBudget)
	defer cancelQuota()
	for _, capability := range e.capabilities {
		held := false
		if slices.Contains(capability.Channels, "cli") {
			key := accountKey{capability.Provider, capability.Account}
			var checked bool
			held, checked = quotaHeld[key]
			if !checked {
				held, err = pendingCLIQuotaCheck(ctx, quotaCtx, func(account context.Context) (bool, error) {
					due, err := cliAccountRetryDeadline(account, tx, capability, now)
					// Retained identity and wait damage hold only this
					// account; unrelated storage errors fail the scan.
					if isWaitUnavailable(err) || isStoredUnavailable(err, storedOperationIdentity) || isRetainedOperationDecodeError(err) {
						return true, nil
					}
					if err != nil || now.Before(due) {
						return err == nil, err
					}
					free, err := e.cliAccountFree(account, tx, capability.Provider, capability.Account)
					if isWaitUnavailable(err) {
						return true, nil
					}
					return free <= 0, err
				})
				if err != nil {
					return nil, err
				}
				quotaHeld[key] = held
			}
		}
		args = append(args, capability.ID, capability.Provider, capability.Account, capability.Fingerprint, held)
	}
	cancelQuota()
	args = append(args, now.UTC().Format(time.RFC3339Nano))

	// Only matching retained bindings can be skipped as busy. Missing/changed
	// capabilities remain candidates for StartAttempt's normal hold handling.
	query := `WITH installed(id,provider,account,fingerprint,cli_quota_held) AS (VALUES (NULL,NULL,NULL,NULL,0)` + strings.Repeat(`,(?,?,?,?,?)`, len(e.capabilities)) + `)
	SELECT o.project_id,o.id,o.channel,o.capability_fingerprint,o.created_at FROM review_operations o
	JOIN review_execution_config c ON c.project_id=o.project_id AND c.revision=o.configuration_revision
	JOIN projects p ON p.id=o.project_id
	LEFT JOIN installed i ON i.id=CASE WHEN json_valid(c.body_json) THEN json_extract(c.body_json,'$.capability_id') END AND i.fingerprint=o.capability_fingerprint
	WHERE o.state='queued'
	AND NOT (o.channel='cli' AND COALESCE(i.cli_quota_held,0)=1 AND EXISTS (
  SELECT 1 FROM review_execution_config latest WHERE latest.project_id=o.project_id
  AND latest.revision=(SELECT MAX(revision) FROM review_execution_config WHERE project_id=o.project_id)
  AND CASE WHEN json_valid(latest.body_json) THEN json_extract(latest.body_json,'$.capability_id') END=i.id))
	AND NOT EXISTS (SELECT 1 FROM review_operation_waits w WHERE w.operation_id=o.id AND (w.paused=1 OR (w.retry_not_before<>'' AND julianday(w.retry_not_before)>julianday(?))))
	AND NOT EXISTS (SELECT 1 FROM review_execution_config latest WHERE latest.project_id=o.project_id AND latest.revision=(SELECT MAX(revision) FROM review_execution_config WHERE project_id=o.project_id) AND json_valid(latest.body_json) AND json_extract(latest.body_json,'$.paused')=1)
	AND NOT EXISTS (SELECT 1 FROM review_execution_reservations r WHERE r.provider=i.provider AND r.account=i.account AND r.action_class=o.channel AND o.channel='hosted' AND r.repository_id=p.github_repository_id)
	AND NOT EXISTS (SELECT 1 FROM review_execution_reservations r WHERE r.provider=i.provider AND r.repository_id=p.github_repository_id AND r.pull_number=o.pull_number AND r.action_class=o.channel)`
	type configurationSnapshot struct {
		configuration Configuration
		revision      int64
	}
	configurations := map[string]configurationSnapshot{}
	emptyPredecessors := map[queuePriorityKey]bool{}
	readCandidate := func(project, operation string) (Operation, error) {
		o, err := readOperation(ctx, tx, project, operation)
		if err != nil {
			if e.skipUnavailableWait(ctx, o, err) || e.skipUnavailableOperation(ctx, o, err) {
				return Operation{}, nil
			}
			return Operation{}, err
		}
		if o.State != "queued" {
			return Operation{}, nil
		}
		configuration, ok := configurations[o.ProjectID]
		if !ok {
			c, revision, err := readConfiguration(ctx, tx, o.ProjectID)
			if err != nil {
				if e.skipUnavailableConfiguration(ctx, o, err) {
					return Operation{}, nil
				}
				return Operation{}, err
			}
			configuration = configurationSnapshot{c, revision}
			configurations[o.ProjectID] = configuration
		}
		c, revision := configuration.configuration, configuration.revision
		// Filter damaged retained history before returning this candidate. Otherwise
		// a partial scan can rewind to an intent that final admission always skips.
		// Ordinary incompatibility still reaches StartAttempt's hold handling.
		if _, err := compatibleQueuedConfiguration(ctx, tx, o, c, revision); err != nil {
			if e.skipUnavailableConfiguration(ctx, o, err) {
				return Operation{}, nil
			}
			return Operation{}, err
		}
		earlier, err := e.earlierQueuedReviewIntentInSnapshot(ctx, tx, o, c, revision, emptyPredecessors)
		if err != nil {
			if e.skipUnavailableConfiguration(ctx, o, err) || e.skipUnavailableWait(ctx, o, err) || e.skipUnavailableOperation(ctx, o, err) {
				return Operation{}, nil
			}
			return Operation{}, err
		}
		if earlier != nil {
			return Operation{}, nil
		}
		return o, nil
	}
	// Draft probes use their own window so a full ordinary queue cannot
	// conceal a ready Draft, and Drafts cannot fill the dispatch window.
	var out []Operation
	if probeDrafts {
		e.draftProbeMu.Lock()
		cursor := e.draftProbeCursor
		e.draftProbeMu.Unlock()
		// Seek the raw Draft index before evaluating joins and eligibility.
		// A bounded page must make progress even if every row is ineligible.
		readPage := func(after string) ([]Operation, error) {
			rows, err := tx.QueryContext(ctx, `SELECT project_id,id FROM review_operations INDEXED BY review_operations_draft_probe WHERE state='queued' AND channel='cli' AND reason='cli_draft_wait' AND id>? ORDER BY id LIMIT ?`, after, cliDraftProbeCapacity+1)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var drafts []Operation
			for rows.Next() {
				o := Operation{Channel: "cli", Reason: cliDraftWait}
				if err := rows.Scan(&o.ProjectID, &o.ID); err != nil {
					return nil, err
				}
				drafts = append(drafts, o)
			}
			return drafts, rows.Err()
		}
		drafts, err := readPage(cursor)
		if err != nil {
			return nil, err
		}
		if len(drafts) == 0 && cursor != "" {
			drafts, err = readPage("")
			if err != nil {
				return nil, err
			}
		}
		for _, draft := range drafts {
			// Advance before any eligibility work that can exhaust the budget.
			// This is only a scan cursor, never admission or a provider claim.
			e.draftProbeMu.Lock()
			e.draftProbeCursor = draft.ID
			e.draftProbeMu.Unlock()
			var eligible string
			filterArgs := append(append([]any(nil), args...), draft.ID)
			err := tx.QueryRowContext(ctx, `SELECT id FROM (`+query+` AND o.id=?)`, filterArgs...).Scan(&eligible)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if e.nextDraftProbe([]Operation{draft}) == "" {
				continue
			}
			o, err := readCandidate(draft.ProjectID, draft.ID)
			if err != nil {
				return nil, err
			}
			if o.ID != "" {
				out = append(out, o)
			}
			break
		}
	}
	// Each supervisor worker retains only a scan position, never eligibility.
	// Advance before validating a row so a single expensive blocked candidate
	// cannot restart the same prefix after every bounded-snapshot timeout.
	e.pendingScanMu.Lock()
	cursor := e.pendingScanCursor[worker]
	e.pendingScanMu.Unlock()
	advance := func(position pendingScanPosition) {
		e.pendingScanMu.Lock()
		e.pendingScanCursor[worker] = position
		e.pendingScanMu.Unlock()
	}
	// Read raw ordered candidates first: SQL-side eligibility filters must not
	// consume the entire snapshot before we can advance the scan cursor.
	rows, err := tx.QueryContext(ctx, `SELECT o.project_id,o.id,o.channel,o.created_at,o.reason FROM review_operations o WHERE o.state='queued' AND (o.created_at,o.id)>(?,?) ORDER BY o.created_at,o.id`, cursor.createdAt, cursor.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Apply the dispatch bound after filtering known waits and unavailable
	// accounts. The read transaction supplies the overall scan deadline.
	limit := len(out) + batchLimit
	position := cursor
	var firstReturned *pendingScanPosition
	resumeReturned := func() {
		if firstReturned != nil {
			advance(*firstReturned)
		}
	}
	for len(out) < limit && rows.Next() {
		var project, operation, channel, createdAt, reason string
		if err := rows.Scan(&project, &operation, &channel, &createdAt, &reason); err != nil {
			advance(cursor)
			return nil, err
		}
		before := position
		position = pendingScanPosition{createdAt, operation}
		advance(position)
		if channel == "cli" && reason == cliDraftWait {
			continue
		}
		var eligible string
		filterArgs := append(append([]any(nil), args...), operation)
		filterErr := tx.QueryRowContext(ctx, `SELECT id FROM (`+query+` AND o.id=?)`, filterArgs...).Scan(&eligible)
		if errors.Is(filterErr, sql.ErrNoRows) {
			e.finishPendingCandidateValidation(worker, position)
			continue
		}
		if filterErr != nil {
			filterErr = pendingScanError(ctx, filterErr)
			if errors.Is(filterErr, context.DeadlineExceeded) {
				if len(out) == 0 {
					e.rewindTimedOutPendingCandidate(worker, before, position)
				} else {
					advance(before)
				}
			} else {
				advance(cursor)
			}
			if len(out) != 0 && errors.Is(filterErr, context.DeadlineExceeded) {
				retainPendingExhaustion(advance, cursor, firstReturned, before, position, receipt)
				return out, nil
			}
			return nil, filterErr
		}
		o, err := readCandidate(project, operation)
		// Without a returned prefix, a known unavailable row may consume the
		// budget while classifying its local failure. Keep traversal progress
		// unless this exact row is already on its recorded fresh retry.
		chargeEmptyExpiry := len(out) != 0 ||
			(ctx.Err() != nil && e.pendingCandidateHasFreshRetry(worker, position))
		if err = pendingCandidateReadError(ctx, o, err, chargeEmptyExpiry); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				if len(out) == 0 {
					e.rewindTimedOutPendingCandidate(worker, before, position)
				} else {
					advance(before)
				}
			} else {
				advance(cursor) // Never rotate past an operational storage failure.
			}
			if len(out) != 0 && errors.Is(err, context.DeadlineExceeded) {
				retainPendingExhaustion(advance, cursor, firstReturned, before, position, receipt)
				return out, nil
			}
			return nil, err
		}
		e.finishPendingCandidateValidation(worker, position)
		if o.ID != "" {
			if firstReturned == nil {
				firstReturned = &before
			}
			out = append(out, o)
		}
	}
	if err := rows.Err(); err != nil {
		err = pendingScanError(ctx, err)
		if !errors.Is(err, context.DeadlineExceeded) {
			advance(cursor)
		}
		if len(out) != 0 && errors.Is(err, context.DeadlineExceeded) {
			resumeReturned()
			return out, nil
		}
		return nil, err
	}
	if len(out) < limit {
		e.pendingScanMu.Lock()
		e.pendingScanCursor[worker] = pendingScanPosition{}
		e.pendingScanTimeout[worker] = pendingScanPosition{}
		e.pendingScanMu.Unlock()
	} else {
		// Keep the replay position until admission confirms the full batch
		// was examined without a claim, timeout or writer overload.
		resumeReturned()
		if receipt != nil {
			receipt.afterFullBatch = position
		}
	} // End of snapshot: wrap to oldest next pass.
	return out, nil
}

// preparationReason exposes only selected stable classifications, never adapter
// diagnostics, paths, provider response text or arbitrary error details.
func preparationReason(err error) string {
	var failure *core.Error
	if errors.As(err, &failure) {
		if failure.Code == "review_evidence_pending" || failure.Code == "review_capacity" || failure.Code == "pull_scheduling_paused" || failure.Code == "automation_authorization_changed" {
			return failure.Code
		}
		if details, ok := failure.Details.(map[string]string); failure.Code == "review_held" && ok {
			if sourceRefusalReason(details["reason"]) {
				return details["reason"]
			}
			switch reason := details["reason"]; reason {
			case "pull_draft", "source_changed", "target_changed":
				return reason
			case "source_obligations_pending", "repository_changed", "allowance_exhausted", "allowance_unavailable", "target_already_covered", "predecessor_identity_changed", "predecessor_unavailable", "predecessor_unfinished", "execution_binding_changed", "preparation_duplicate", "source_unavailable", "source_cache_pack_limit", "workspace_unavailable", "workspace_changed", "comparison_unavailable", "project_file_limit", "provider_activity_unproven", "provider_review_active", "provider_actor_unproven", "hosted_allowance_unproven", "hosted_allowance_cooldown", "standing_baseline_unproven":
				return reason
			}
		}
	}
	var diagnostic *preparationFailure
	if errors.As(err, &diagnostic) &&
		diagnostic.stage == "source_resolution" && diagnostic.cause == "provider_rate_limited" {
		return diagnostic.Error()
	}
	return "preparation_failed"
}

// A malformed retained configuration affects this candidate's authority, not
// the database or other projects. Preserve the request and its queue turn. The
// bounded process-local throttle limits diagnostics, never admission or retries.
func (e *Engine) skipUnavailableConfiguration(ctx context.Context, o Operation, err error) bool {
	if !isStoredUnavailable(err, storedConfigurationHistory) {
		return false
	}
	now := e.sampleExecutionTime()
	e.configurationFailureMu.Lock()
	defer e.configurationFailureMu.Unlock()
	if e.configurationFailureNext[o.ID].After(now) {
		return true
	}
	for id, next := range e.configurationFailureNext {
		if !next.After(now) {
			delete(e.configurationFailureNext, id)
		}
	}
	if len(e.configurationFailureNext) >= 256 {
		return true
	}
	if e.configurationFailureNext == nil {
		e.configurationFailureNext = make(map[string]time.Time)
	}
	e.configurationFailureNext[o.ID] = now.Add(30 * time.Second)
	slog.WarnContext(ctx, "Review candidate configuration history unavailable", "project_id", o.ProjectID, "operation_id", o.ID, "reason", "configuration_history_unavailable")
	return true
}

// Invalid retained operation identity refuses only its candidate. Storage and
// context errors must still fail the scan rather than masquerade as corruption.
func (e *Engine) skipUnavailableOperation(ctx context.Context, o Operation, err error) bool {
	if !isStoredUnavailable(err, storedOperationIdentity) && !isRetainedOperationDecodeError(err) {
		return false
	}
	now := e.sampleExecutionTime()
	e.configurationFailureMu.Lock()
	defer e.configurationFailureMu.Unlock()
	key := "operation:" + o.ID
	if e.configurationFailureNext[key].After(now) {
		return true
	}
	for id, next := range e.configurationFailureNext {
		if !next.After(now) {
			delete(e.configurationFailureNext, id)
		}
	}
	if len(e.configurationFailureNext) >= 256 {
		return true
	}
	if e.configurationFailureNext == nil {
		e.configurationFailureNext = make(map[string]time.Time)
	}
	e.configurationFailureNext[key] = now.Add(30 * time.Second)
	slog.WarnContext(ctx, "Review candidate operation identity unavailable", "project_id", o.ProjectID, "operation_id", o.ID, "reason", "operation_identity_unavailable")
	return true
}

// Typed wait validation failures refuse only this candidate and its guarded scope. Real
// database and context failures retain their normal supervisor behavior.
func (e *Engine) skipUnavailableWait(ctx context.Context, o Operation, err error) bool {
	if !validChannel(o.Channel) || !isWaitUnavailable(err) {
		return false
	}
	now := e.sampleExecutionTime()
	e.configurationFailureMu.Lock()
	defer e.configurationFailureMu.Unlock()
	key := o.Channel + "-wait:" + o.ID
	if e.configurationFailureNext[key].After(now) {
		return true
	}
	for id, next := range e.configurationFailureNext {
		if !next.After(now) {
			delete(e.configurationFailureNext, id)
		}
	}
	if len(e.configurationFailureNext) >= 256 {
		return true
	}
	if e.configurationFailureNext == nil {
		e.configurationFailureNext = make(map[string]time.Time)
	}
	e.configurationFailureNext[key] = now.Add(30 * time.Second)
	slog.WarnContext(ctx, "Review candidate wait history unavailable", "project_id", o.ProjectID, "operation_id", o.ID, "channel", o.Channel, "reason", o.Channel+"_wait_history_unavailable")
	return true
}

func (e *Engine) processNext(ctx context.Context, drivers map[string]Driver) error {
	return e.processNextInLane(ctx, drivers, 0)
}

// Each supervised worker owns its ordinary scan lane across Draft permit changes.
func (e *Engine) processNextInLane(ctx context.Context, drivers map[string]Driver, worker int) error {
	probe := e.draftProbePermit.CompareAndSwap(false, true)
	release := func() {
		if probe {
			e.draftProbePermit.Store(false)
			probe = false
		}
	}
	defer release()
	return e.processNextWithProbe(ctx, drivers, probe, release, worker)
}

func (e *Engine) processNextForWorker(ctx context.Context, drivers map[string]Driver, probeDrafts bool) error {
	worker := 0
	if probeDrafts {
		worker = 1
	}
	return e.processNextWithProbe(ctx, drivers, probeDrafts, func() {}, worker)
}

func (e *Engine) processNextWithProbe(ctx context.Context, drivers map[string]Driver, probeDrafts bool, releaseProbe func(), worker int) error {
	scanCtx, cancelScan := context.WithTimeout(ctx, 2*time.Second)
	var receipt pendingExhaustion
	operations, err := e.scanPendingInLane(scanCtx, probeDrafts, 256, worker, &receipt)
	cancelScan()
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
		return persistenceFailure()
	}
	return e.processPendingBatch(ctx, drivers, releaseProbe, worker, operations, receipt)
}

func (e *Engine) processPendingBatch(ctx context.Context, drivers map[string]Driver, releaseProbe func(), worker int, operations []Operation, receipt pendingExhaustion) error {
	overloaded := false
	claimed := false
	for _, o := range operations {
		if ctx.Err() != nil {
			return nil
		}
		proceed, draftReady, explicitCLI, err := e.checkCLIDraft(ctx, o, drivers)
		// Selection includes at most one Draft intent, ahead of ordinary work.
		// Its bounded source read is over; never retain the permit during a
		// potentially long preparation or dispatch.
		releaseProbe()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if e.skipUnavailableConfiguration(ctx, o, err) || e.skipUnavailableWait(ctx, o, err) || e.skipUnavailableOperation(ctx, o, err) {
				continue
			}
			var refusal *core.Error
			if errors.As(err, &refusal) && (refusal.Code == "overloaded" || refusal.Code == "review_conflict") {
				overloaded = overloaded || refusal.Code == "overloaded"
				continue
			}
			return persistenceFailure()
		}
		if !proceed {
			continue
		}
		var draftReadyRevision int64
		if draftReady {
			draftReadyRevision = o.Revision
		}
		a, err := e.startAttempt(ctx, o.ProjectID, o.ID, draftReadyRevision, o.Revision)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if e.skipUnavailableConfiguration(ctx, o, err) || e.skipUnavailableWait(ctx, o, err) || e.skipUnavailableOperation(ctx, o, err) {
				continue
			}
			var failure *core.Error
			if errors.As(err, &failure) {
				switch failure.Code {
				case "review_busy", "review_conflict", "overloaded", "pull_scheduling_paused":
					overloaded = overloaded || failure.Code == "overloaded"
					continue
				}
			}
			return persistenceFailure()
		}
		if a.ID == "" {
			continue
		}
		claimed = true
		// The operation retained its exact configuration revision; StartAttempt
		// has already checked that this is still the current configuration.
		c, err := e.configurationRevision(ctx, o.ProjectID, o.ConfigurationRevision)
		if err != nil {
			if ctx.Err() != nil {
				return e.finishPreparation(a, "cancelled", "supervisor_stopping")
			}
			return persistenceFailure()
		}
		driver := drivers[c.CapabilityID]
		if driver == nil {
			return e.finishPreparation(a, "held", "capability_unavailable")
		}
		prepareCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		prepared, err := driver.Prepare(prepareCtx, o, c, a)
		cancel()
		if err != nil {
			var sourceChanged *IntentSourceChanged
			if ctx.Err() == nil && errors.As(err, &sourceChanged) {
				// Only an automatic selection may authorize another comparison.
				// Explicit requests and manually selected children stay pinned.
				var automatic string
				checkErr := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
					var err error
					automatic, err = automaticOperationSelection(ctx, tx, o)
					return err
				})
				if checkErr != nil {
					return persistenceFailureAt("intent_rebind_origin", checkErr, o.ID, a.ID)
				}
				if automatic == "" {
					return e.finishPreparation(a, "held", "target_changed")
				}
				_, replaceErr := e.replacePreparingIntent(ctx, o, a, sourceChanged.Source)
				if replaceErr == nil {
					return nil
				}
				var stopping *unusedSourceRetryShutdown
				if errors.As(replaceErr, &stopping) {
					return e.finishPreparation(a, "cancelled", "supervisor_stopping")
				}
				var refusal *core.Error
				if errors.As(replaceErr, &refusal) && refusal.Status >= 400 && refusal.Status < 500 {
					return e.finishPreparation(a, "held", preparationReason(replaceErr))
				}
				return persistenceFailureAt("intent_rebind", replaceErr, o.ID, a.ID)
			}
			if ctx.Err() == nil {
				deferred, gateErr := e.deferRetainedSourceGate(ctx, a, err)
				if gateErr != nil {
					var stopping *unusedSourceRetryShutdown
					if errors.As(gateErr, &stopping) {
						return e.finishPreparation(a, "cancelled", "supervisor_stopping")
					}
					return persistenceFailureAt("source_gate_deferral", gateErr, o.ID, a.ID)
				}
				if deferred {
					return nil
				}
				scheduled, retryErr := e.ScheduleSourceRetry(ctx, a.ProjectID, a.ID, a.Revision, err)
				if retryErr != nil {
					var stopping *unusedSourceRetryShutdown
					if errors.As(retryErr, &stopping) {
						return e.finishPreparation(a, "cancelled", "supervisor_stopping")
					}
					return persistenceFailureAt("source_retry_schedule", retryErr, o.ID, a.ID)
				}
				if scheduled {
					return nil
				}
			}
			var recoverable *PreparationRecoveryError
			if errors.As(err, &recoverable) {
				return err
			}
			if ctx.Err() == nil && e.skipUnavailableOperation(ctx, o, err) {
				// The retained identity does not support settling this preparation.
				continue
			}
			state := "held"
			reason := preparationReason(err)
			var stage *preparationFailure
			if o.Channel == "cli" && errors.As(err, &stage) && stage.stage == "source_resolution" && stage.cause == "provider_transient" {
				reason = transientCLISourceHold
			}
			if explicitCLI && reason == "pull_draft" {
				reason = cliDraftWait
			}
			if o.Channel == "hosted" && reason == "hosted_allowance_cooldown" || o.Channel == "cli" && reason == "allowance_exhausted" {
				// Shutdown cannot discard already-retained quota proof. Keep the
				// unused preparation reserved for startup's evidence-based recovery.
				if ctx.Err() != nil {
					return &PreparationRecoveryError{Err: ctx.Err()}
				}
				_, scheduleErr := e.persistCooldown(ctx, o, a)
				if scheduleErr == nil {
					return nil
				}
				if ctx.Err() != nil {
					return &PreparationRecoveryError{Err: scheduleErr}
				}
				var refusal *core.Error
				if !cooldownEvidenceUnavailable(o.Channel, scheduleErr) && (!errors.As(scheduleErr, &refusal) || refusal.Code != "review_cooldown_elapsed") {
					return scheduleErr
				}
			}
			if ctx.Err() != nil {
				state = "cancelled"
				reason = "supervisor_stopping"
			}
			_, advanceErr := e.persistAdvance(a, state, reason, "", sourceRefusalFromError(err, state, reason, o.PullNumber))
			return advanceErr
		}
		admitted, err := e.Admit(ctx, o.ProjectID, a.ID, a.Revision, prepared.Anchor, prepared.Intent)
		if err != nil {
			if ctx.Err() != nil {
				return e.finishPreparation(a, "cancelled", "supervisor_stopping")
			}
			// Preserve the unused preparation and reservation on damaged retained
			// history, without stopping unrelated candidates.
			if e.skipUnavailableConfiguration(ctx, o, err) || e.skipUnavailableWait(ctx, o, err) || e.skipUnavailableOperation(ctx, o, err) {
				continue
			}
			var refusal *core.Error
			if errors.As(err, &refusal) && (refusal.Code == CLICapacityBusyReason || refusal.Code == "pull_scheduling_paused" || refusal.Code == "automation_authorization_changed" || refusal.Code == "external_hosted_pending") {
				return e.finishPreparation(a, "held", refusal.Code)
			}
			if errors.As(err, &refusal) && refusal.Code == "review_held" {
				reason := preparationReason(err)
				if reason == "source_obligations_pending" || reason == "repository_changed" {
					return e.finishPreparation(a, "held", reason)
				}
			}
			if errors.As(err, &refusal) && (refusal.Code == "review_conflict" || refusal.Code == "validation_failed") {
				return e.finishPreparation(a, "held", "admission_changed")
			}
			return persistenceFailure()
		}
		a = admitted
		var progressMu sync.Mutex
		recordTrigger := func(progressCtx context.Context, externalID string) error {
			progressMu.Lock()
			defer progressMu.Unlock()
			if a.State == "active" && a.ExternalID == externalID && externalID != "" {
				return nil
			}
			if a.State != "posting" {
				return conflict()
			}
			if progressCtx.Err() != nil {
				return progressCtx.Err()
			}
			next, err := e.persistAdvance(a, "active", "trigger_recorded", externalID)
			if err == nil {
				a = next
			}
			return err
		}
		dispatchCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
		result, err := driver.Dispatch(dispatchCtx, o, a, recordTrigger)
		cancel()
		progressMu.Lock()
		defer progressMu.Unlock()
		if err != nil {
			result = Result{State: "uncertain", Reason: "dispatch_interrupted", ExternalID: result.ExternalID}
		}
		if result.Reason == "" {
			result.Reason = "adapter_result"
		}
		if !identifier.MatchString(result.Reason) || result.ExternalID != "" && !identifier.MatchString(result.ExternalID) || a.ExternalID != "" && result.ExternalID != "" && a.ExternalID != result.ExternalID {
			result = Result{State: "uncertain", Reason: "adapter_result_invalid", ExternalID: a.ExternalID}
		}
		// Hosted posting must retain its returned trigger before completion. A
		// driver cannot erase a possible post with an invalid/empty result.
		if a.State == "posting" && result.ExternalID != "" {
			next, advanceErr := e.persistAdvance(a, "active", "trigger_recorded", result.ExternalID)
			if advanceErr != nil {
				return advanceErr
			}
			a = next
		}
		if !allowedTransition(a.State, result.State) {
			result = Result{State: "uncertain", Reason: "adapter_result_incomplete"}
		}
		_, err = e.persistAdvance(a, result.State, result.Reason, result.ExternalID)
		return err
	}
	e.finishPendingBatch(worker, receipt, ctx.Err() == nil && !claimed, overloaded)
	return nil
}

func (e *Engine) configurationRevision(ctx context.Context, project string, revision int64) (Configuration, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var c Configuration
	var body string
	err := e.store.DB().QueryRowContext(ctx, `SELECT body_json FROM review_execution_config WHERE project_id=? AND revision=?`, project, revision).Scan(&body)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal([]byte(body), &c); err != nil {
		return c, err
	}
	return c, nil
}

func (e *Engine) finishPreparation(a Attempt, state, reason string) error {
	_, err := e.persistAdvance(a, state, reason, "")
	return err
}

func persistenceFailure() error {
	return core.Fail("review_persistence_failed", "Review execution stopped because an attempt outcome could not be recorded; inspect retained evidence before restarting.", 503)
}

// Retry only the same guarded local journal transition, never provider work.
// Reconcile an ambiguous successful commit before considering another write.
// A finite failure stops the supervisor visibly with reservations retained.
func (e *Engine) persistAdvance(a Attempt, state, reason, externalID string, refusal ...*SourceRefusal) (Attempt, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var facts *SourceRefusal
	if len(refusal) != 0 {
		facts = refusal[0]
	}
	for attempt := range 3 {
		next, err := e.advanceWithSourceRefusal(ctx, a.ProjectID, a.ID, a.Revision, state, reason, externalID, facts)
		if err == nil {
			return next, nil
		}
		tx, readErr := e.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if readErr == nil {
			current, lookupErr := readAttempt(ctx, tx, a.ProjectID, a.ID)
			var recordedReason, recordedFacts string
			if lookupErr == nil {
				lookupErr = tx.QueryRowContext(ctx, `SELECT reason,source_refusal_json FROM review_execution_transitions WHERE attempt_id=? AND revision=?`, a.ID, current.Revision).Scan(&recordedReason, &recordedFacts)
			}
			_ = tx.Rollback()
			wantID := externalID
			if wantID == "" {
				wantID = a.ExternalID
			}
			if lookupErr == nil && current.Revision == a.Revision+1 && current.State == state && current.ExternalID == wantID && recordedReason == reason && recordedFacts == sourceRefusalJSON(facts) {
				e.notifyOperation(a.OperationID)
				return current, nil
			}
		}
		var failure *core.Error
		if ctx.Err() != nil || !errors.As(err, &failure) || failure.Code != "overloaded" || attempt == 2 {
			return Attempt{}, persistenceFailure()
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Attempt{}, persistenceFailure()
		case <-timer.C:
		}
	}
	return Attempt{}, persistenceFailure()
}
func persistenceFailureAt(stage string, cause error, operationID, attemptID string) error {
	failure := persistenceFailure().(*core.Error)
	details := map[string]string{"stage": stage, "cause": "other"}
	var normalized *core.Error
	if errors.As(core.NormalizeStorageError(cause), &normalized) {
		switch normalized.Code {
		case "overloaded", "storage_unavailable", "review_conflict", "validation_failed", "not_found", "review_held", "review_projection_missing":
			details["cause"] = normalized.Code
		}
	}
	if hostedObservationID(operationID, "review_operation_") {
		details["operation_id"] = operationID
	}
	if hostedObservationID(attemptID, "review_attempt_") {
		details["attempt_id"] = attemptID
	}
	failure.Details = details
	return failure
}
