package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

const (
	transientCLISourceHold = "preparation_source_resolution_provider_transient"
	legacyCLISourceHold    = "preparation_source_resolution_provider_unavailable"
	transientSourceDelay   = 30 * time.Second
)

func transientCLISourceReason(reason string) bool {
	return reason == transientCLISourceHold || reason == legacyCLISourceHold
}

// A proven unused transient CLI preparation or supervisor-stopped preparation
// can be reconsidered once, under the original
// selection. The retained front nominates work. The driver must still read
// fresh source and pass normal admission and dispatch guards.
func (e *Engine) automaticUnusedPreparationRetry(ctx context.Context, tx *sql.Tx, project string, c Configuration, channel string) (*Operation, error) {
	queue, err := json.Marshal(c.Queue)
	if err != nil {
		return nil, err
	}
	now := e.sampleExecutionTime()
	// Operation acceptance events supply durable ordering, including for cancelled requests.
	// Keep the timestamp fence only for legacy competing rows with no acceptance event.
	rows, err := tx.QueryContext(ctx, `
		SELECT o.id,s.id,a.pull_basis_sha256 FROM json_each(?) q
		CROSS JOIN review_operations o ON o.project_id=? AND o.pull_number=q.value AND o.channel=?
		JOIN review_execution_attempts current ON current.id=o.attempt_id AND current.operation_id=o.id
		JOIN review_automatic_selections a ON a.project_id=o.project_id AND a.pull_number=o.pull_number
		LEFT JOIN review_intent_rebindings lineage ON lineage.project_id=o.project_id AND lineage.successor_operation_id=o.id
		JOIN review_selections s ON s.id=a.selection_id AND s.project_id=o.project_id AND s.operation_id=COALESCE(lineage.root_operation_id,o.id)
		WHERE ((o.channel='cli' AND o.state='held' AND o.reason IN (?,?)) OR (o.state='cancelled' AND o.reason='supervisor_stopping'))
		AND current.state=o.state AND current.revision=2 AND current.anchor_json='null'
		AND current.intent='' AND current.external_id=''
		AND NOT EXISTS(SELECT 1 FROM review_cli_preflight p WHERE p.attempt_id=current.id)
        AND NOT EXISTS(SELECT 1 FROM review_hosted_preflight p WHERE p.attempt_id=current.id)
        AND NOT EXISTS(SELECT 1 FROM review_hosted_allowance_queries p WHERE p.attempt_id=current.id)
        AND NOT EXISTS(SELECT 1 FROM review_hosted_observations p WHERE p.attempt_id=current.id)
		AND julianday(o.updated_at)<=julianday(?)
		AND NOT EXISTS(SELECT 1 FROM review_operations newer WHERE newer.project_id=o.project_id
			AND newer.pull_number=o.pull_number AND newer.channel=o.channel AND newer.id<>o.id
			AND (
				EXISTS(SELECT 1 FROM events accepted WHERE accepted.project_id=newer.project_id
					AND accepted.resource_id=newer.id AND accepted.event_type='review.requested' AND accepted.revision=1
					AND accepted.sequence>COALESCE((SELECT min(original.sequence) FROM events original
						WHERE original.project_id=o.project_id AND original.resource_id=o.id
						AND original.event_type='review.requested' AND original.revision=1),0))
				OR (julianday(newer.created_at)>=julianday(o.created_at)
					AND NOT EXISTS(SELECT 1 FROM events accepted WHERE accepted.project_id=newer.project_id
						AND accepted.resource_id=newer.id AND accepted.event_type='review.requested' AND accepted.revision=1))
			))
		AND NOT EXISTS(SELECT 1 FROM review_execution_attempts old
			JOIN review_execution_transitions t ON t.attempt_id=old.id AND t.revision=2
			WHERE (old.operation_id=s.operation_id OR old.operation_id IN (
				SELECT member.successor_operation_id FROM review_intent_rebindings member
				WHERE member.root_operation_id=s.operation_id AND member.project_id=o.project_id))
			AND old.id<>o.attempt_id AND t.reason IN (?,?,'supervisor_stopping'))
		ORDER BY q.key`, string(queue), project, channel, transientCLISourceHold, legacyCLISourceHold,
		now.Add(-transientSourceDelay).UTC().Format(time.RFC3339Nano), transientCLISourceHold, legacyCLISourceHold)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type candidate struct{ operation, selection, basis string }
	var candidates []candidate
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.operation, &item.selection, &item.basis); err != nil {
			return nil, err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil || len(candidates) == 0 {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	frame, found, err := readFrontFrame(ctx, tx, project, channel)
	if err != nil || !found || frame.configuration != *c.ExpectedRevision+1 {
		return nil, err
	}
	plans := frame.plans()
	for _, candidate := range candidates {
		o, err := readOperationBase(ctx, tx, project, candidate.operation)
		if err != nil {
			return nil, err
		}
		heldAt, valid := attemptRecordedTime(o.UpdatedAt)
		if !valid || now.Before(heldAt.Add(transientSourceDelay)) || unusedPreparationWaitActive(o.Wait, now) || o.Revision == math.MaxInt64 {
			continue
		}
		var selected *SourcePlan
		for i := range plans {
			if plans[i].Pull.Number == o.PullNumber && plans[i].Pull.HeadSHA == o.HeadSHA {
				selected = &plans[i]
				break
			}
		}
		if selected == nil || selected.SourceReason != "" {
			continue
		}
		if o.Reason == legacyCLISourceHold {
			// Older clients retained a generic provider error. Require
			// affirmative evidence of a successful read of the same source.
			ok, err := legacyCLISourceRecovered(ctx, tx, o, frame, *selected, heldAt)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		basis, err := automaticPullBasisChannel(ctx, tx, project, o.PullNumber, o.Channel)
		if err != nil {
			return nil, err
		}
		if basis != candidate.basis {
			continue // Normal selection handles a new comparison or changed controls.
		}
		current, err := e.currentExecutionContext(ctx, tx, o)
		if err != nil {
			var refusal *core.Error
			if errors.As(err, &refusal) && refusal.Status >= 400 && refusal.Status < 500 {
				continue
			}
			return nil, err
		}
		if current.RepositoryID != frame.repository {
			continue
		}
		run, err := readRun(ctx, tx, project, candidate.selection)
		if err != nil {
			return nil, err
		}
		front, _, err := e.runFront(ctx, tx, run, frame.repository, plans)
		if err != nil {
			return nil, err
		}
		if front != o.PullNumber {
			continue
		}
		a, err := readAttempt(ctx, tx, project, o.AttemptID)
		if err != nil {
			return nil, err
		}
		detached := o
		detached.AttemptID = ""
		old, unused, err := historicalUnusedPreparationOperation(ctx, tx, detached, a)
		if err != nil {
			return nil, err
		}
		if !unused || old.Reason != o.Reason {
			continue
		}
		return &o, nil
	}
	return nil, nil
}

// A detached source retry is retained even after its deadline, including on
// later terminal attempts. Only that historical field may be ignored here.
func unusedPreparationWaitActive(wait *OperationWait, now time.Time) bool {
	if wait == nil {
		return false
	}
	if wait.SourceRetry == nil || wait.QueueAheadPullNumber != 0 || wait.CLIAllowance != nil ||
		wait.BaselineAttemptID != "" || wait.RetryNotBefore != "" || wait.Paused {
		return true
	}
	due, ok := attemptRecordedTime(wait.SourceRetry.RetryNotBefore)
	return !ok || now.Before(due)
}

func legacyCLISourceRecovered(ctx context.Context, tx *sql.Tx, o Operation, f frontFrame, plan SourcePlan, heldAt time.Time) (bool, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM review_source_refreshes WHERE project_id=? AND repository_id=?
		AND pull_number=? AND head_sha=? AND configuration_revision=? AND capability_fingerprint=?
		AND state='completed' AND julianday(updated_at)>=julianday(?) ORDER BY julianday(updated_at) DESC LIMIT 1`,
		o.ProjectID, f.repository, o.PullNumber, o.HeadSHA, f.configuration, o.CapabilityFingerprint, o.UpdatedAt).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	refresh, err := readSourceRefreshMetadata(ctx, tx, o.ProjectID, id)
	if err != nil {
		return false, err
	}
	source := refresh.Observation
	observed, err := time.Parse(time.RFC3339Nano, source.ObservedAt)
	return err == nil && observed.After(heldAt) && source.BaseSHA == plan.Pull.BaseSHA &&
		source.BaseRef == plan.Pull.BaseRef && source.ParentPullNumber == plan.ParentPullNumber && source.ParentSHA == plan.ParentSHA, nil
}

func (e *Engine) requeueUnusedPreparation(ctx context.Context, tx *sql.Tx, o Operation) error {
	at, err := attemptRecordingStamp(ctx, tx, o, nil, e.sampleExecutionTime())
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE review_operations SET state='queued',reason='',attempt_id='',revision=revision+1,updated_at=? WHERE id=?`, at, o.ID); err != nil {
		return err
	}
	action := "retry_transient_source"
	if o.Reason == "supervisor_stopping" {
		action = "retry_stopped_preparation"
	}
	scope := core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}
	return core.AppendEvent(ctx, tx, scope, "review.operation_updated", o.ID, o.Revision+1,
		map[string]string{"action": action, "attempt_id": o.AttemptID})
}
