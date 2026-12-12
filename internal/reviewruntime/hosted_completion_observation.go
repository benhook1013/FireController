package reviewruntime

import (
	"context"
	"reflect"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// Compare only with the latest post-trigger source, never an allowance baseline
// or an older matching observation. Provider timestamps, bodies, identities and
// collection completeness remain significant; only local collection times vary.
// Reusing the exact original record preserves its honest original observation
// time rather than manufacturing a new raw capture with rewritten timestamps.
func reuseHostedCompletionObservation(ctx context.Context, captures *HostedCaptureStore, attempt reviewexec.Attempt, observations []reviewexec.HostedObservation, current HostedCaptureRecord) (HostedCaptureRecord, error) {
	if !validHostedCapture(attempt.ID, current) {
		return current, captureError("validation_failed")
	}
	if len(observations) == 0 || observations[len(observations)-1].Input.Kind != "" {
		return current, nil
	}
	in := observations[len(observations)-1].Input
	previous, err := captures.Read(ctx, attempt.ID, CaptureReference{ID: in.CaptureID, SHA256: in.CaptureSHA256, Bytes: in.CaptureBytes})
	if err != nil {
		return current, err
	}
	if in.StartedAt != previous.StartedAt.Format(time.RFC3339Nano) || in.FinishedAt != previous.FinishedAt.Format(time.RFC3339Nano) || in.ObservedAt != previous.Snapshot.ObservedAt.Format(time.RFC3339Nano) {
		return current, captureError("capture_unavailable")
	}
	left, right := previous, current
	left.StartedAt, left.FinishedAt, left.Snapshot.ObservedAt = time.Time{}, time.Time{}, time.Time{}
	right.StartedAt, right.FinishedAt, right.Snapshot.ObservedAt = time.Time{}, time.Time{}, time.Time{}
	if reflect.DeepEqual(left, right) && !hostedSettledSinceCapture(previous, current) {
		return previous, nil
	}
	return current, nil
}

// hostedSettledSinceCapture reports identical source that now proves more
// than its first capture did: a standing summary without a command reply
// proves a clean run only once it has stayed unchanged for the settle time,
// and the reused capture's own observation time can never show that. This
// keeps at most one more capture per provider edit.
func hostedSettledSinceCapture(previous, current HostedCaptureRecord) bool {
	var latest time.Time
	for _, comment := range current.Snapshot.IssueComments {
		if comment.UpdatedAt.After(latest) {
			latest = comment.UpdatedAt
		}
	}
	settle := reviewprovider.HostedStandingSettle
	return !latest.IsZero() && previous.Snapshot.ObservedAt.Sub(latest) < settle && current.Snapshot.ObservedAt.Sub(latest) >= settle
}
