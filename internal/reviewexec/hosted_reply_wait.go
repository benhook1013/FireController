package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

// A Hosted allowance query that got no reply during preparation's bounded
// poll gets one delayed re-ask. Preparation is the only place a CodeRabbit
// reply is read and used: replies do not name the query they answer, so a
// reply seen after the hold cannot be used. The wait used one anyway, to file a replacement that
// posted another query, whose own reply arrived after its hold too. That
// looped one query per hold until the chain cap (FireController #155 and #136,
// 10 Dec 2026). The wait now reads only the pull request (head and state) and,
// when its delay ends, files one fresh request with normal preflight. If that
// re-ask is also held without a reply, nothing more is filed and the lane
// alerts as a stuck review.
const (
	HostedReplyWaitReason = "hosted_allowance_reply_pending"
	// hostedReplyWaitWindow bounds which holds are adopted at all.
	hostedReplyWaitWindow = 2 * time.Hour
	// hostedReplyFirstWait is the delay before the one re-ask (Ben, 8 Dec 2026).
	hostedReplyFirstWait = 10 * time.Minute
	// hostedReplyReasked marks an unanswered wait that filed its one re-ask.
	hostedReplyReasked   = "no_reply_reasked"
	hostedReplyWaitBatch = 16
)

// HostedReplyWait is the read projection of one waiting query. It grants nothing.
type HostedReplyWait struct {
	OperationID            string `json:"operation_id"`
	AttemptID              string `json:"attempt_id"`
	State                  string `json:"state"`
	Checks                 int64  `json:"checks"`
	NextCheckAt            string `json:"next_check_at,omitempty"`
	DeadlineAt             string `json:"deadline_at"`
	ReplacementOperationID string `json:"replacement_operation_id,omitempty"`
	Outcome                string `json:"outcome,omitempty"`
}

// HostedReplyCheck is one due recheck handed to the Hosted driver.
type HostedReplyCheck struct {
	ProjectID   string
	OperationID string
	PullNumber  int64
	HeadSHA     string
	Checks      int64
	Query       HostedAllowanceQuery
}

// HostedReplyWaitSchemaSQL is the exact retained schema, shared with backup validation.
func HostedReplyWaitSchemaSQL() []string {
	return []string{
		`CREATE TABLE review_hosted_reply_waits (operation_id TEXT PRIMARY KEY REFERENCES review_operations(id),project_id TEXT NOT NULL,attempt_id TEXT NOT NULL,pull_number INTEGER NOT NULL,head_sha TEXT NOT NULL,capability_fingerprint TEXT NOT NULL,generation INTEGER NOT NULL CHECK(generation>=0),state TEXT NOT NULL CHECK(state IN ('waiting','replied','expired','abandoned','superseded')),checks INTEGER NOT NULL CHECK(checks>=0),next_check_at TEXT NOT NULL,deadline_at TEXT NOT NULL,replacement_operation_id TEXT NOT NULL DEFAULT '',outcome TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL)`,
		`CREATE INDEX review_hosted_reply_waits_pull ON review_hosted_reply_waits(project_id,pull_number,state)`,
		`CREATE INDEX review_hosted_reply_waits_replacement ON review_hosted_reply_waits(replacement_operation_id)`,
	}
}

func hostedReplyWaitSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "review_hosted_reply_waits", HostedReplyWaitSchemaSQL())
}

func replyWaitTime(value string) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, value)
	return at
}

