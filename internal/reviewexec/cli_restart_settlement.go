package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/benhook1013/FireController/internal/core"
)

// CLIRestartSettlementReason marks a CLI result that a daemon restart cut off.
const CLIRestartSettlementReason = "cli_restart_settled"

// CLICoverageProofUnavailable is an ended, uncredited CLI attempt whose
// immutable capture could not be verified against its admitted changed files.
const CLICoverageProofUnavailable = "coverage_proof_unavailable"

func requireEndedCLIWithoutCoverage(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
	if a.State != "active" && (a.State != "uncertain" || (o.Reason != "source_unavailable" && o.Reason != "capture_retention_failed" && o.Reason != "supervisor_interrupted")) {
		return conflict()
	}
	requireRecordedSourceFailure := a.State == "uncertain" && o.Reason != "source_unavailable"
	return requireEndedCLIWithExactOutcome(ctx, tx, a, o, "uncertain", requireRecordedSourceFailure)
}

func requireEndedCLIWithExactOutcome(ctx context.Context, tx *sql.Tx, a Attempt, o Operation, outcome string, requireRecordedSourceFailure bool) error {
	if o.Channel != "cli" || o.AttemptID != a.ID || o.State != a.State || a.ExternalID != "" || a.Anchor == nil {
		return conflict()
	}
	var id, fingerprint, ended string
	err := tx.QueryRowContext(ctx, `SELECT v.id,v.fingerprint,r.execution_ended_at
FROM review_execution_evidence v JOIN review_execution_reservations r ON r.attempt_id=v.attempt_id
WHERE v.attempt_id=? AND v.project_id=? AND v.operation_id=? AND r.action_class='cli'
AND r.repository_id=? AND r.pull_number=? AND r.provider=? AND r.account=? AND r.execution_ended_at<>''`,
		a.ID, o.ProjectID, o.ID, a.Anchor.RepositoryID, o.PullNumber, a.Provider, a.Account).Scan(&id, &fingerprint, &ended)
	if err == sql.ErrNoRows {
		return conflict()
	}
	if err != nil {
		return err
	}
	evidence, _, err := loadReviewAdjudication(ctx, tx, o.ProjectID, id)
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(encoded(evidence.Capture)))
	if _, valid := hostedObservationTime(ended); !valid || fingerprint != hex.EncodeToString(digest[:]) ||
		evidence.AttemptID != a.ID || evidence.OperationID != o.ID || evidence.Anchor != *a.Anchor ||
		evidence.Capture.ExpectedAnchor != *a.Anchor || evidence.CapabilityFingerprint != o.CapabilityFingerprint ||
		evidence.Capture.Hosted != nil || evidence.Capture.Review.Complete || evidence.Capture.Review.Outcome != outcome || requireRecordedSourceFailure && !evidence.Capture.CLISourceUnavailable {
		return conflict()
	}
	return nil
}

