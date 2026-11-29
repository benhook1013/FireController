package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

const cliPauseNoStartReason = "pull_scheduling_paused_before_cli_start"
const cliPauseNoStartEvent = "review.cli_pause_before_start"

type cliPauseNoStart struct {
	engine        *Engine
	attempt       Attempt
	operation     Operation
	pauseRevision int64
	consumed      atomic.Bool
}

type cliPauseNoStartRecord struct {
	OperationID   string `json:"operation_id"`
	PauseRevision int64  `json:"pause_revision"`
}

func (r Result) HasCLIStartRefusal() bool { return r.cliPause != nil }

// VerifyCLIAction is the owned runtime's final local guard before starting a
// review. A normal scoped pause may prove that this runner never started it.
func (e *Engine) VerifyCLIAction(ctx context.Context, project, id string, rev int64, predecessors ...SourcePlan) (Result, error) {
	if ctx == nil || e == nil || e.store == nil || !identifier.MatchString(project) || !identifier.MatchString(id) || rev != 2 {
		return Result{}, invalid()
	}
	var result Result
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		err := e.verifyAction(ctx, tx, project, id, rev, predecessors)
		var refusal *core.Error
		if !errors.As(err, &refusal) || refusal.Code != "pull_scheduling_paused" {
			return err
		}
		a, o, err := readCLIPauseNoStart(ctx, tx, project, id)
		if err != nil {
			return err
		}
		pause, err := readPullScheduling(ctx, tx, project, o.PullNumber)
		if err != nil {
			return err
		}
		if !pause.Paused || pause.Revision < 1 {
			return conflict()
		}
		result.cliPause = &cliPauseNoStart{engine: e, attempt: a, operation: o, pauseRevision: pause.Revision}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

func readCLIPauseNoStart(ctx context.Context, tx *sql.Tx, project, id string) (Attempt, Operation, error) {
	a, err := readAttempt(ctx, tx, project, id)
	if err != nil {
		return Attempt{}, Operation{}, err
	}
	o, err := readOperation(ctx, tx, project, a.OperationID)
	if err != nil {
		return Attempt{}, Operation{}, err
	}
	if a.State != "active" || a.Revision != 2 || a.Intent != "" || a.ExternalID != "" || a.Anchor == nil || !validEvidenceAnchor(*a.Anchor) ||
		o.Channel != "cli" || o.State != "active" || o.AttemptID != a.ID || o.PullNumber != a.Anchor.PullNumber || o.HeadSHA != a.Anchor.CandidateSHA {
		return Attempt{}, Operation{}, conflict()
	}
	record, err := readCLIAllowanceRecord(ctx, tx, o, a)
	if err != nil {
		return Attempt{}, Operation{}, err
	}
	if record.Observation.Remaining <= 0 || record.Observation.Anchor != *a.Anchor {
		return Attempt{}, Operation{}, conflict()
	}
	var owned bool
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM review_execution_reservations WHERE attempt_id=?)=1
		AND EXISTS(SELECT 1 FROM review_execution_reservations WHERE attempt_id=? AND provider=? AND account=? AND repository_id=? AND pull_number=? AND action_class='cli')
		AND (SELECT count(*) FROM review_execution_transitions WHERE attempt_id=?)=2
		AND EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision=1 AND state='preparing' AND reason='preparing' AND external_id='')
		AND EXISTS(SELECT 1 FROM review_execution_transitions WHERE attempt_id=? AND revision=2 AND state='active' AND reason='admitted' AND external_id='')
		AND NOT EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=?)`,
		a.ID, a.ID, a.Provider, a.Account, a.Anchor.RepositoryID, o.PullNumber, a.ID, a.ID, a.ID, a.ID).Scan(&owned)
	if err != nil {
		return Attempt{}, Operation{}, err
	}
	if !owned {
		return Attempt{}, Operation{}, conflict()
	}
	return a, o, nil
}

func sameCLIPauseAttempt(a, b Attempt) bool {
	if a.Anchor == nil || b.Anchor == nil || *a.Anchor != *b.Anchor {
		return false
	}
	a.Anchor, b.Anchor = nil, nil
	return a == b
}

func (e *Engine) settleCLIPauseNoStart(ctx context.Context, original Operation, admitted Attempt, w *cliPauseNoStart) error {
	if w.engine != e || !sameCLIPauseAttempt(admitted, w.attempt) || !w.consumed.CompareAndSwap(false, true) {
		return conflict()
	}
	var receipt int64
	err := settleOwnedCLIWithinWindows(ctx, func(local context.Context) error {
		if receipt != 0 {
			committed, err := e.probeCLIPauseSettlement(local, w, 0)
			if err != nil || committed {
				return err
			}
			receipt = 0
		}
		return e.store.BackgroundWrite(local, func(ctx context.Context, tx *sql.Tx) error {
			a, o, err := readCLIPauseNoStart(ctx, tx, admitted.ProjectID, admitted.ID)
			if err != nil {
				return err
			}
			claim := o
			claim.State = "preparing"
			if !sameCLIPauseAttempt(a, w.attempt) || !sameCLIClaim(original, claim, a, original.Revision+2) ||
				!sameCLIClaim(w.operation, claim, a, w.operation.Revision) || !sameCLIWait(original.Wait, o.Wait) || !sameCLIWait(w.operation.Wait, o.Wait) {
				return conflict()
			}
			if err = core.AppendEvent(ctx, tx, core.Scope{ProjectID: o.ProjectID, PrincipalID: o.ActorID, WorkerID: o.WorkerID},
				cliPauseNoStartEvent, a.ID, a.Revision+1, cliPauseNoStartRecord{OperationID: o.ID, PauseRevision: w.pauseRevision}); err != nil {
				return err
			}
			var sequence int64
			if err := tx.QueryRowContext(ctx, "SELECT last_insert_rowid()").Scan(&sequence); err != nil {
				return err
			}
			if sequence <= 0 {
				return conflict()
			}
			if _, err := e.advanceAttemptWithCLIPause(ctx, tx, o, a, "failed", cliPauseNoStartReason, "", true); err != nil {
				return err
			}
			receipt = sequence
			return nil
		})
	})
	if err != nil && receipt != 0 {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if committed, _ := e.readCLIPauseSettlement(readCtx, w, receipt); committed {
			err = nil
		}
	}
	if err == nil {
		e.notifyOperation(admitted.OperationID)
	}
	return err
}

// Acknowledgement is read-only and belongs to the one-use live witness.
// A live successor cannot substitute for proof of the original settlement.
func (e *Engine) readCLIPauseSettlement(ctx context.Context, w *cliPauseNoStart, sequence int64) (bool, error) {
	if sequence <= 0 {
		return false, conflict()
	}
	return e.probeCLIPauseSettlement(ctx, w, sequence)
}

// A retry discovers the exact attempt-local event, because an uncommitted
// sequence can be reused. A supplied receipt is verified by its own sequence.
func (e *Engine) probeCLIPauseSettlement(ctx context.Context, w *cliPauseNoStart, sequence int64) (bool, error) {
	tx, err := e.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	o := w.operation
	record := cliPauseNoStartRecord{OperationID: o.ID, PauseRevision: w.pauseRevision}
	committed, err := scanCLISettlementEvent(ctx, tx, o.ProjectID, w.attempt.ID, cliPauseNoStartEvent, o.ActorID, w.attempt.Revision+1, record, sequence)
	if err != nil || !committed {
		return false, err
	}
	a, err := readAttempt(ctx, tx, o.ProjectID, w.attempt.ID)
	if err != nil {
		return false, err
	}
	expected := w.attempt
	expected.State, expected.Revision = "failed", expected.Revision+1
	if !sameCLIPauseAttempt(a, expected) {
		return false, conflict()
	}
	o.AttemptID = ""
	_, proved, err := historicalCLIPauseBeforeStart(ctx, tx, o, a)
	if err != nil {
		return false, err
	}
	if !proved {
		return false, conflict()
	}
	return true, nil
}

func validateCLIPauseNoStartRecord(ctx context.Context, q EvidenceQuery, o Operation, a Attempt) error {
	var body sql.NullString
	var actor, revision, eventType, sequence any
	var count int64
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(payload_json)='text' AND length(CAST(payload_json AS BLOB))<=4096 THEN payload_json END,
		actor_id,revision,event_type,sequence,count(*) OVER() FROM events WHERE project_id=? AND resource_id=? AND
		(event_type=? OR (typeof(event_type)='blob' AND CAST(event_type AS TEXT)=?))`, o.ProjectID, a.ID, cliPauseNoStartEvent, cliPauseNoStartEvent).Scan(&body, &actor, &revision, &eventType, &sequence, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return waitUnavailable()
	}
	if err != nil {
		return err
	}
	var proof cliPauseNoStartRecord
	if count != 1 || actor != o.ActorID || revision != a.Revision || eventType != cliPauseNoStartEvent || !body.Valid ||
		json.Unmarshal([]byte(body.String), &proof) != nil || encoded(proof) != body.String ||
		proof.OperationID != o.ID || proof.PauseRevision < 1 {
		return waitUnavailable()
	}
	witness, ok := sequence.(int64)
	if !ok || witness < 1 {
		return waitUnavailable()
	}
	pull := strconv.FormatInt(o.PullNumber, 10)
	pauseRev := strconv.FormatInt(proof.PauseRevision, 10)
	var kind, resource, pauseRevision, pauseActor, pauseSequence any
	var pauseBody sql.NullString
	var pauseCount int64
	err = q.QueryRowContext(ctx, `SELECT event_type,resource_id,revision,actor_id,sequence,
		CASE WHEN typeof(payload_json)='text' AND length(CAST(payload_json AS BLOB))<=4096 THEN payload_json END,count(*) OVER()
		FROM events WHERE project_id=?
		AND event_type IN ('review.pull_scheduling_updated',CAST('review.pull_scheduling_updated' AS BLOB))
		AND resource_id IN (?,CAST(? AS BLOB))
		AND (revision=? OR (typeof(revision)='blob' AND CAST(revision AS TEXT)=?))`,
		o.ProjectID, pull, pull, proof.PauseRevision, pauseRev).Scan(&kind, &resource, &pauseRevision, &pauseActor, &pauseSequence, &pauseBody, &pauseCount)
	if errors.Is(err, sql.ErrNoRows) {
		return waitUnavailable()
	}
	if err != nil {
		return err
	}
	at, seqOK := pauseSequence.(int64)
	pa, actorOK := pauseActor.(string)
	if pauseCount != 1 || kind != "review.pull_scheduling_updated" || resource != pull ||
		pauseRevision != proof.PauseRevision || !seqOK || at < 1 || at >= witness ||
		!actorOK || !identifier.MatchString(pa) || !validPullSchedulingPayload(pauseBody, o.PullNumber, true) {
		return waitUnavailable()
	}
	return nil
}

