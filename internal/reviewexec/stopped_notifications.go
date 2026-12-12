package reviewexec

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func stoppedOperationNeedsNotice(state, reason string, interruptedPreparation bool) bool {
	if interruptedPreparation {
		return state == "cancelled" && reason == "supervisor_interrupted"
	}
	if state != "held" && state != "failed" && state != "rate_limited" {
		return false
	}
	// Waiting is determined by the operation state, never by a reason's
	// wording. A terminal allowance/provider refusal has no scheduled retry.
	switch reason {
	case cliDraftWait, "pull_draft", "target_already_covered", "review_round_closed", "review_round_complete", "review_round_capacity", "restore_reconciled", "cli_partial_settled", "cli_partial_comparison_already_reviewed", "hosted_capture_needs_attention", "target_merged", "target_closed", "target_superseded":
		return false
	}
	return true
}

// Only original operation identity and fixed historical wording enter notices.
// Preparation may have no admitted repository, so do not invent a GitHub link.
func publishStoppedOperationNotice(ctx context.Context, tx *sql.Tx, operation Operation, state, reason string, interruptedPreparation bool) error {
	if !stoppedOperationNeedsNotice(state, reason, interruptedPreparation) {
		return nil
	}
	channel := "CLI"
	if operation.Channel == "hosted" {
		channel = "Hosted"
	}
	description := "This review request stopped without a completed result."
	if state == "held" {
		description = "This review request stopped before review dispatch."
	}
	if interruptedPreparation {
		description = "Preparation was interrupted before review dispatch. The original preparation outcome is unavailable; this does not identify its cause."
	}
	body := fmt.Sprintf("%s review request stopped for PR #%d.\n%s\nOperation: %s\nRead the original operation and current PR state before acting. Acknowledge this notice once handled.", channel, operation.PullNumber, description, operation.ID)
	scope := core.Scope{ProjectID: operation.ProjectID, PrincipalID: operation.ActorID, WorkerID: operation.WorkerID}
	key := "review-stopped:" + operation.ID
	attention := inbox.Attention{
		PullNumber: operation.PullNumber, Lane: operation.Channel, Kind: inbox.AttentionStop, OperationID: operation.ID,
		CaptureDuplicate: operation.Channel == "hosted" && state == "failed" && reason == HostedFinishedIncompleteReason,
	}
	var automatic bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_selections s JOIN review_automatic_selections a ON a.project_id=s.project_id AND a.selection_id=s.id WHERE s.project_id=? AND s.operation_id=?)`, operation.ProjectID, operation.ID).Scan(&automatic); err != nil {
		return err
	}
	// A wait the controller rechecks by itself needs nothing from anyone yet:
	// a reply-pending hold keeps a durable recheck that files the follow-up
	// request (adopted from exactly these held operations), and an automatic
	// lane retries after a cooldown (a chat cooldown stop on its own since
	// 12 Dec 2026). If the reply wait runs out with no follow-up, or a cooldown
	// hold outlives any timer, instance health reports it as a fault stop.
	replyWait := operation.Channel == "hosted" && state == "held" && reason == HostedReplyWaitReason && operation.AttemptID != ""
	if replyWait || automatic && operation.Channel == "hosted" && state == "held" && (reason == "hosted_chat_cooldown" || reason == "hosted_allowance_cooldown") {
		return nil
	}
	if automatic {
		routine, err := routineAutomaticStop(ctx, tx, operation.ProjectID, operation.ID, operation.Channel, state, reason)
		if err != nil {
			return err
		}
		if routine {
			var evidence bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_execution_evidence WHERE project_id=? AND operation_id=?)`, operation.ProjectID, operation.ID).Scan(&evidence); err != nil {
				return err
			}
			if !evidence {
				attention.Kind = inbox.AttentionAutomaticStop
				inactive, err := inbox.VerifiedPullState(ctx, tx, operation.ProjectID, operation.PullNumber, "terminal")
				if err != nil {
					return err
				}
				attention.Inactive = inactive
			}
		}
		return reviews.PublishFollowerNotice(ctx, tx, scope, operation.PullNumber, key, body, attention)
	}
	if operation.WorkerID == "" {
		return nil
	}
	preference, err := reviews.ReadFollowing(ctx, tx, operation.ProjectID, operation.WorkerID, operation.PullNumber)
	if err != nil {
		return err
	}
	if preference.Mode != "auto" && preference.Mode != "follow" {
		return nil
	}
	_, err = inbox.PublishControllerAttention(ctx, tx, scope, key, operation.WorkerID, body, attention)
	return err
}

func routineAutomaticStop(ctx context.Context, tx *sql.Tx, project, operation, lane, state, reason string) (bool, error) {
	if inbox.RoutineAutomaticReviewStop(reason) {
		return true, nil
	}
	if !(lane == "cli" && state == "failed" && reason == "source_changed" ||
		lane == "hosted" && state == "held" && reason == "standing_baseline_unproven") {
		return false, nil
	}
	// A CLI attempt is marked active before the driver rechecks source and
	// starts the process. Only its pre-spawn source failure is `failed`;
	// a post-spawn source mismatch is `uncertain` with capture evidence. A
	// Hosted standing-baseline hold is before publishing any trigger intent.
	var exact bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM review_operations o
 JOIN review_execution_attempts a ON a.id=o.attempt_id AND a.project_id=o.project_id AND a.operation_id=o.id
 JOIN review_execution_transitions t ON t.attempt_id=a.id AND t.revision=a.revision
 WHERE o.project_id=?1 AND o.id=?2 AND o.channel=?3 AND o.state=?4 AND o.reason=?5
 AND a.state=o.state AND t.state=o.state AND t.reason=o.reason AND a.provider='coderabbit'
 AND NOT EXISTS(SELECT 1 FROM review_execution_attempts other WHERE other.operation_id=o.id AND
   (other.intent<>'' OR other.external_id<>'' OR EXISTS(SELECT 1 FROM review_activity_evidence activity WHERE activity.attempt_id=other.id)
    OR EXISTS(SELECT 1 FROM review_execution_transitions past WHERE past.attempt_id=other.id AND
     (past.external_id<>'' OR past.state IN ('posting','uncertain') OR (past.state='active' AND (?3<>'cli' OR other.id<>a.id))))))
 )`, project, operation, lane, state, reason).Scan(&exact)
	return exact, err
}

func (e *Engine) holdOperation(ctx context.Context, tx *sql.Tx, operation Operation, reason, at string) error {
	if err := holdOperation(ctx, tx, operation, reason, at); err != nil {
		return err
	}
	if e.publishQueue == nil {
		return nil
	}
	return publishStoppedOperationNotice(ctx, tx, operation, "held", reason, false)
}
