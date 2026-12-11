package instancehealth

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"
)

const (
	reviewIdleKind     = "review_blocked"
	reviewIdleAfter    = time.Hour
	reviewIdleCIReason = "address failing required CI"
)

// reviewIdleFacts must come from a complete, bounded read of authoritative
// review obligations and an exact owner/PR activity watermark. Transport
// contact, provider polling, and absent or ambiguous attribution are not work.
type reviewIdleFacts struct {
	known                                         bool
	project, projectName, head, owner             string
	repository, pull                              int64
	paused, draft, closed                         bool
	undecided, missingFix, incomingDebt           bool
	currentRequiredCIFailed                       bool
	actionableSince, ownerWorkAt, ownerAssignedAt time.Time
}

// reviewIdleObservation is deliberately not a detector: callers must establish
// the owning scope, eligibility baseline, and activity before invoking it.
// A false evaluated result says to keep an existing issue until facts are
// known; an evaluated nil result says this episode no longer warrants a notice.
func reviewIdleObservation(now time.Time, f reviewIdleFacts) (problem *observation, evaluated bool) {
	if !f.known || f.project == "" || f.repository <= 0 || f.pull <= 0 || len(f.head) != 40 {
		return nil, false
	}
	debt := f.undecided || f.missingFix || f.incomingDebt
	if f.paused || ((f.draft || f.closed) && !debt) ||
		(!debt && !f.currentRequiredCIFailed) {
		return nil, true
	}
	if f.actionableSince.IsZero() || f.actionableSince.After(now) || f.ownerWorkAt.After(now) || f.ownerAssignedAt.After(now) {
		return nil, false
	}
	since := f.actionableSince
	if f.ownerAssignedAt.After(since) {
		since = f.ownerAssignedAt
	}
	if f.ownerWorkAt.After(since) {
		since = f.ownerWorkAt
	}
	if now.Sub(since) < reviewIdleAfter {
		return nil, true
	}

	var reasons []string
	if f.undecided {
		reasons = append(reasons, "decide findings")
	}
	if f.missingFix {
		reasons = append(reasons, "record outstanding fixes")
	}
	if f.incomingDebt {
		reasons = append(reasons, "handle incoming findings")
	}
	if f.currentRequiredCIFailed && !f.draft && !f.closed {
		reasons = append(reasons, reviewIdleCIReason)
	}
	name := f.projectName
	if name == "" {
		name = f.project
	}
	if f.owner == "" {
		// Nobody to remind: an unowned row goes straight to the stuck work
		// line and is never a notice, health issue or push. Its subject
		// carries the project because unowned rows have no project_id.
		return &observation{
			kind: reviewIdleKind, subject: fmt.Sprintf("%s%s #%d %s", reviewUnownedPrefix, f.project, f.pull, f.head),
			severity: "warning",
			detail:   fmt.Sprintf("%s PR #%d at %s needs attention and has no review owner: %s.", short(name, 120), f.pull, f.head[:12], strings.Join(reasons, "; ")),
		}, true
	}
	// Bind the full head and owner without exceeding the health subject limit.
	digest := sha256.Sum256(fmt.Appendf(nil, "%q:%d:%d:%q:%q", f.project, f.repository, f.pull, f.head, f.owner))
	return &observation{
		kind: reviewIdleKind, subject: fmt.Sprintf("owner-idle PR #%d %s %x", f.pull, f.head, digest),
		severity: "warning", project: f.project, recipient: f.owner,
		detail: fmt.Sprintf("%s PR #%d at %s still needs attention: %s.", short(name, 120), f.pull, f.head[:12], strings.Join(reasons, "; ")),
	}, true
}
