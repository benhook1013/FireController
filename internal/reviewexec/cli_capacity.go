package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

const cliCapacityObservationCandidates = 8

// CLICapacityBusyReason returns an unused CLI preparation to its queue when the
// account's parallel limit or observed allowance is already spoken for.
const CLICapacityBusyReason = "cli_capacity_busy"

// historicalCLICapacityBusyOperation restores local ownership for an unused,
// detached preparation. It does not grant a permit or establish a fallback
// for the currently attached attempt.
func historicalCLICapacityBusyOperation(ctx context.Context, q EvidenceQuery, o Operation, a Attempt) (Operation, bool, error) {
	var reason string
	if err := q.QueryRowContext(ctx, `SELECT reason FROM review_execution_transitions WHERE attempt_id=? AND revision=?`, a.ID, a.Revision).Scan(&reason); err != nil {
		return Operation{}, false, err
	}
	if reason != CLICapacityBusyReason {
		return Operation{}, false, nil
	}
	if o.Channel != "cli" || a.OperationID != o.ID || a.ProjectID != o.ProjectID || a.ID == o.AttemptID || a.State != "held" || a.Revision != 2 || a.Anchor != nil || a.Intent != "" || a.ExternalID != "" {
		return Operation{}, false, waitUnavailable()
	}
	var startedAt, heldAt string
	var occupied bool
	err := q.QueryRowContext(ctx, `SELECT first.created_at,last.created_at,
		EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=first.attempt_id AND revision NOT IN (1,2))
		OR EXISTS(SELECT 1 FROM review_execution_reservations WHERE attempt_id=first.attempt_id)
		OR EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=first.attempt_id)
		FROM review_execution_transitions first
		JOIN review_execution_transitions last ON last.attempt_id=first.attempt_id AND last.revision=2
		WHERE first.attempt_id=? AND first.revision=1 AND first.state='preparing' AND first.reason='preparing'
		AND last.state='held' AND last.reason=? AND first.external_id='' AND last.external_id=''`, a.ID, CLICapacityBusyReason).Scan(&startedAt, &heldAt, &occupied)
	if err != nil {
		return Operation{}, false, waitDependencyError(err)
	}
	started, startOK := attemptRecordedTime(startedAt)
	held, holdOK := attemptRecordedTime(heldAt)
	if occupied || !startOK || !holdOK || held.Before(started) {
		return Operation{}, false, waitUnavailable()
	}
	o.AttemptID, o.State, o.Reason, o.Wait = a.ID, "held", CLICapacityBusyReason, nil
	return o, true, nil
}

// WithCLIParallelLimit sets how many CLI review processes one provider account
// may run at once. The observed provider allowance can lower it further.
func WithCLIParallelLimit(limit int) EngineOption {
	return func(e *Engine) {
		if limit >= 1 && limit <= 16 {
			e.cliParallelLimit = int64(limit)
		}
	}
}

func (e *Engine) cliLimit() int64 {
	if e.cliParallelLimit < 1 {
		return 1
	}
	return e.cliParallelLimit
}

// cliAccountFree returns how many more CLI runs the account may start. It is
// read in the caller's transaction; a write transaction makes it atomic.
func (e *Engine) cliAccountFree(ctx context.Context, q EvidenceQuery, provider, account string) (int64, error) {
	var live, preparing int64
	if err := q.QueryRowContext(ctx, `SELECT count(*),COALESCE(SUM(a.state='preparing'),0) FROM review_execution_reservations r JOIN review_execution_attempts a ON a.id=r.attempt_id WHERE r.provider=? AND r.account=? AND r.action_class='cli' AND r.execution_ended_at=''`, provider, account).Scan(&live, &preparing); err != nil {
		return 0, err
	}
	free := e.cliLimit() - live
	if free <= 0 {
		return 0, nil
	}
	allowance, at, err := latestCLICapacityAllowance(ctx, q, provider, account)
	if err != nil {
		return 0, err
	}
	if at.IsZero() {
		// A missing optional forecast does not authorize a run. The fresh,
		// attempt-bound admission check still owns the allowance proof.
		return free, nil
	}
	admitted, err := cliAdmittedSince(ctx, q, provider, account, "", at)
	if err != nil {
		return 0, err
	}
	quota := allowance - admitted - preparing
	// A stale forecast may admit one new preparation, not a review run.
	// The normal account cooldown and final attempt-bound allowance
	// still apply. StartAttempt's writer serializes the reservation, so
	// any already preparing peer owns this single observation opportunity.
	now := e.sampleExecutionTime()
	stale := at.Before(now) && !freshAllowanceObservation(at.Format(time.RFC3339Nano), now)
	if quota < 1 && preparing == 0 && (live == 0 || stale) {
		quota = 1
	}
	return min(free, quota), nil
}