// adoptHostedReplyWaits starts a wait for each recent reply-pending hold. Older
// holds stay terminal history. A newer Hosted request for the same PR records
// the wait as superseded; a hold that is itself the re-ask ends at once with
// no replacement, so the lane alerts.
func (e *Engine) adoptHostedReplyWaits(ctx context.Context, tx *sql.Tx, now time.Time) error {
	cutoff := now.Add(-hostedReplyWaitWindow).UTC().Format(time.RFC3339)
	rows, err := tx.QueryContext(ctx, `SELECT o.id,o.project_id,o.attempt_id,o.pull_number,o.head_sha,o.capability_fingerprint,o.updated_at,o.created_at FROM review_operations o
 WHERE o.channel='hosted' AND o.state='held' AND o.reason=? AND o.attempt_id<>'' AND substr(o.updated_at,1,19)>=substr(?,1,19)
 AND NOT EXISTS(SELECT 1 FROM review_hosted_reply_waits w WHERE w.operation_id=o.id) ORDER BY o.updated_at,o.id LIMIT ?`, HostedReplyWaitReason, cutoff, hostedReplyWaitBatch)
	if err != nil {
		return err
	}
	type candidate struct {
		id, project, attempt, head, fingerprint, updated, created string
		pull                                                      int64
	}
	var found []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.project, &c.attempt, &c.pull, &c.head, &c.fingerprint, &c.updated, &c.created); err != nil {
			rows.Close()
			return err
		}
		found = append(found, c)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, c := range found {
		held := replyWaitTime(c.updated)
		if held.IsZero() {
			continue
		}
		generation := int64(0)
		var parent int64
		err := tx.QueryRowContext(ctx, `SELECT generation FROM review_hosted_reply_waits WHERE replacement_operation_id=?`, c.id).Scan(&parent)
		if err == nil {
			generation = parent + 1
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var newer bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE project_id=? AND pull_number=? AND channel='hosted' AND id<>? AND (created_at>? OR created_at=? AND id>?))`, c.project, c.pull, c.id, c.created, c.created, c.id).Scan(&newer); err != nil {
			return err
		}
		state, outcome := "waiting", ""
		if newer {
			state, outcome = "superseded", "newer_request"
		} else if generation > 0 {
			state, outcome = "expired", "no_reply"
		}
		// One check at the deadline: it confirms head and state, then re-asks.
		deadline := held.Add(hostedReplyFirstWait)
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_hosted_reply_waits(operation_id,project_id,attempt_id,pull_number,head_sha,capability_fingerprint,generation,state,checks,next_check_at,deadline_at,outcome,updated_at) VALUES(?,?,?,?,?,?,?,?,0,?,?,?,?)`,
			c.id, c.project, c.attempt, c.pull, c.head, c.fingerprint, generation, state, deadline.UTC().Format(time.RFC3339Nano), deadline.UTC().Format(time.RFC3339Nano), outcome, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return nil
}

// DueHostedReplyChecks adopts new holds and returns waits due for a recheck on
// this capability. Waits past their deadline end as expired here.
func (e *Engine) DueHostedReplyChecks(ctx context.Context, capabilityID string) ([]HostedReplyCheck, error) {
	capability, ok := e.capabilities[capabilityID]
	if !ok {
		return nil, invalid()
	}
	var result []HostedReplyCheck
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		result = nil
		now := e.sampleExecutionTime().UTC()
		if err := e.adoptHostedReplyWaits(ctx, tx, now); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT operation_id,project_id,attempt_id,pull_number,head_sha,checks,next_check_at FROM review_hosted_reply_waits WHERE state='waiting' AND capability_fingerprint=? ORDER BY next_check_at,operation_id`, capability.Fingerprint)
		if err != nil {
			return err
		}
		type waiting struct {
			check   HostedReplyCheck
			attempt string
			next    time.Time
		}
		var all []waiting
		for rows.Next() {
			var w waiting
			var next string
			if err := rows.Scan(&w.check.OperationID, &w.check.ProjectID, &w.attempt, &w.check.PullNumber, &w.check.HeadSHA, &w.check.Checks, &next); err != nil {
				rows.Close()
				return err
			}
			w.next = replyWaitTime(next)
			all = append(all, w)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, w := range all {
			// The last check is scheduled at the deadline; its result ends the wait.
			if now.Before(w.next) || len(result) >= hostedReplyWaitBatch {
				continue
			}
			o, err := readOperationBase(ctx, tx, w.check.ProjectID, w.check.OperationID)
			if err != nil {
				return err
			}
			if o.State != "held" || o.Reason != HostedReplyWaitReason || o.AttemptID != w.attempt {
				if err := endHostedReplyWait(ctx, tx, o.ID, "superseded", "operation_changed", "", now); err != nil {
					return err
				}
				continue
			}
			a, err := readAttempt(ctx, tx, o.ProjectID, o.AttemptID)
			if err != nil {
				return err
			}
			query, err := readHostedQuery(ctx, tx, a, o)
			if err != nil || query.Comment == nil {
				// Without a retained posted query there is nothing to recheck.
				if endErr := endHostedReplyWait(ctx, tx, o.ID, "expired", "query_unavailable", "", now); endErr != nil {
					return endErr
				}
				continue
			}
			w.check.Query = query
			result = append(result, w.check)
		}
		return nil
	})
	return result, err
}

func endHostedReplyWait(ctx context.Context, tx *sql.Tx, operationID, state, outcome, replacement string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE review_hosted_reply_waits SET state=?,outcome=?,replacement_operation_id=?,updated_at=? WHERE operation_id=? AND state='waiting'`, state, outcome, replacement, now.UTC().Format(time.RFC3339Nano), operationID)
	return err
}

// HostedReplyObservation is what one check saw on GitHub. Replies are never
// read here; preparation's poll is the only reply reader.
type HostedReplyObservation struct {
	// CurrentHeadSHA is the pull request's head at the time of the check.
	CurrentHeadSHA string
	// Open reports whether the pull request is still open.
	Open bool
}

