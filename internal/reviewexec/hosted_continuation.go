package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/benhook1013/FireController/internal/core"
)

func (e *Engine) validateHostedContinuation(ctx context.Context, tx *sql.Tx, c *hostedContinuation) error {
	return e.validateHostedContinuationWithCooldownRetention(ctx, tx, c, false)
}

func (e *Engine) validateHostedContinuationWithCooldownRetention(ctx context.Context, tx *sql.Tx, c *hostedContinuation, retainCooldown bool) error {
	if err := validateContinuationAudit(ctx, tx, c); err != nil {
		return err
	}
	a, err := readAttempt(ctx, tx, c.Project, c.Root)
	if err != nil {
		return err
	}
	o, err := readOperationBase(ctx, tx, c.Project, c.Operation)
	if err != nil {
		return err
	}
	if o.ConfigurationRevision != c.Configuration || o.PolicyRevision != c.Policy {
		return waitUnavailable()
	}
	if a.State != "failed" || a.Revision != c.Revision || a.OperationID != o.ID || o.State != "failed" || o.AttemptID != a.ID || o.Reason != HostedFinishedIncompleteReason || a.Anchor == nil || encoded(*a.Anchor) != c.AnchorJSON {
		return sourceHold("hosted_continuation_changed")
	}
	if err = validateConfirmedHostedSettlement(ctx, tx, a, o); err != nil {
		return err
	}
	if err = validateHostedContinuationObservations(ctx, tx, a, o); err != nil {
		return err
	}
	capture, err := latestHostedContinuationCapture(ctx, tx, a.ID)
	if err != nil {
		return err
	}
	if capture != c.Capture {
		return sourceHold("hosted_continuation_changed")
	}
	occupied, err := hostedContinuationSuperseded(ctx, tx, c, a.Anchor.PullNumber)
	if err != nil {
		return err
	}
	if occupied {
		return sourceHold("hosted_continuation_superseded")
	}
	s, err := readScheduling(ctx, tx, c.Project)
	if err != nil {
		return err
	}
	if !s.AutomaticHosted || s.Revision < c.Scheduling {
		return automaticDenied()
	}
	hostedBasis, _, err := schedulingBasisRevisions(ctx, tx, s)
	if err != nil {
		return err
	}
	// Legacy receipts pin the whole scheduling revision at release. A
	// later CLI-only update retains the same Hosted basis; revocation,
	// authorizer changes and Hosted rearm all advance that basis.
	if hostedBasis > c.Scheduling {
		return automaticDenied()
	}
	if _, err = e.store.ProjectAutomationScope(ctx, tx, c.Project, s.actor, s.AuthorizingWorkerID, s.credential); err != nil {
		return err
	}
	config, revision, err := readConfiguration(ctx, tx, c.Project)
	if err != nil {
		return err
	}
	if retainCooldown {
		// A pause stops admission, not retention of an already observed
		// cooldown. Recheck the full retained history before ignoring its bit.
		config.Paused = false
		compatible, err := compatibleQueuedConfiguration(ctx, tx, o, config, revision, a.Anchor.ParentPullNumber)
		if err != nil {
			return err
		}
		if !compatible {
			return sourceHold("configuration_changed")
		}
	} else if config.Paused || revision != c.Configuration {
		return sourceHold("configuration_changed")
	}
	policy, err := readPolicy(ctx, tx, c.Project)
	if err != nil {
		return err
	}
	if policy.Revision != c.Policy {
		return sourceHold("policy_changed")
	}
	if err = requirePullSchedulingForAdmission(ctx, tx, c.Project, a.Anchor.PullNumber, retainCooldown); err != nil {
		return err
	}
	allowed, err := actorAllowed(ctx, tx, c.Project, o.ActorID, o.WorkerID)
	if err != nil {
		return err
	}
	if !allowed {
		return automaticDenied()
	}
	return nil
}
func continuationMatches(c *hostedContinuation, p *SourcePlan) bool {
	a := c.Anchor
	return p.Repository.ID == a.RepositoryID && p.Pull.Number == a.PullNumber && p.Pull.HeadSHA == a.CandidateSHA && p.Pull.BaseSHA == a.BaseSHA && p.Pull.BaseRef == a.BaseRef && p.ParentSHA == a.ParentSHA && p.ParentPullNumber == a.ParentPullNumber
}
func (e *Engine) pendingHostedContinuation(ctx context.Context, tx *sql.Tx, project string, config Configuration) (*hostedContinuation, error) {
	for _, pull := range config.Queue {
		rows, err := tx.QueryContext(ctx, `SELECT `+continuationColumns+` FROM review_hosted_continuations WHERE project_id=? AND child_operation IS NULL AND EXISTS(SELECT 1 FROM review_operations o WHERE o.project_id=review_hosted_continuations.project_id AND o.id=review_hosted_continuations.root_operation AND o.pull_number=?) ORDER BY accepted_sequence DESC LIMIT 2`, project, pull)
		if err != nil {
			return nil, err
		}
		var candidates []*hostedContinuation
		for rows.Next() {
			c, err := scanContinuation(rows)
			if err != nil {
				if isWaitUnavailable(err) {
					continue
				}
				rows.Close()
				return nil, err
			}
			candidates = append(candidates, c)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		for _, c := range candidates {
			if e.sampleExecutionTime().Before(mustWaitTime(c.Due)) {
				continue
			}
			if c.Anchor.PullNumber != pull {
				continue
			}
			if c.Selection != "" {
				r, err := readRun(ctx, tx, project, c.Selection)
				if err != nil {
					return nil, err
				}
				if !continuationSelectionWait(r) || e.sampleExecutionTime().Before(mustWaitTime(r.UpdatedAt).Add(hostedContinuationDelay)) {
					continue
				}
				if r.Reason == "external_hosted_pending" {
					pending, err := selectionExternalHostedPending(ctx, tx, project, c.Anchor.RepositoryID, pull)
					if err != nil {
						return nil, err
					}
					if pending {
						continue
					}
				}
				if r.Reason == "source_obligations_pending" {
					if err := requireSourceObligationsClear(ctx, tx, project, pull); err != nil {
						var failure *core.Error
						if errors.As(err, &failure) && failure.Code == "review_held" {
							continue
						}
						return nil, err
					}
				}
			}
			if err = e.validateHostedContinuation(ctx, tx, c); err != nil {
				var f *core.Error
				if retainedContinuationUnavailable(err) || errors.As(err, &f) && f.Status < 500 {
					continue
				}
				return nil, err
			}
			return c, nil
		}
	}
	return nil, nil
}
func (e *Engine) requireHostedContinuationAnchor(ctx context.Context, tx *sql.Tx, o Operation, anchor Anchor) error {
	c, err := scanContinuation(tx.QueryRowContext(ctx, `SELECT `+continuationColumns+` FROM review_hosted_continuations WHERE project_id=? AND child_operation=?`, o.ProjectID, o.ID))
	if err != nil || c == nil {
		return err
	}
	if !hostedAllowanceSameSource(c.Anchor, anchor) {
		return sourceHold("source_changed")
	}
	return e.validateHostedContinuation(ctx, tx, c)
}

func continuationRefusalReason(err error) string {
	var f *core.Error
	if !errors.As(err, &f) {
		return ""
	}
	if f.Status == 403 {
		return "automation_authorization_changed"
	}
	if f.Code != "review_held" {
		return ""
	}
	d, ok := f.Details.(map[string]string)
	if !ok {
		return ""
	}
	switch d["reason"] {
	case "hosted_continuation_changed", "hosted_continuation_superseded", "configuration_changed", "policy_changed", "source_changed":
		return d["reason"]
	}
	return ""
}

// A read-only selection blocked by another queue front keeps the same receipt
// and selection. This never refunds or replenishes a provider attempt budget.
func continuationSelectionWait(r Run) bool {
	if r.State != "held" || r.OperationID != "" {
		return false
	}
	switch r.Reason {
	case "expected_pr_mismatch", "selection_changed", "source_prefix_incomplete", "source_obligations_pending", "routed_findings_pending", "review_evidence_pending", "external_hosted_pending", "pull_scheduling_paused", "review_inflight", "predecessor_unfinished":
		return true
	}
	return false
}

// Ordinary automatic selections must not race a retained continuation for its
// own target while serving earlier work. Explicit manual requests remain free
// to supersede it through their existing guarded path.
func (e *Engine) continuationOwnsPull(ctx context.Context, tx *sql.Tx, project string, pull int64) (bool, error) {
	c, err := scanContinuation(tx.QueryRowContext(ctx, `SELECT `+continuationColumns+` FROM review_hosted_continuations WHERE project_id=? AND child_operation IS NULL AND EXISTS(SELECT 1 FROM review_operations o WHERE o.project_id=review_hosted_continuations.project_id AND o.id=review_hosted_continuations.root_operation AND o.pull_number=?) ORDER BY accepted_sequence DESC LIMIT 1`, project, pull))
	if retainedContinuationUnavailable(err) {
		return true, nil // Unknown retained authority holds only its owning pull.
	}
	if err != nil || c == nil {
		return false, err
	}
	if c.Anchor.PullNumber != pull {
		return true, nil
	}
	if c.Selection != "" {
		r, err := readRun(ctx, tx, project, c.Selection)
		if err != nil {
			return false, err
		}
		if r.State == "held" && r.OperationID == "" && r.Reason == "hosted_continuation_unavailable" {
			// This hold is not retryable. Reserve only this pull until an
			// independent guarded request or retained evidence supersedes it.
			occupied, err := hostedContinuationSuperseded(ctx, tx, c, pull)
			if err != nil {
				return false, err
			}
			return !occupied, nil
		}
		if r.State != "queued" && r.State != "selecting" && !continuationSelectionWait(r) {
			return false, nil
		}
	}
	if err = e.validateHostedContinuation(ctx, tx, c); err != nil {
		if retainedContinuationUnavailable(err) {
			return true, nil
		}
		var f *core.Error
		if errors.As(err, &f) && f.Status < 500 {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
func retainedContinuationUnavailable(err error) bool {
	var failure *core.Error
	return isWaitUnavailable(err) || isStoredUnavailable(err, storedReviewAdmission) || isStoredUnavailable(err, storedOperationIdentity) ||
		isRetainedOperationDecodeError(err) || IsInvalidHostedPreparationEvidence(err) ||
		errors.As(err, &failure) && failure.Code == "review_settlement_unavailable"
}

func validateConfirmedHostedSettlement(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
	var body string
	if err := tx.QueryRowContext(ctx, `SELECT body_json FROM review_execution_config WHERE project_id=? AND revision=?`, o.ProjectID, o.ConfigurationRevision).Scan(&body); errors.Is(err, sql.ErrNoRows) {
		return hostedSettlementUnavailable()
	} else if err != nil {
		return err
	}
	var original Configuration
	if len(body) > 32<<10 || json.Unmarshal([]byte(body), &original) != nil || validateConfigurationShape(original) != nil || encoded(original) != body || *original.ExpectedRevision != o.ConfigurationRevision-1 || original.Paused || !slices.Contains(original.Channels, "hosted") || !slices.Contains(original.Queue, o.PullNumber) {
		return hostedSettlementUnavailable()
	}
	return validateHostedContinuationTrigger(ctx, tx, a, o, a.Revision, o.UpdatedAt)
}

// Validate only immutable trigger/admission history, so a snapshot can verify
// a retained release without consulting current automation authorization.
func validateHostedContinuationTrigger(ctx context.Context, tx *sql.Tx, a Attempt, o Operation, throughRevision int64, throughAt string) error {
	external, err := strconv.ParseInt(a.ExternalID, 10, 64)
	if err != nil || external <= 0 || strconv.FormatInt(external, 10) != a.ExternalID {
		return hostedSettlementUnavailable()
	}
	var revision int64
	var reason, confirmedExternal, recorded string
	var admittedAt sql.NullString
	// The first active transition must confirm this exact trigger; a later
	// arbitrary active transition cannot repair an earlier unconfirmed action.
	err = tx.QueryRowContext(ctx, `SELECT revision,reason,external_id,created_at,
		(SELECT created_at FROM review_execution_transitions
		 WHERE attempt_id=? AND revision=2 AND state='posting' AND reason='admitted' AND external_id='')
		FROM review_execution_transitions WHERE attempt_id=? AND revision<=? AND state='active'
		ORDER BY revision LIMIT 1`, a.ID, a.ID, throughRevision).Scan(&revision, &reason, &confirmedExternal, &recorded, &admittedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return hostedSettlementUnavailable()
	} else if err != nil {
		return err
	}
	if revision < 3 || revision > throughRevision || reason != "trigger_recorded" && reason != "trigger_posted" && reason != "trigger_recovered" {
		return hostedSettlementUnavailable()
	}
	if confirmedExternal != a.ExternalID {
		return hostedSettlementUnavailable()
	}
	at, valid := attemptRecordedTime(recorded)
	admitted, admittedOK := attemptRecordedTime(admittedAt.String)
	created, createdOK := attemptRecordedTime(o.CreatedAt)
	current, currentOK := attemptRecordedTime(throughAt)
	if !admittedAt.Valid || !valid || !admittedOK || !createdOK || !currentOK || admitted.Before(created) || at.Before(admitted) || at.After(current) {
		return hostedSettlementUnavailable()
	}
	return nil
}

// An allowance reply belongs to its separate query, not to the ordinary
// review observation that qualified this continuation. Do not ignore malformed
// rows here; the full observation validator still checks the retained journal.
func latestHostedContinuationCapture(ctx context.Context, tx *sql.Tx, attempt string) (string, error) {
	var capture string
	err := tx.QueryRowContext(ctx, `SELECT capture_sha256 FROM review_hosted_observations
 WHERE attempt_id=? AND CASE WHEN json_valid(body_json) THEN json_extract(body_json,'$.input.kind') IS NOT 'allowance_query' ELSE 1 END
 ORDER BY position DESC LIMIT 1`, attempt).Scan(&capture)
	return capture, err
}

func validateHostedContinuationObservations(ctx context.Context, tx *sql.Tx, a Attempt, o Operation) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,project_id,attempt_id,operation_id,position,capture_sha256,capture_bytes,body_json FROM review_hosted_observations WHERE attempt_id=? ORDER BY position LIMIT 201`, a.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := int64(0)
	ordinary := false
	for rows.Next() {
		var id, project, attempt, operation, checksum, body string
		var position, bytes int64
		if err := rows.Scan(&id, &project, &attempt, &operation, &position, &checksum, &bytes, &body); err != nil {
			return err
		}
		count++
		if count > hostedObservationLimit || position != count || project != a.ProjectID || attempt != a.ID || operation != o.ID {
			return hostedSettlementUnavailable()
		}
		record, err := decodeHostedObservation(body, id, project, attempt, operation, position, checksum, bytes, a, o)
		if err != nil {
			return hostedSettlementUnavailable()
		}
		if err := hostedObservationQueryBinding(ctx, tx, a, o, record.Input); err != nil {
			var missing *core.Error
			if errors.Is(err, sql.ErrNoRows) || isWaitUnavailable(err) ||
				isStoredUnavailable(err, storedHostedObservation) || isStoredUnavailable(err, storedHostedQuery) ||
				errors.As(err, &missing) && missing.Code == "not_found" {
				return hostedSettlementUnavailable()
			}
			return err
		}
		ordinary = ordinary || record.Input.Kind == ""
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count == 0 || !ordinary {
		return hostedSettlementUnavailable()
	}
	return nil
}

// An untargeted selection has no pull identity until it creates its ordinary
// review.requested event. Before then, only an explicitly pinned selection
// can supersede a receipt; after then, the operation proves the actual pull.
func hostedContinuationSuperseded(ctx context.Context, tx *sql.Tx, c *hostedContinuation, pull int64) (bool, error) {
	var occupied bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE project_id=? AND channel='hosted' AND pull_number=? AND id<>? AND id<>? AND state IN('queued','preparing','posting','active','uncertain'))
OR EXISTS(SELECT 1 FROM review_execution_evidence WHERE attempt_id=?)
OR EXISTS(SELECT 1 FROM events e JOIN review_operations o ON o.id=e.resource_id AND o.project_id=e.project_id WHERE e.project_id=? AND e.sequence>? AND e.event_type='review.requested' AND o.channel='hosted' AND o.pull_number=? AND o.id<>? AND o.id<>?)
OR EXISTS(SELECT 1 FROM events e JOIN review_selections s ON s.id=e.resource_id AND s.project_id=e.project_id WHERE e.project_id=? AND e.sequence>? AND e.event_type='review.selection_requested' AND s.channel='hosted' AND s.id<>? AND NOT EXISTS(SELECT 1 FROM review_automatic_selections auto WHERE auto.project_id=s.project_id AND auto.selection_id=s.id) AND s.expected_pull_number=?)`, c.Project, pull, c.Operation, c.Child, c.Root, c.Project, c.Event, pull, c.Operation, c.Child, c.Project, c.Event, c.Selection, pull).Scan(&occupied)
	return occupied, err
}