// The newest candidate is not necessarily valid or still bound to the
// account. Validate a bounded set with the authoritative allowance reader,
// skipping damaged records rather than laundering them into account state.
func latestCLICapacityAllowance(ctx context.Context, q EvidenceQuery, provider, account string) (int64, time.Time, error) {
	rows, err := q.QueryContext(ctx, `WITH candidates AS (
		SELECT a.project_id, a.id, CASE WHEN json_valid(p.body_json) AND length(CAST(p.body_json AS BLOB))<=8192
			THEN json_extract(p.body_json,'$.observation.observed_at') END AS observed
		FROM review_cli_preflight p JOIN review_execution_attempts a ON a.id=p.attempt_id
		WHERE a.provider=? AND a.account=?
		-- An unused preparation detached by a pause keeps its historical
		-- observation, but must not replace a live account forecast.
		AND NOT (a.state='held' AND a.revision=2 AND a.anchor_json='null' AND a.intent='' AND a.external_id=''
		    AND EXISTS(SELECT 1 FROM review_operations o WHERE o.id=a.operation_id AND o.project_id=a.project_id
		        AND o.channel='cli' AND o.attempt_id<>a.id)
		    AND EXISTS(SELECT 1 FROM review_execution_transitions t WHERE t.attempt_id=a.id AND t.revision=a.revision
		        AND t.state='held' AND t.reason='pull_scheduling_paused' AND t.external_id='')
		    AND NOT EXISTS(SELECT 1 FROM review_execution_reservations r WHERE r.attempt_id=a.id)
		    AND NOT EXISTS(SELECT 1 FROM review_execution_evidence v WHERE v.attempt_id=a.id))
	)
	SELECT project_id,id FROM candidates WHERE typeof(observed)='text' AND julianday(observed) IS NOT NULL AND substr(observed,-1)='Z'
	-- Dropping the canonical UTC suffix puts whole seconds before their
	-- fractional forms, retaining all digits before applying the limit.
	ORDER BY rtrim(observed,'Z') COLLATE BINARY DESC, id LIMIT ?`, provider, account, cliCapacityObservationCandidates)
	if err != nil {
		return 0, time.Time{}, err
	}
	type candidate struct{ project, id string }
	ids := make([]candidate, 0, cliCapacityObservationCandidates)
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.project, &c.id); err != nil {
			rows.Close()
			return 0, time.Time{}, err
		}
		ids = append(ids, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, time.Time{}, err
	}
	var remaining int64
	var observed time.Time
	for _, c := range ids {
		a, err := readAttempt(ctx, q, c.project, c.id)
		if err != nil {
			if storedAllowanceUnavailable(allowanceDependencyError(err)) || isStoredUnavailable(err, storedReviewAdmission) {
				continue
			}
			return 0, time.Time{}, err
		}
		o, err := readOperationIdentity(ctx, q, a.ProjectID, a.OperationID)
		if err != nil {
			if storedAllowanceUnavailable(allowanceDependencyError(err)) || isRetainedOperationDecodeError(err) {
				continue
			}
			return 0, time.Time{}, err
		}
		record, err := readCLIAllowanceRecord(ctx, q, o, a)
		if err != nil {
			if storedAllowanceUnavailable(err) || isWaitUnavailable(err) || errors.Is(err, errAllowanceObservationAbsent) {
				continue
			}
			return 0, time.Time{}, err
		}
		at, valid := attemptRecordedTime(record.Observation.ObservedAt)
		if valid && at.After(observed) {
			observed, remaining = at, record.Observation.Remaining
		}
	}
	return remaining, observed, nil
}

