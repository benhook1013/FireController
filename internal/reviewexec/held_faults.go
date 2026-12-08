package reviewexec

import (
	"strconv"
	"strings"
)

// normalStopReasons are held or failed review stops that are ordinary waits
// or outcomes of the PR's own state: provider limits and cooldowns, waiting
// on a parent or predecessor, a newer push or configuration, findings to fix,
// CI that is red, or a stop already alerted another way. Instance health
// treats every other stop that stays the newest for its PR lane as a
// controller fault, so a new reason alerts until it is listed here.
var normalStopReasons = []string{
	"allowance_exhausted", "hosted_allowance_cooldown", "hosted_chat_cooldown", HostedReplyWaitReason, hostedCaptureAttentionHold,
	"provider_rate_limited", "provider_activity_rate_limited", "source_rate_limited",
	"preparation_source_refresh_provider_rate_limited", "preparation_source_resolution_provider_rate_limited",
	"routed_findings_pending", "source_obligations_pending", "source_not_finalized",
	"predecessor_unfinished", "predecessor_parent_moved", "predecessor_identity_changed", "predecessor_unavailable",
	"parent_moved", "parent_unavailable", "parent_identity_changed", "parent_ambiguous",
	"target_changed", "source_changed", "comparison_changed", "repository_changed", "default_base_changed",
	"hosted_continuation_changed", "hosted_continuation_superseded", "target_already_covered", "cli_partial_comparison_already_reviewed",
	"project_file_limit", "provider_review_active", "preparation_duplicate",
	"execution_binding_changed", "configuration_changed", "policy_changed", "capability_changed", "requester_revoked",
	"pull_draft", "private_unqualified", "cancelled", "ci_required_checks_failed", "ci_required_check_missing", "ci_merge_pending",
	"restore_reconciled", "synthetic_stop", "synthetic_isolation_hold", "fixture_stop",
}

// FaultStopSQL matches a held or failed operation, aliased o, whose stop is
// not a normal wait. A reply-pending hold counts once its reply wait ended
// without a replacement request.
func FaultStopSQL(o string) string {
	quoted := make([]string, len(normalStopReasons))
	for i, reason := range normalStopReasons {
		quoted[i] = "'" + reason + "'"
	}
	// A failed quota check still on its retry schedule is waiting, not stuck.
	retrying := o + `.channel='cli' AND ` + o + `.reason IN ('` + cliAllowanceLookupHold + `','` + cliAllowanceTimeoutHold + `') AND (SELECT count(*) FROM review_execution_attempts old
 JOIN review_execution_transitions t ON t.attempt_id=old.id AND t.revision=2 WHERE old.operation_id=` + o + `.id AND old.id<>` + o + `.attempt_id
 AND t.reason IN ('` + cliAllowanceLookupHold + `','` + cliAllowanceTimeoutHold + `'))<` + strconv.Itoa(len(cliAllowanceRetrySchedule))
	return `(` + o + `.state IN ('held','failed') AND NOT (` + retrying + `) AND (` + o + `.reason NOT IN (` + strings.Join(quoted, ",") + `)
 OR ` + o + `.reason='` + HostedReplyWaitReason + `' AND EXISTS(SELECT 1 FROM review_hosted_reply_waits w WHERE w.operation_id=` + o + `.id AND w.state IN ('expired','replied') AND w.replacement_operation_id='')))`
}
