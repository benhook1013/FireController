package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

const HostedFinishedIncompleteReason = "hosted_finished_incomplete"

// A Hosted review that finished but could not be imported is an unread review
// of this PR. While its capture is retained it holds the PR's Hosted lane on
// every head, for automatic and explicit requests alike: the result needs
// recovery and adjudication before another Hosted review starts. Only a
// released capture (HostedCaptureRetention) ends the hold without recovery.
// A legacy continuation receipt (minted before December 2026) hands its root to
// that one child; the root holds again once the child finishes.
const hostedCaptureAttentionHold = "hosted_capture_needs_attention"

const hostedUnreadImportSQL = `SELECT EXISTS(SELECT 1 FROM review_operations o
 WHERE o.project_id=? AND o.pull_number=? AND o.channel='hosted' AND o.state='failed' AND o.reason=?
 AND NOT EXISTS(SELECT 1 FROM review_hosted_continuations c WHERE c.root_operation=o.id
  AND NOT EXISTS(SELECT 1 FROM review_operations child WHERE child.id=c.child_operation AND child.state IN ('completed','failed','cancelled')))
 AND NOT EXISTS(SELECT 1 FROM review_hosted_observations h
  JOIN review_hosted_capture_releases r ON r.attempt_id=h.attempt_id AND r.capture_sha256=h.capture_sha256
  WHERE h.attempt_id=o.attempt_id
  AND h.position=(SELECT max(l.position) FROM review_hosted_observations l WHERE l.attempt_id=o.attempt_id)))`

func hostedUnreadImportExists(ctx context.Context, q EvidenceQuery, project string, number int64) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, hostedUnreadImportSQL, project, number, HostedFinishedIncompleteReason).Scan(&exists)
	return exists, err
}

const HostedIncompleteGrace = 2 * time.Minute

// HostedIncompleteCapture identifies the latest immutable source reinterpreted
// by the trusted observer. It is not an uploaded claim or a public control.
type HostedIncompleteCapture struct {
	CaptureID string
	SHA256    string
	Bytes     int64
}

// ReleaseFinishedHosted ends an already-issued request without review evidence
// or credit. The trusted runtime calls this only after a fresh complete provider
// collection again proves the exact command finished but its inventory remains
// unproven. Age alone never invokes this path, and it cannot post another review.
func (e *Engine) ReleaseFinishedHosted(ctx context.Context, project, attemptID string, revision int64, source HostedIncompleteCapture) (Attempt, error) {
	if ctx == nil || e == nil || !hash.MatchString(source.SHA256) || source.CaptureID != "review_capture_"+source.SHA256[:32] || source.Bytes <= 0 || source.Bytes > 48<<20 {
		return Attempt{}, invalid()
	}
	return e.advanceGuarded(ctx, project, attemptID, revision, "failed", HostedFinishedIncompleteReason, "", nil, func(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
		if a.State != "uncertain" || o.State != a.State || o.Reason != "hosted_finished_inventory_unproven" || o.AttemptID != a.ID || o.Channel != "hosted" {
			return conflict()
		}
		if _, _, err := readHostedPostingAttempt(ctx, tx, project, a.ID); err != nil {
			return err
		}
		if err := validateConfirmedHostedSettlement(ctx, tx, a, o); err != nil {
			return err
		}
		var state, reason, external, firstObserved string
		if err := tx.QueryRowContext(ctx, `SELECT state,reason,external_id,created_at FROM review_execution_transitions WHERE attempt_id=? AND revision=?`, a.ID, a.Revision).Scan(&state, &reason, &external, &firstObserved); err != nil {
			return err
		}
		first, valid := attemptRecordedTime(firstObserved)
		if !valid || state != a.State || reason != o.Reason || external != a.ExternalID {
			return hostedRecoveryUnavailable()
		}
		if err := validateSettlementAdmission(ctx, tx, a, o, firstObserved); err != nil {
			return err
		}
		now := e.sampleAttemptTime().UTC()
		if now.Before(first.Add(HostedIncompleteGrace)) {
			return core.Fail("hosted_incomplete_grace", "The finished review is still within its bounded inventory grace period.", 409)
		}
		// Validate the entire original journal, then bind the fresh decoder result
		// to its latest record. A concurrent newer capture must be reinterpreted.
		if err := validateSettlementObservations(ctx, tx, a, o, false); err != nil {
			return err
		}
		var id, rowProject, rowAttempt, operation, checksum, body string
		var position, bytes int64
		if err := tx.QueryRowContext(ctx, `SELECT id,project_id,attempt_id,operation_id,position,capture_sha256,capture_bytes,body_json FROM review_hosted_observations WHERE attempt_id=? ORDER BY position DESC LIMIT 1`, a.ID).Scan(&id, &rowProject, &rowAttempt, &operation, &position, &checksum, &bytes, &body); err != nil {
			return err
		}
		record, err := decodeHostedObservation(body, id, rowProject, rowAttempt, operation, position, checksum, bytes, a, o)
		if err != nil {
			return err
		}
		if rowProject != project || rowAttempt != a.ID || operation != o.ID || record.Input.Kind != "" || record.Input.CaptureID != source.CaptureID || checksum != source.SHA256 || bytes != source.Bytes {
			return conflict()
		}
		var evidence bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=?)`, a.ID).Scan(&evidence); err != nil {
			return err
		}
		if evidence {
			return conflict()
		}
		var provider, account, class string
		var repository, pull int64
		err = tx.QueryRowContext(ctx, `SELECT provider,account,action_class,repository_id,pull_number FROM review_execution_reservations WHERE attempt_id=?`, a.ID).Scan(&provider, &account, &class, &repository, &pull)
		if errors.Is(err, sql.ErrNoRows) {
			return conflict()
		}
		if err != nil {
			return err
		}
		if provider != a.Provider || account != a.Account || class != "hosted" || repository != a.Anchor.RepositoryID || pull != a.Anchor.PullNumber {
			return conflict()
		}
		// No automatic retry is qualified: the PR/head waits for an agent to
		// recover the result or request a review, so a decoder gap cannot
		// spend another paid review on the same head.
		// This event, the ordinary failed transition and exact reservation release
		// share one transaction. No findings, comparisons or round counts change.
		return core.AppendEvent(ctx, tx, core.Scope{ProjectID: project, PrincipalID: o.ActorID, WorkerID: o.WorkerID}, "review.hosted_incomplete_released", a.ID, a.Revision+1, struct {
			OperationID     string `json:"operation_id"`
			ExternalID      string `json:"external_id"`
			CaptureID       string `json:"capture_id"`
			CaptureSHA256   string `json:"capture_sha256"`
			FirstObservedAt string `json:"first_observed_at"`
			ReleasedAt      string `json:"released_at"`
		}{o.ID, a.ExternalID, source.CaptureID, source.SHA256, firstObserved, now.Format(time.RFC3339Nano)})
	})
}

// HostedUnreadImportHeld reports, before any provider comment is posted,
// whether this PR has a finished Hosted review that could not be imported.
func (e *Engine) HostedUnreadImportHeld(ctx context.Context, o Operation) (bool, error) {
	held := false
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		held, err = hostedUnreadImportExists(ctx, tx, o.ProjectID, o.PullNumber)
		return err
	})
	return held, err
}