// RecordHostedReplyCheck applies one check. At the deadline the wait files its
// one re-ask; the guarded state change and the replacement request share one
// transaction, so a duplicate check or a restart files at most one.
func (e *Engine) RecordHostedReplyCheck(ctx context.Context, check HostedReplyCheck, seen HostedReplyObservation) (HostedReplyWait, error) {
	var result HostedReplyWait
	filed := false
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		filed = false
		now := e.sampleExecutionTime().UTC()
		var state, deadline, attempt string
		var checks int64
		err := tx.QueryRowContext(ctx, `SELECT state,checks,deadline_at,attempt_id FROM review_hosted_reply_waits WHERE operation_id=? AND project_id=?`, check.OperationID, check.ProjectID).Scan(&state, &checks, &deadline, &attempt)
		if err != nil {
			return err
		}
		result = HostedReplyWait{OperationID: check.OperationID, AttemptID: attempt, State: state, Checks: checks, DeadlineAt: deadline}
		if state != "waiting" || checks != check.Checks {
			return nil
		}
		switch {
		case !seen.Open:
			result.State, result.Outcome = "superseded", "target_closed"
			return endHostedReplyWait(ctx, tx, check.OperationID, result.State, result.Outcome, "", now)
		case seen.CurrentHeadSHA != check.HeadSHA:
			result.State, result.Outcome = "superseded", "head_changed"
			return endHostedReplyWait(ctx, tx, check.OperationID, result.State, result.Outcome, "", now)
		case now.Before(replyWaitTime(deadline)):
			result.Checks, result.NextCheckAt = checks+1, deadline
			_, err := tx.ExecContext(ctx, `UPDATE review_hosted_reply_waits SET checks=?,next_check_at=?,updated_at=? WHERE operation_id=? AND state='waiting' AND checks=?`, checks+1, deadline, now.Format(time.RFC3339Nano), check.OperationID, checks)
			return err
		}
		result.State = "expired"
		if err := endHostedReplyWait(ctx, tx, check.OperationID, result.State, "no_reply", "", now); err != nil {
			return err
		}
		replacement, outcome, err := e.fileHostedReplyReplacement(ctx, tx, check)
		if err != nil {
			return err
		}
		if replacement != "" {
			outcome = hostedReplyReasked
		}
		result.ReplacementOperationID, result.Outcome = replacement, outcome
		filed = replacement != ""
		_, err = tx.ExecContext(ctx, `UPDATE review_hosted_reply_waits SET replacement_operation_id=?,outcome=? WHERE operation_id=?`, replacement, outcome, check.OperationID)
		return err
	})
	if err == nil && filed {
		select {
		case e.wake <- struct{}{}:
		default:
		}
	}
	return result, err
}

// fileHostedReplyReplacement files one ordinary request under the original
// requester's still-current authority. A policy refusal is recorded as the
// outcome; it never bypasses admission.
func (e *Engine) fileHostedReplyReplacement(ctx context.Context, tx *sql.Tx, check HostedReplyCheck) (string, string, error) {
	o, err := readOperationBase(ctx, tx, check.ProjectID, check.OperationID)
	if err != nil {
		return "", "", err
	}
	scope, err := e.hostedReplyScope(ctx, tx, o)
	if err != nil {
		var refusal *core.Error
		if errors.As(err, &refusal) {
			return "", "automation_authorization_changed", nil
		}
		return "", "", err
	}
	_, revision, err := readConfiguration(ctx, tx, o.ProjectID)
	if err != nil {
		var refusal *core.Error
		if errors.As(err, &refusal) {
			return "", refusal.Code, nil
		}
		return "", "", err
	}
	receipt, err := e.enqueueRequestTx(ctx, tx, scope, Request{ExpectedConfigurationRevision: revision, PullNumber: o.PullNumber, Channel: "hosted", HeadSHA: o.HeadSHA, AllowOutOfOrder: o.AllowOutOfOrder, OverrideFileLimit: o.OverrideFileLimit}, "")
	if err != nil {
		var refusal *core.Error
		if errors.As(err, &refusal) && refusal.Status >= 400 && refusal.Status < 500 {
			return "", refusal.Code, nil
		}
		return "", "", err
	}
	return receipt.ID, "", nil
}

