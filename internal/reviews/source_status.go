package reviews

import (
	"context"
	"database/sql"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

// SourceStatus is a trusted, comparison-bound provider observation, not a
// readiness verdict or permission to request a review. Unknown is explicit.
type SourceStatus struct {
	Pull PullInput
	// VerifiedRepository is the same-read provider identity for terminal notice links.
	// Without a matching verified name, this status still updates display.
	VerifiedRepository reviewprovider.Repository
	// Empty CIState means this poll did not collect CI. The publisher retains
	// it only for an unchanged comparison; explicit unknown clears old credit.
	CIState string
	// Empty Mergeability means it was not collected by this observation; the
	// publisher retains it only for an unchanged comparison, like empty CIState.
	Mergeability     string
	MergeStateStatus string
}

// PublishSourceStatus shares source metadata's pre-I/O CAS, evidence retention
// and public publication boundary. The ordinary metadata API still refuses
// caller-supplied CI and mergeability; only this internal path can replace them.
func PublishSourceStatus(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID int64, pins map[int64]SourceMetadataPin, observations []SourceStatus) (SourcePublication, error) {
	return publishSourceStatuses(ctx, tx, scope, repositoryID, pins, observations, nil, false)
}

// PublishVerifiedSourceStatuses records one bounded batch using the same
// provider terminal-event identity as the lifecycle observer. Missing proof
// still permits display publication, but not a terminal notice.
func PublishVerifiedSourceStatuses(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID int64, pins map[int64]SourceMetadataPin, observations []SourceStatus, terminalTimes map[int64]string) (SourcePublication, error) {
	return publishSourceStatuses(ctx, tx, scope, repositoryID, pins, observations, terminalTimes, true)
}

func publishSourceStatuses(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID int64, pins map[int64]SourceMetadataPin, observations []SourceStatus, terminalTimes map[int64]string, verified bool) (SourcePublication, error) {
	if len(observations) > maxQueuePulls {
		return SourcePublication{}, validationError("Select bounded source observations.")
	}
	pulls := make([]PullInput, 0, len(observations))
	statuses := make(map[int64]SourceStatus, len(observations))
	var providerTimes map[int64]string
	if verified {
		providerTimes = make(map[int64]string, len(observations))
	}
	for _, observation := range observations {
		if !oneOf(observation.CIState, "", "unknown", "pending", "success", "failure", "not_required") || !oneOf(observation.Mergeability, "", "unknown", "mergeable", "conflicting") || !oneOf(observation.MergeStateStatus, "", "BEHIND", "BLOCKED", "CLEAN", "DIRTY", "DRAFT", "HAS_HOOKS", "UNKNOWN", "UNSTABLE") {
			return SourcePublication{}, validationError("Source status contains an unsupported observation.")
		}
		pulls = append(pulls, observation.Pull)
		statuses[observation.Pull.Number] = observation
		if verified {
			providerTimes[observation.Pull.Number] = terminalTimes[observation.Pull.Number]
		}
	}
	return publishSourceMetadataWithTerminal(ctx, tx, scope, repositoryID, pins, pulls, statuses, providerTimes)
}
