package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"github.com/benhook1013/FireController/internal/core"
)

// A validated source frame is invariant inside one planning transaction. The
// memo is scoped to that plan, never stored on Engine or reused by its writer.
type automaticFrameKey struct{}
type automaticFrameSnapshot struct {
	project, channel string
	byNumber         map[int64]frontPull
	found            bool
	err              error
}

func indexAutomaticDependencyFrame(frame frontFrame) map[int64]frontPull {
	byNumber := make(map[int64]frontPull, len(frame.prefix))
	for _, p := range frame.prefix {
		byNumber[p.Number] = p
	}
	return byNumber
}

func automaticDependencyFrame(ctx context.Context, tx *sql.Tx, project, channel string) (map[int64]frontPull, bool, error) {
	if memo, ok := ctx.Value(automaticFrameKey{}).(automaticFrameSnapshot); ok && memo.project == project && memo.channel == channel {
		return memo.byNumber, memo.found, memo.err
	}
	frame, found, err := readFrontFrame(ctx, tx, project, channel)
	if err != nil || !found {
		return nil, found, err
	}
	return indexAutomaticDependencyFrame(frame), true, nil
}

// Automatic planning reads local retained state, not GitHub. In particular,
// overloaded can mean a local deadline OR contention; do not invent a provider
// failure or claim which local cause was discarded by storage normalization.
func automaticPlanErrorReason(err error) string {
	if automaticProjectRefused(err) {
		return "local_planning_state_invalid"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "local_planning_deadline"
	}
	if errors.Is(err, context.Canceled) {
		return "local_planning_cancelled"
	}
	var failure *core.Error
	if errors.As(err, &failure) {
		switch failure.Code {
		case "overloaded":
			return "local_planning_overloaded"
		case "storage_unavailable":
			return "local_planning_storage_unavailable"
		case "automation_authorization_changed", "forbidden":
			return "local_planning_authorization_changed"
		}
	}
	return "local_planning_failed"
}
