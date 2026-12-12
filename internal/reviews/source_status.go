package reviews

import (
	"context"
	"database/sql"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// SourceStatus is a trusted, comparison-bound provider observation, not a
// readiness verdict or permission to request a review. Unknown is explicit.
type SourceStatus struct {
	Pull PullInput
	// Empty CIState means this poll did not collect CI. The publisher retains
	// it only for an unchanged comparison; explicit unknown clears old credit.
	CIState string
	// Empty Mergeability means it was not collected by this observation; the
	// publisher retains it only for an unchanged comparison, like empty CIState.
	Mergeability     string
	MergeStateStatus string
	// AutoMerge is the observed auto-merge request; nil means none is enabled.
	// It replaces the retained request only when AutoMergeObserved is set:
	// selection publishes PR facts from reads that do not carry it, and
	// clearing on those wiped armed PRs after a restart (12 Dec 2026).
	AutoMerge         *PullAutoMerge
	AutoMergeObserved bool
}

// PublishSourceStatus shares source metadata's pre-I/O CAS, evidence retention
// and public publication boundary. The ordinary metadata API still refuses
// caller-supplied CI and mergeability; only this internal path can replace them.
func PublishSourceStatus(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID int64, pins map[int64]SourceMetadataPin, observations []SourceStatus) (SourcePublication, error) {
	pulls := make([]PullInput, 0, len(observations))
	statuses := make(map[int64]SourceStatus, len(observations))
	for _, observation := range observations {
		if !oneOf(observation.CIState, "", "unknown", "pending", "success", "failure", "not_required") || !oneOf(observation.Mergeability, "", "unknown", "mergeable", "conflicting") || !oneOf(observation.MergeStateStatus, "", "BEHIND", "BLOCKED", "CLEAN", "DIRTY", "DRAFT", "HAS_HOOKS", "UNKNOWN", "UNSTABLE") {
			return SourcePublication{}, validationError("Source status contains an unsupported observation.")
		}
		pulls = append(pulls, observation.Pull)
		statuses[observation.Pull.Number] = observation
	}
	return publishSourceMetadata(ctx, tx, scope, repositoryID, pins, pulls, statuses)
}
