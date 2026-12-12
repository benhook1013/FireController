package reviews

// historyPullFactsRecord is the stored pull version. In-memory pull bodies
// carry one more slot, delivery_selected: whether the PR is a member of the
// snapshot's queue (report-only PRs are not). It is never stored.
var historyPullFactsRecord = historyRecordSpec{
	versions: "review_pull_versions", memberships: "review_pull_memberships", current: "review_current_pulls",
	keys: []string{"number"}, placement: []string{"position"},
	body: []string{"title", "state", "head_sha", "base_ref", "base_sha", "ci_state", "mergeability", "complete", "run_count", "attempt_count", "recent_runs_json", "latest_attempts_json", "metadata_json"},
}

var historyPullRecord = func() historyRecordSpec {
	spec := historyPullFactsRecord
	spec.body = append(append([]string{}, spec.body...), "delivery_selected")
	return spec
}()

var historyRunRecord = historyRecordSpec{
	versions: "review_run_versions", memberships: "review_run_memberships", current: "review_current_runs",
	keys: []string{"id"}, placement: []string{"pull_number", "run_order"},
	body: []string{"pull_number", "source", "source_run_id", "channel", "head_sha", "reviewer", "scope", "outcome", "attributable", "complete", "started_at", "finished_at", "found", "accepted", "routed", "finalized", "fixed", "coverage_limits_json"},
}

var historyAttemptRecordV7 = historyRecordSpec{
	versions: "review_attempt_versions", memberships: "review_attempt_memberships", current: "review_current_attempts",
	keys: []string{"source", "source_attempt_id"}, placement: []string{"pull_number", "position"},
	body: []string{"pull_number", "channel", "head_sha", "state", "started_at", "finished_at", "duration_seconds", "source_run_id", "trigger_id", "provider_review_id"},
}

var historyAttemptRecord = func() historyRecordSpec {
	spec := historyAttemptRecordV7
	spec.body = append(append([]string{}, spec.body...), "reason")
	return spec
}()

var historyRetiredRecord = historyRecordSpec{
	versions: "review_retired_versions", memberships: "review_retired_memberships", current: "review_current_retired",
	keys: []string{"number"}, placement: []string{"position"}, body: []string{"reason"},
}