func historicalCLIPauseBeforeStart(ctx context.Context, q EvidenceQuery, o Operation, a Attempt) (Operation, bool, error) {
	if o.Channel != "cli" || a.ProjectID != o.ProjectID || a.OperationID != o.ID || a.ID == o.AttemptID ||
		a.State != "failed" || a.Revision != 3 || a.Anchor == nil || !validEvidenceAnchor(*a.Anchor) ||
		a.Anchor.PullNumber != o.PullNumber || a.Anchor.CandidateSHA != o.HeadSHA || a.Intent != "" || a.ExternalID != "" {
		return Operation{}, false, waitUnavailable()
	}
	if err := validateCLIPauseNoStartRecord(ctx, q, o, a); err != nil {
		return Operation{}, false, err
	}
	var occupied bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_execution_reservations WHERE attempt_id=?)
		OR EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=?)`, a.ID, a.ID).Scan(&occupied); err != nil {
		return Operation{}, false, err
	}
	if occupied {
		return Operation{}, false, waitUnavailable()
	}
	rows, err := q.QueryContext(ctx, `SELECT revision,state,reason,external_id,created_at FROM review_execution_transitions WHERE attempt_id=? ORDER BY revision LIMIT 4`, a.ID)
	if err != nil {
		return Operation{}, false, err
	}
	defer rows.Close()
	states := [...]string{"preparing", "active", "failed"}
	reasons := [...]string{"preparing", "admitted", cliPauseNoStartReason}
	var seen int
	var previous time.Time
	for rows.Next() {
		var revision, state, reason, external, stamp any
		if err := rows.Scan(&revision, &state, &reason, &external, &stamp); err != nil {
			return Operation{}, false, err
		}
		text, ok := stamp.(string)
		at, valid := attemptRecordedTime(text)
		if seen >= len(states) || revision != int64(seen+1) || state != states[seen] || reason != reasons[seen] ||
			external != "" || !ok || !valid || at.Before(previous) {
			return Operation{}, false, waitUnavailable()
		}
		seen++
		previous = at
	}
	if err := rows.Err(); err != nil {
		return Operation{}, false, err
	}
	if err := rows.Close(); err != nil {
		return Operation{}, false, err
	}
	if seen != len(states) {
		return Operation{}, false, waitUnavailable()
	}
	o.AttemptID, o.State, o.Reason, o.Wait = a.ID, "failed", cliPauseNoStartReason, nil
	allowance, err := readCLIAllowanceRecord(ctx, q, o, a)
	if errors.Is(err, errAllowanceObservationAbsent) || storedAllowanceUnavailable(err) {
		return Operation{}, false, waitUnavailable()
	}
	if err != nil {
		return Operation{}, false, err
	}
	if allowance.Observation.Remaining <= 0 || allowance.Observation.Anchor != *a.Anchor {
		return Operation{}, false, waitUnavailable()
	}
	return o, true, nil
}