// hostedReplyScope revalidates the original requester: one of the principal's
// unrevoked credentials must still grant project write with the same active worker.
func (e *Engine) hostedReplyScope(ctx context.Context, tx *sql.Tx, o Operation) (core.Scope, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM credentials WHERE principal_id=? AND revoked=0 ORDER BY id LIMIT 32`, o.ActorID)
	if err != nil {
		return core.Scope{}, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return core.Scope{}, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return core.Scope{}, err
	}
	last := error(core.Fail("forbidden", "The original requester is no longer authorized.", 403))
	for _, id := range ids {
		scope, err := e.store.ProjectRequesterScope(ctx, tx, o.ProjectID, o.ActorID, o.WorkerID, id)
		if err == nil {
			return scope, nil
		}
		var refusal *core.Error
		if !errors.As(err, &refusal) {
			return core.Scope{}, err
		}
		last = err
	}
	return core.Scope{}, last
}

// requireNoHostedReplyWait keeps a new Hosted request from posting another
// allowance query while this PR's earlier query still awaits CodeRabbit on the
// same head. A different head supersedes the wait.
func requireNoHostedReplyWait(ctx context.Context, tx *sql.Tx, project string, pull int64, head string) error {
	present, err := hostedReplyWaitsPresent(ctx, tx)
	if err != nil || !present {
		return err
	}
	var operation, waitHead, next, deadline string
	err = tx.QueryRowContext(ctx, `SELECT operation_id,head_sha,next_check_at,deadline_at FROM review_hosted_reply_waits WHERE project_id=? AND pull_number=? AND state='waiting' ORDER BY operation_id LIMIT 1`, project, pull).Scan(&operation, &waitHead, &next, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if waitHead != head {
		return endHostedReplyWait(ctx, tx, operation, "superseded", "head_changed", "", time.Now().UTC())
	}
	return &core.Error{Code: "hosted_allowance_reply_waiting", Message: "This PR's earlier CodeRabbit allowance query got no reply. FireController re-asks once automatically at next_check_at; no new query is posted before then.", Status: 409,
		Details: map[string]string{"operation_id": operation, "next_check_at": next, "deadline_at": deadline}}
}

func hostedReplyWaitsPresent(ctx context.Context, q EvidenceQuery) (bool, error) {
	var version string
	err := q.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:review_hosted_reply_waits'`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// abandonHostedReplyWait ends a waiting recheck at an agent's request so a
// fresh request can post a new query. It changes no operation or attempt.
func (e *Engine) abandonHostedReplyWait(ctx context.Context, tx *sql.Tx, scope core.Scope, o Operation) (OperationControlReceipt, error) {
	if o.ProjectID != scope.ProjectID || o.Channel != "hosted" || o.State != "held" || o.Reason != HostedReplyWaitReason {
		return OperationControlReceipt{}, core.Fail("review_reply_wait_absent", "Only a Hosted review waiting for a CodeRabbit allowance reply can abandon that wait.", 409)
	}
	now := time.Now().UTC()
	changed, err := tx.ExecContext(ctx, `UPDATE review_hosted_reply_waits SET state='abandoned',outcome='agent_abandoned',updated_at=? WHERE operation_id=? AND state='waiting'`, now.Format(time.RFC3339Nano), o.ID)
	if err != nil {
		return OperationControlReceipt{}, err
	}
	if n, err := changed.RowsAffected(); err != nil || n != 1 {
		if err == nil {
			err = core.Fail("review_reply_wait_absent", "This operation has no active CodeRabbit reply wait.", 409)
		}
		return OperationControlReceipt{}, err
	}
	if err := core.AppendEvent(ctx, tx, scope, "review.operation_updated", o.ID, o.Revision, map[string]string{"action": "abandon_reply_wait"}); err != nil {
		return OperationControlReceipt{}, err
	}
	return OperationControlReceipt{ID: o.ID, State: o.State, Revision: o.Revision}, nil
}

// readHostedReplyWait returns the latest wait for this lane, if any.
func readChannelHostedReplyWait(ctx context.Context, tx *sql.Tx, project string, pull int64) (*HostedReplyWait, error) {
	present, err := hostedReplyWaitsPresent(ctx, tx)
	if err != nil || !present {
		return nil, err
	}
	var w HostedReplyWait
	err = tx.QueryRowContext(ctx, `SELECT w.operation_id,w.attempt_id,w.state,w.checks,w.next_check_at,w.deadline_at,w.replacement_operation_id,w.outcome FROM review_hosted_reply_waits w JOIN review_operations o ON o.id=w.operation_id
 WHERE w.project_id=? AND w.pull_number=? AND NOT EXISTS(SELECT 1 FROM review_operations n WHERE n.project_id=o.project_id AND n.pull_number=o.pull_number AND n.channel='hosted' AND n.id<>o.id AND n.created_at>o.created_at)
 ORDER BY o.created_at DESC,o.id DESC LIMIT 1`, project, pull).Scan(&w.OperationID, &w.AttemptID, &w.State, &w.Checks, &w.NextCheckAt, &w.DeadlineAt, &w.ReplacementOperationID, &w.Outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if w.State != "waiting" {
		w.NextCheckAt = ""
	}
	return &w, nil
}
