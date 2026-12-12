package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

// RecoverRetainedCLI finishes only the local publication and settlement of an
// uncertain original CLI attempt with already validated complete evidence.
// It has no provider, process, source-refresh or evidence-upload interface.
// Missing/partial captures retain their reservation and need separate recovery.
func (e *Engine) RecoverRetainedCLI(ctx context.Context, capabilityID string) error {
	if ctx == nil || e == nil || e.store == nil || !identifier.MatchString(capabilityID) {
		return invalid()
	}
	capability, ok := e.capabilities[capabilityID]
	if !ok || !slices.Contains(capability.Channels, "cli") {
		return conflict()
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var attempt Attempt
	var evidenceID string
	// Rotate past each examined result so one damaged attempt cannot hold back
	// other PRs' recovery.
	e.retainedCLIMu.Lock()
	after := e.retainedCLICursor[capabilityID]
	e.retainedCLIMu.Unlock()
	examined, reset := "", false
	defer func() {
		if examined == "" && !reset {
			return // a transient failure keeps the rotation where it was
		}
		e.retainedCLIMu.Lock()
		if e.retainedCLICursor == nil {
			e.retainedCLICursor = map[string]string{}
		}
		e.retainedCLICursor[capabilityID] = examined
		e.retainedCLIMu.Unlock()
	}()
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Select one validated-complete result; incomplete ended attempts must not
		// starve another original result now that capacity and evidence differ.
		rows, err := tx.QueryContext(ctx, `SELECT a.project_id,a.id,c.body_json
FROM review_operations o
JOIN review_execution_attempts a ON a.id=o.attempt_id AND a.operation_id=o.id AND a.project_id=o.project_id AND a.state=o.state
JOIN review_execution_config c ON c.project_id=o.project_id AND c.revision=o.configuration_revision
JOIN review_execution_evidence v ON v.attempt_id=a.id
WHERE o.channel='cli' AND o.state='uncertain' AND (CASE WHEN json_valid(v.body_json) THEN json_extract(v.body_json,'$.capture.review.Complete') END)=1 AND (CASE WHEN json_valid(v.body_json) THEN json_extract(v.body_json,'$.capture.review.Outcome') END)='completed' AND a.provider=? AND a.account=? AND o.capability_fingerprint=?
AND (CASE WHEN json_valid(c.body_json) THEN json_extract(c.body_json,'$.capability_id') END)=? ORDER BY a.id>? DESC,a.id LIMIT 1`, capability.Provider, capability.Account, capability.Fingerprint, capabilityID, after)
		if err != nil {
			return err
		}
		type candidate struct{ project, id, configuration string }
		var candidates []candidate
		for rows.Next() {
			var c candidate
			if err = rows.Scan(&c.project, &c.id, &c.configuration); err != nil {
				rows.Close()
				return err
			}
			candidates = append(candidates, c)
		}
		err = rows.Err()
		rows.Close()
		if err != nil || len(candidates) == 0 {
			reset = err == nil
			return err
		}
		if len(candidates) != 1 {
			return adjudicationStorageError()
		}
		c := candidates[0]
		examined = c.id
		a, err := readAttempt(ctx, tx, c.project, c.id)
		if err != nil {
			return err
		}
		o, err := readOperation(ctx, tx, c.project, a.OperationID)
		if err != nil {
			return err
		}
		var configuration Configuration
		if len(c.configuration) > 32<<10 || json.Unmarshal([]byte(c.configuration), &configuration) != nil || validateConfigurationShape(configuration) != nil || encoded(configuration) != c.configuration || *configuration.ExpectedRevision != o.ConfigurationRevision-1 || configuration.CapabilityID != capabilityID || configuration.Paused || !slices.Contains(configuration.Channels, "cli") || !slices.Contains(configuration.Queue, o.PullNumber) || a.Anchor == nil || !validEvidenceAnchor(*a.Anchor) || a.Revision < 3 || o.Revision < 1 || o.AttemptID != a.ID || o.State != a.State || o.Channel != "cli" || a.ExternalID != "" {
			return adjudicationStorageError()
		}
		var id, fingerprint string
		if err := tx.QueryRowContext(ctx, `SELECT id,fingerprint FROM review_execution_evidence WHERE attempt_id=?`, a.ID).Scan(&id, &fingerprint); err != nil {
			return err
		}
		evidence, _, err := loadReviewAdjudication(ctx, tx, c.project, id)
		if err != nil {
			return err
		}
		digest := sha256.Sum256([]byte(encoded(evidence.Capture)))
		if fingerprint != hex.EncodeToString(digest[:]) {
			return adjudicationStorageError()
		}
		var repositoryID int64
		if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, c.project).Scan(&repositoryID); err != nil {
			return err
		}
		var ended string
		if err := tx.QueryRowContext(ctx, `SELECT execution_ended_at FROM review_execution_reservations WHERE attempt_id=? AND provider=? AND account=? AND action_class='cli' AND repository_id=? AND pull_number=?`, a.ID, capability.Provider, capability.Account, repositoryID, o.PullNumber).Scan(&ended); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return adjudicationStorageError()
			}
			return err
		}
		if repositoryID != a.Anchor.RepositoryID || o.HeadSHA != a.Anchor.CandidateSHA || o.PullNumber != a.Anchor.PullNumber || evidence.ProjectID != c.project || evidence.AttemptID != a.ID || evidence.OperationID != o.ID || evidence.CapabilityFingerprint != capability.Fingerprint || evidence.Anchor != *a.Anchor || evidence.Capture.ExpectedAnchor != *a.Anchor || evidence.Capture.Hosted != nil || validateReviewEvidence(evidence.Capture) != nil {
			return adjudicationStorageError()
		}
		// A complete capture does not prove that the provider process group
		// stopped. Preserve the reservation until the trusted runtime records it.
		if ended == "" {
			return nil
		}
		exit, ok := hostedObservationTime(ended)
		var admittedAt string
		if err := tx.QueryRowContext(ctx, `SELECT created_at FROM review_execution_transitions WHERE attempt_id=? AND state='active' ORDER BY revision LIMIT 1`, a.ID).Scan(&admittedAt); err != nil {
			return err
		}
		admitted, err := time.Parse(time.RFC3339Nano, admittedAt)
		// The writer already checked the exit against its clock. The current
		// wall clock can move backwards without invalidating that retained proof.
		if !ok || err != nil || exit.Before(admitted) {
			return adjudicationStorageError()
		}
		if !evidence.Capture.Review.Complete || evidence.Capture.Review.Outcome != "completed" {
			return nil
		}
		attempt, evidenceID = a, evidence.ID
		return nil
	})
	if err != nil || evidenceID == "" {
		return err
	}
	// Retry exact retained publication, preserving current PR facts and any
	// decisions already made. Missing display metadata never invents facts.
	if _, err := e.PublishEvidence(ctx, attempt.ProjectID, evidenceID, nil); err != nil {
		var failure *core.Error
		if !errors.As(err, &failure) || failure.Code != "review_projection_missing" {
			return err
		}
	}
	_, err = e.Advance(ctx, attempt.ProjectID, attempt.ID, attempt.Revision, "completed", "cli_evidence_recovered", "")
	return err
}