// RestartedCLIAttempts lists ended CLI restart interruptions and retained
// results that could not be settled by the live driver. The runtime
// settles each one once no unrecorded raw capture remains for it. Callers
// rotate after so skipped attempts cannot starve later ones.
func (e *Engine) RestartedCLIAttempts(ctx context.Context, capabilityID, after string) ([]RestartedCLIAttempt, error) {
	if ctx == nil || e == nil || e.store == nil || !identifier.MatchString(capabilityID) {
		return nil, invalid()
	}
	capability, ok := e.capabilities[capabilityID]
	if !ok || !slices.Contains(capability.Channels, "cli") {
		return nil, conflict()
	}
	var result []RestartedCLIAttempt
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT a.project_id,a.id,a.revision,COALESCE(v.id,''),o.reason,
CASE WHEN o.reason IN ('capture_retention_failed','supervisor_interrupted') AND json_valid(v.body_json)
	AND json_extract(v.body_json,'$.capture.review.Complete')=0
	THEN COALESCE(json_extract(v.body_json,'$.capture.review.Outcome'),'') ELSE '' END,
CASE WHEN json_valid(v.body_json) THEN COALESCE(json_extract(v.body_json,'$.capture.cli_source_unavailable')=1,0) ELSE 0 END
FROM review_operations o
JOIN review_execution_attempts a ON a.id=o.attempt_id AND a.operation_id=o.id AND a.project_id=o.project_id AND a.state=o.state
JOIN review_execution_reservations r ON r.attempt_id=a.id AND r.action_class='cli'
LEFT JOIN review_execution_evidence v ON v.attempt_id=a.id
WHERE o.channel='cli' AND o.state='uncertain' AND r.execution_ended_at<>''
AND ((? AND o.reason='supervisor_interrupted') OR (o.reason='source_unavailable' AND v.id IS NOT NULL)
	OR (o.reason IN ('capture_retention_failed','supervisor_interrupted') AND CASE WHEN json_valid(v.body_json) THEN
		json_extract(v.body_json,'$.capture.review.Complete')=0
		AND (json_extract(v.body_json,'$.capture.review.Outcome') IN ('failed','cancelled','rate_limited')
			OR (json_extract(v.body_json,'$.capture.review.Outcome')='uncertain' AND json_extract(v.body_json,'$.capture.cli_source_unavailable')=1))
		ELSE 0 END))
AND a.provider=? AND a.account=? AND o.capability_fingerprint=?
AND (v.id IS NULL OR NOT (json_valid(v.body_json) AND json_extract(v.body_json,'$.capture.review.Complete')=1 AND json_extract(v.body_json,'$.capture.review.Outcome')='completed'))
AND (o.reason<>'supervisor_interrupted' OR NOT (`+cliExactEmptyFallbackSQL+`))
AND a.id>? ORDER BY a.id LIMIT 32`, e.restartEndsCLI, capability.Provider, capability.Account, capability.Fingerprint, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var x RestartedCLIAttempt
			if err := rows.Scan(&x.ProjectID, &x.AttemptID, &x.Revision, &x.evidenceID, &x.originalReason, &x.retainedOutcome, &x.recordedSourceFailure); err != nil {
				return err
			}
			x.HasEvidence = x.evidenceID != ""
			result = append(result, x)
		}
		return rows.Err()
	})
	return result, err
}

// RestartedCLIAttempt identifies one ended CLI result awaiting settlement.
type RestartedCLIAttempt struct {
	ProjectID             string
	AttemptID             string
	Revision              int64
	HasEvidence           bool
	evidenceID            string
	originalReason        string
	retainedOutcome       string
	recordedSourceFailure bool
}

// SettleRestartedCLI settles one ended CLI attempt without coverage or
// credit, preserving any evidence. Restart interruptions still require the
// authoritative restart policy; failed source proof and recovered terminal
// outcomes require an ended reservation and exact immutable evidence.
func (e *Engine) SettleRestartedCLI(ctx context.Context, x RestartedCLIAttempt) (Attempt, error) {
	if x.originalReason == "source_unavailable" {
		return e.Advance(ctx, x.ProjectID, x.AttemptID, x.Revision, "failed", CLICoverageProofUnavailable, "")
	}
	if x.retainedOutcome == "failed" || x.retainedOutcome == "cancelled" || x.retainedOutcome == "rate_limited" ||
		x.retainedOutcome == "uncertain" && x.recordedSourceFailure {
		state, reason := x.retainedOutcome, "cli_evidence_recovered"
		if state == "failed" && x.originalReason == "supervisor_interrupted" {
			reason = CLIRestartSettlementReason
		}
		if x.recordedSourceFailure {
			state, reason = "failed", CLICoverageProofUnavailable
		}
		guard := func(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
			if a.State != "uncertain" || a.Revision != x.Revision ||
				o.Reason != x.originalReason || (o.Reason != "capture_retention_failed" && o.Reason != "supervisor_interrupted") {
				return conflict()
			}
			return requireEndedCLIWithExactOutcome(ctx, tx, a, o, x.retainedOutcome, x.recordedSourceFailure)
		}
		// Verify the retained terminal result before publishing it. A restart
		// policy is not necessary when the original exit is already recorded.
		if err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
			a, err := readAttempt(ctx, tx, x.ProjectID, x.AttemptID)
			if err != nil {
				return err
			}
			o, err := readOperation(ctx, tx, x.ProjectID, a.OperationID)
			if err != nil {
				return err
			}
			return guard(ctx, tx, a, o)
		}); err != nil {
			return Attempt{}, err
		}
		// The same immutable evidence can be published repeatedly. If a
		// transient publication error occurs, leave settlement for a later pass.
		if _, err := e.PublishEvidence(ctx, x.ProjectID, x.evidenceID, nil); err != nil {
			var missing *core.Error
			if !errors.As(err, &missing) || missing.Code != "review_projection_missing" {
				return Attempt{}, err
			}
		}
		return e.advanceGuarded(ctx, x.ProjectID, x.AttemptID, x.Revision, state, reason, "", nil, guard)
	}
	if x.originalReason == "capture_retention_failed" {
		return Attempt{}, conflict()
	}
	if !e.restartEndsCLI {
		return Attempt{}, conflict()
	}
	return e.advanceGuarded(ctx, x.ProjectID, x.AttemptID, x.Revision, "failed", CLIRestartSettlementReason, "", nil, func(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
		var eligible bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_execution_reservations r WHERE r.attempt_id=? AND r.action_class='cli' AND r.execution_ended_at<>'') AND NOT EXISTS(SELECT 1 FROM review_execution_evidence v WHERE v.attempt_id=? AND
 ((CASE WHEN json_valid(v.body_json) THEN json_extract(v.body_json,'$.capture.review.Complete')=1 AND json_extract(v.body_json,'$.capture.review.Outcome')='completed' ELSE 0 END)
 OR (`+cliExactEmptyFallbackSQL+`)))`, a.ID, a.ID).Scan(&eligible)
		if err != nil {
			return err
		}
		if !eligible || o.Channel != "cli" || o.State != "uncertain" || o.Reason != "supervisor_interrupted" || o.AttemptID != a.ID || a.State != "uncertain" {
			return conflict()
		}
		return nil
	})
}
