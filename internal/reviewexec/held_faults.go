package reviewexec

import (
	"strconv"
	"strings"
)

// normalStopReasons are held or failed review stops that are ordinary waits
// or outcomes of the PR's own state: provider limits and cooldowns, waiting
// on a parent or predecessor, a newer push or configuration, findings to fix,
// CI that is red, a lane closed or out of rounds on purpose, or a stop
// already alerted another way. Instance health
// treats every other stop that stays the newest for its PR lane as a
// controller fault, so a new reason alerts until it is listed here.
var normalStopReasons = []string{
	"allowance_exhausted", HostedReplyWaitReason, hostedCaptureAttentionHold,
	"provider_rate_limited", "provider_activity_rate_limited", "source_rate_limited",
	"preparation_source_refresh_provider_rate_limited", "preparation_source_resolution_provider_rate_limited",
	"routed_findings_pending", "review_evidence_pending", "source_obligations_pending", "source_not_finalized",
	"predecessor_unfinished", "predecessor_parent_moved", "predecessor_identity_changed", "predecessor_unavailable",
	"parent_moved", "parent_unavailable", "parent_identity_changed", "parent_ambiguous",
	"target_changed", "source_changed", "comparison_changed", "repository_changed", "default_base_changed",
	"hosted_continuation_changed", "hosted_continuation_superseded", "target_already_covered", "cli_partial_comparison_already_reviewed",
	"project_file_limit", "provider_review_active", "preparation_duplicate",
	"execution_binding_changed", "configuration_changed", "policy_changed", "capability_changed", "requester_revoked",
	"pull_draft", "private_unqualified", "cancelled", "ci_required_checks_failed", "ci_required_check_missing", "ci_merge_pending",
	"restore_reconciled", "synthetic_stop", "synthetic_isolation_hold", "fixture_stop",
	// Deliberate stops: a lane closed on purpose (owners close lanes on
	// non-front slices), rounds used up or full, and the other outcomes the
	// stopped-request notices also treat as quiet (stopped_notifications.go).
	"review_round_closed", "review_round_complete", "review_round_capacity", "review_round_changed",
	cliDraftWait, "cli_partial_settled", "target_merged", "target_closed", "target_superseded",
}

// FaultStopSQL matches a held or failed operation, aliased o, whose stop is
// not a normal wait. A reply-pending hold whose wait chain ended without a
// replacement is an owned condition instead (BlockedPulls), not a fault.
func FaultStopSQL(o string) string {
	quoted := make([]string, len(normalStopReasons))
	for i, reason := range normalStopReasons {
		quoted[i] = "'" + reason + "'"
	}
	// A transient hold still on its retry schedule is waiting, not stuck.
	retrying := unusedRetrySQL(o, o+".reason") + ` AND (SELECT count(*) FROM review_execution_attempts old
 JOIN review_execution_transitions t ON t.attempt_id=old.id AND t.revision=2 WHERE old.operation_id=` + o + `.id AND old.id<>` + o + `.attempt_id
 AND ` + unusedRetrySQL(o, "t.reason") + `)<` + strconv.Itoa(len(unusedPreparationRetrySchedule))
	// A lane its owner has closed expects no more reviews, so its last stop
	// waits on nobody; the same deliberate close normalStopReasons lists, seen
	// after the stop (11 Dec 2026, #140 closed while preparing).
	closedLane := `EXISTS(SELECT 1 FROM review_round_controls rc WHERE rc.project_id=` + o + `.project_id AND rc.pull_number=` + o + `.pull_number AND rc.channel=` + o + `.channel AND rc.closed=1)`
	// A Hosted cooldown waits on a timer: the allowance cooldown requeues
	// with one, and a chat cooldown stop retries once the account's chat
	// cooldown (at most an hour) has passed. One still held past that is a
	// cooldown with no timer, which stalled #3461 with no notice (12 Dec 2026).
	cooling := o + `.channel='hosted' AND ` + o + `.reason='` + hostedChatGateHold + `' AND julianday(` + o + `.updated_at)>julianday('now','-75 minutes')`
	return `(` + o + `.state IN ('held','failed') AND NOT (` + retrying + `) AND NOT (` + cooling + `) AND NOT ` + closedLane + ` AND ` + o + `.reason NOT IN (` + strings.Join(quoted, ",") + `))`
}
