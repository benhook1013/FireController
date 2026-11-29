package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

const (
	preparedCLISettlementEvent        = "review.cli_prepared_admission_settlement"
	preparedCLIRefusalScheduling      = "scheduling"
	preparedCLIRefusalPolicy          = "policy"
	preparedCLIRefusalPublish         = "publish"
	recordedCLIPublishSettlementEvent = "review.cli_recorded_publish_settlement"
)

// Kept only by the live caller that observed the exact prepared refusal.
type preparedCLISettlement struct {
	operation Operation
	attempt   Attempt
	anchor    Anchor
	positive  *CLIAllowanceObservation
	refusal   error
	kind      string
	result    Attempt
	sequence  int64
}

func transientPreparedCLISettlement(err error) bool {
	var failure *core.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &failure) && failure.Code == "overloaded")
}

func (p *preparedCLISettlement) eventType() string {
	if p.kind == preparedCLIRefusalPublish {
		return recordedCLIPublishSettlementEvent
	}
	return preparedCLISettlementEvent
}

func (e *Engine) recordPreparedCLISettlement(ctx context.Context, tx *sql.Tx, p *preparedCLISettlement) (Attempt, error) {
	result, err := e.settleCLIAdmissionRefusal(ctx, tx, p.operation, p.attempt, p.anchor, p.refusal)
	if err != nil {
		return Attempt{}, err
	}
	o := p.operation
	scope := core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID}
	claim := unusedCLISettlementRecord{OperationID: o.ID, ClaimRevision: o.Revision}
	if err := core.AppendEvent(ctx, tx, scope, p.eventType(), p.attempt.ID, result.Revision, claim); err != nil {
		return Attempt{}, err
	}
	var sequence int64
	if err := tx.QueryRowContext(ctx, "SELECT last_insert_rowid()").Scan(&sequence); err != nil {
		return Attempt{}, err
	}
	if sequence <= 0 {
		return Attempt{}, conflict()
	}
	p.result, p.sequence = result, sequence
	return result, nil
}

func (e *Engine) retryPreparedCLISettlement(ctx context.Context, p *preparedCLISettlement) (Attempt, error) {
	var result Attempt
	err := retryRunSelectionLocal(ctx, func() error {
		if p.sequence != 0 {
			committed, err := e.readPreparedCLISettlement(ctx, p)
			if err != nil {
				return err
			}
			if committed {
				result = p.result
				return nil
			}
			p.sequence = 0
		}
		return e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			a, err := readAttempt(ctx, tx, p.operation.ProjectID, p.attempt.ID)
			if err != nil {
				return err
			}
			o, err := readOperation(ctx, tx, p.operation.ProjectID, p.operation.ID)
			if err != nil {
				return err
			}
			if a != p.attempt || !sameCLIClaim(p.operation, o, a, p.operation.Revision) || !sameCLIWait(p.operation.Wait, o.Wait) {
				return conflict()
			}
			if err := requireUnquarantinedSelectionLink(ctx, tx, o.ProjectID, o.ID); err != nil {
				return err
			}
			switch p.kind {
			case preparedCLIRefusalScheduling:
				var history *schedulingHistoryUnavailable
				var binding *operationSelectionBindingStateError
				err = e.requireAutomaticOperation(ctx, tx, o)
				if errors.As(err, &binding) {
					return p.refusal
				}
				if schedulingRefused(err) {
					return p.refusal
				}
				if err != nil && !errors.As(err, &history) {
					return err
				}
			case preparedCLIRefusalPolicy:
				_, _, err = boundPolicy(ctx, tx, o)
				if err != nil && !isStoredUnavailable(err, storedPolicyHistory) {
					return err
				}
			case preparedCLIRefusalPublish:
				if p.positive == nil || p.positive.Remaining <= 0 || p.positive.Anchor != p.anchor {
					return conflict()
				}
				record, err := readCLIAllowanceRecord(ctx, tx, o, a)
				if err != nil {
					return err
				}
				if record.Observation != *p.positive {
					return conflict()
				}
			default:
				return conflict()
			}
			// Even if history recovered, retire this exact unused preparation.
			// Its original queued request must pass fresh admission.
			result, err = e.recordPreparedCLISettlement(ctx, tx, p)
			return err
		})
	})
	if err != nil && p.sequence != 0 {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if committed, _ := e.readPreparedCLISettlement(readCtx, p); committed {
			return p.result, nil
		}
	}
	return result, err
}

// A confirmed missing attempt-local event permits only the original guarded write. Any
// unreadable or mismatched evidence fails closed and cannot authorize retry.
func (e *Engine) readPreparedCLISettlement(ctx context.Context, p *preparedCLISettlement) (bool, error) {
	tx, err := e.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	o, a := p.operation, p.attempt
	record := unusedCLISettlementRecord{OperationID: o.ID, ClaimRevision: o.Revision}
	committed, err := scanCLISettlementEvent(ctx, tx, o.ProjectID, a.ID, p.eventType(), o.ActorID, p.result.Revision, record, 0)
	if err != nil || !committed {
		return false, err
	}
	var exact bool
	held, err := readAttempt(ctx, tx, o.ProjectID, a.ID)
	if err != nil {
		return false, err
	}
	if held != p.result || held.State != "held" || held.Revision != a.Revision+1 {
		return false, conflict()
	}
	preflight, err := readCLIAllowanceRecord(ctx, tx, o, held)
	if err != nil {
		return false, err
	}
	if preflight.Observation.Remaining <= 0 || preflight.Observation.Anchor != p.anchor ||
		p.kind == preparedCLIRefusalPublish && (p.positive == nil || preflight.Observation != *p.positive) {
		return false, conflict()
	}
	err = tx.QueryRowContext(ctx, `SELECT
       (SELECT count(*) FROM review_execution_transitions WHERE attempt_id=?)=2
       AND EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision=1 AND state='preparing' AND reason='preparing' AND external_id='')
       AND EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision=2 AND state='held' AND reason='automatic_scheduling_unavailable' AND external_id='')
       AND NOT EXISTS(SELECT 1 FROM review_execution_reservations WHERE attempt_id=?)
       AND NOT EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=?)`, a.ID, a.ID, a.ID, a.ID, a.ID).Scan(&exact)
	if err != nil {
		return false, err
	}
	if !exact {
		return false, conflict()
	}
	return true, nil
}
