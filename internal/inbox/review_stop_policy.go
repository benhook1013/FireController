package inbox

// RoutineAutomaticReviewStop lists preflight and provider availability statuses
// that can represent one automatic review lane. Callers also verify that the
// request was automatic and never retained review evidence. Reasons that may
// represent a pending finding, capture, or follow-up stay operation-specific.
func RoutineAutomaticReviewStop(reason string) bool {
	switch reason {
	case "allowance_exhausted", "hosted_allowance_cooldown", "hosted_allowance_unproven", "hosted_chat_cooldown",
		"parent_moved", "project_file_limit", "provider_activity_rate_limited", "provider_rate_limited",
		"preparation_source_refresh_provider_rate_limited", "preparation_source_resolution_provider_rate_limited",
		"preparation_source_resolution_provider_transient", "preparation_source_resolution_overloaded", "source_fetch_timeout", "source_provider_unavailable", "source_rate_limited":
		return true
	default:
		return false
	}
}
