package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"slices"
)

// CLIRestartSettlementReason marks a CLI result that a daemon restart cut off.
const CLIRestartSettlementReason = "cli_restart_settled"

// CLICoverageProofUnavailable is an ended, uncredited CLI attempt whose
// immutable capture could not be verified against its admitted changed files.
const CLICoverageProofUnavailable = "coverage_proof_unavailable"

func requireEndedCLIWithoutCoverage(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
	if a.State != "active" && (a.State != "uncertain" || o.Reason != "source_unavailable") {
		return conflict()
	}
	return requireEndedCLIWithExactOutcome(ctx, tx, a, o, "uncertain")
}

func requireEndedCLIWithExactOutcome(ctx context.Context, tx *sql.Tx, a Attempt, o Operation, outcome string) error {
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
		evidence.Capture.Hosted != nil || evidence.Capture.Review.Complete || evidence.Capture.Review.Outcome != outcome {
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
		rows, err := tx.QueryContext(ctx, `SELECT a.project_id,a.id,a.revision,v.id IS NOT NULL,o.reason,
CASE WHEN o.reason='capture_retention_failed' AND json_valid(v.body_json)
	THEN json_extract(v.body_json,'$.capture.review.Outcome') ELSE '' END
FROM review_operations o
JOIN review_execution_attempts a ON a.id=o.attempt_id AND a.operation_id=o.id AND a.project_id=o.project_id AND a.state=o.state
JOIN review_execution_reservations r ON r.attempt_id=a.id AND r.action_class='cli'
LEFT JOIN review_execution_evidence v ON v.attempt_id=a.id
WHERE o.channel='cli' AND o.state='uncertain' AND r.execution_ended_at<>''
AND ((? AND o.reason='supervisor_interrupted') OR (o.reason='source_unavailable' AND v.id IS NOT NULL)
	OR (o.reason='capture_retention_failed' AND CASE WHEN json_valid(v.body_json) THEN
		json_extract(v.body_json,'$.capture.review.Complete')=0
		AND json_extract(v.body_json,'$.capture.review.Outcome') IN ('failed','cancelled','rate_limited')
		ELSE 0 END))
AND a.provider=? AND a.account=? AND o.capability_fingerprint=?
AND (v.id IS NULL OR NOT (json_valid(v.body_json) AND json_extract(v.body_json,'$.capture.review.Complete')=1 AND json_extract(v.body_json,'$.capture.review.Outcome')='completed'))
AND a.id>? ORDER BY a.id LIMIT 32`, e.restartEndsCLI, capability.Provider, capability.Account, capability.Fingerprint, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var x RestartedCLIAttempt
			if err := rows.Scan(&x.ProjectID, &x.AttemptID, &x.Revision, &x.HasEvidence, &x.originalReason, &x.retainedOutcome); err != nil {
				return err
			}
			result = append(result, x)
		}
		return rows.Err()
	})
	return result, err
}

// RestartedCLIAttempt identifies one ended CLI result awaiting settlement.
type RestartedCLIAttempt struct {
	ProjectID       string
	AttemptID       string
	Revision        int64
	HasEvidence     bool
	originalReason  string
	retainedOutcome string
}

// SettleRestartedCLI settles one ended CLI attempt without coverage or
// credit, preserving any evidence. Restart interruptions still require the
// authoritative restart policy; failed source proof and recovered terminal
// outcomes require an ended reservation and exact immutable evidence.
func (e *Engine) SettleRestartedCLI(ctx context.Context, x RestartedCLIAttempt) (Attempt, error) {
	if x.originalReason == "source_unavailable" {
		return e.Advance(ctx, x.ProjectID, x.AttemptID, x.Revision, "failed", CLICoverageProofUnavailable, "")
	}
	if x.originalReason == "capture_retention_failed" {
		switch x.retainedOutcome {
		case "failed", "cancelled", "rate_limited":
		default:
			return Attempt{}, conflict()
		}
		return e.advanceGuarded(ctx, x.ProjectID, x.AttemptID, x.Revision, x.retainedOutcome, "cli_evidence_recovered", "", nil, func(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
			if a.State != "uncertain" || o.Reason != "capture_retention_failed" {
				return conflict()
			}
			return requireEndedCLIWithExactOutcome(ctx, tx, a, o, x.retainedOutcome)
		})
	}
	if !e.restartEndsCLI {
		return Attempt{}, conflict()
	}
	return e.advanceGuarded(ctx, x.ProjectID, x.AttemptID, x.Revision, "failed", CLIRestartSettlementReason, "", nil, func(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
		var eligible bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_execution_reservations r WHERE r.attempt_id=? AND r.action_class='cli' AND r.execution_ended_at<>'') AND NOT EXISTS(SELECT 1 FROM review_execution_evidence v WHERE v.attempt_id=? AND json_valid(v.body_json) AND json_extract(v.body_json,'$.capture.review.Complete')=1 AND json_extract(v.body_json,'$.capture.review.Outcome')='completed')`, a.ID, a.ID).Scan(&eligible)
		if err != nil {
			return err
		}
		if !eligible || o.Channel != "cli" || o.State != "uncertain" || o.Reason != "supervisor_interrupted" || o.AttemptID != a.ID || a.State != "uncertain" {
			return conflict()
		}
		return nil
	})
}