func cliAdmittedSince(ctx context.Context, q EvidenceQuery, provider, account, except string, at time.Time) (int64, error) {
	var count int64
	// An earlier admission may still be running at the observation. Keep
	// accounting for it across process exit and settlement unless journal
	// evidence places completion strictly before the observation.
	// Stored local times are canonical UTC RFC3339Nano. Drop the terminal Z
	// so exact whole seconds sort before their fractional forms, preserving
	// all nine digits without changing persisted or wire timestamps.
	cutoff := at.UTC().Format("2006-01-02T15:04:05.999999999")
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM review_execution_transitions t
		JOIN review_execution_attempts a ON a.id=t.attempt_id JOIN review_operations o ON o.id=a.operation_id
		WHERE t.reason='admitted' AND o.channel='cli' AND a.provider=? AND a.account=? AND a.id<>?
		AND julianday(t.created_at) IS NOT NULL
		AND (rtrim(t.created_at,'Z')>=? OR (
			NOT EXISTS (SELECT 1 FROM review_execution_reservations r
				WHERE r.attempt_id=a.id AND r.action_class='cli'
				AND julianday(r.execution_ended_at) IS NOT NULL
					AND rtrim(r.execution_ended_at,'Z')>=rtrim(t.created_at,'Z') AND rtrim(r.execution_ended_at,'Z')<?)
			AND NOT EXISTS (SELECT 1 FROM review_execution_transitions completed
				WHERE completed.attempt_id=a.id AND completed.revision=a.revision AND completed.revision>t.revision
				AND completed.state=a.state AND completed.state IN ('completed','failed','cancelled','rate_limited')
				AND julianday(completed.created_at) IS NOT NULL
					AND rtrim(completed.created_at,'Z')>=rtrim(t.created_at,'Z') AND rtrim(completed.created_at,'Z')<?)
		))`, provider, account, except, cutoff, cutoff, cutoff).Scan(&count)
	return count, err
}

// requireCLIAdmissionCapacity is the atomic final check before a CLI attempt
// becomes active: the parallel limit and the attempt's own allowance
// observation must both leave room after every other admitted run.
func (e *Engine) requireCLIAdmissionCapacity(ctx context.Context, tx *sql.Tx, o Operation, a Attempt) error {
	busy := core.Fail(CLICapacityBusyReason, "Other CLI reviews already use this account's parallel limit or allowance; the request stays queued.", 409)
	var active int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM review_execution_reservations r JOIN review_execution_attempts a ON a.id=r.attempt_id WHERE r.provider=? AND r.account=? AND r.action_class='cli' AND r.execution_ended_at='' AND a.state<>'preparing' AND a.id<>?`, a.Provider, a.Account, a.ID).Scan(&active); err != nil {
		return err
	}
	if active >= e.cliLimit() {
		return busy
	}
	record, err := readCLIAllowanceRecord(ctx, tx, o, a)
	if errors.Is(err, errAllowanceObservationAbsent) {
		// Only the parallel limit applies without an observation; the trusted
		// CLI driver always records one during preparation.
		return nil
	}
	if err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, record.Observation.ObservedAt)
	if err != nil {
		return allowanceUnavailable()
	}
	admitted, err := cliAdmittedSince(ctx, tx, a.Provider, a.Account, a.ID, at)
	if err != nil {
		return err
	}
	if admitted >= record.Observation.Remaining {
		return busy
	}
	return nil
}
