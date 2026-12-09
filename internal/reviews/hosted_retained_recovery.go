package reviews

import (
	"context"
	"database/sql"
	"errors"

	"github.com/benhook1013/FireController/internal/core"
)

type retainedHostedRecoveryKey struct{}
type retainedHostedRecovery struct{ project, attempt, evidence string }

// PublishRecoveredHostedAttempt is only for the trusted journal's atomic,
// audited retained-source repair. The journal must already have validated the
// incomplete release and published the original complete native evidence.
// Import and ordinary publication never receive this narrowly scoped token.
func PublishRecoveredHostedAttempt(ctx context.Context, tx *sql.Tx, scope core.Scope, p NativePublication) (Receipt, error) {
	if p.Attempt == nil || p.Run != nil || p.ExternalHostedSourceID != "" || p.Attempt.Channel != "hosted" || p.Attempt.State != "completed" || p.Attempt.SourceRunID == "" || p.Attempt.Reason != "" {
		return Receipt{}, validationError("Publish only the recovered original Hosted attempt with its native evidence.")
	}
	// A recovery may replace only an existing failed projection. Read the latest
	// retained version for this identity in the same writer transaction; an older
	// failed version must not authorize a new publication over its successor.
	var number int64
	var channel, state, reason, run string
	err := tx.QueryRowContext(ctx, `SELECT pull_number,channel,state,reason,source_run_id
 FROM review_attempt_versions WHERE project_id=? AND source=? AND source_attempt_id=? ORDER BY version_revision DESC LIMIT 1`, scope.ProjectID, nativeSource, p.Attempt.SourceAttemptID).Scan(&number, &channel, &state, &reason, &run)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, err
	}
	if err != nil || number != p.Pull.Number || channel != "hosted" || state != "failed" || reason != "hosted_finished_incomplete" || run != "" {
		return Receipt{}, core.Fail("observation_conflict", "Hosted recovery requires the original failed attempt for this PR.", 409)
	}

	token := retainedHostedRecovery{scope.ProjectID, p.Attempt.SourceAttemptID, p.Attempt.SourceRunID}
	return PublishNative(context.WithValue(ctx, retainedHostedRecoveryKey{}, token), tx, scope, p)
}
func matchesRetainedHostedRecovery(ctx context.Context, project string, attempt Attempt) bool {
	token, ok := ctx.Value(retainedHostedRecoveryKey{}).(retainedHostedRecovery)
	return ok && token.project == project && token.attempt == attempt.SourceAttemptID &&
		token.evidence != "" && token.evidence == attempt.SourceRunID &&
		attempt.Channel == "hosted" && attempt.State == "completed" && attempt.Reason == ""
}

func allowsRetainedHostedRecovery(ctx context.Context, project, source, oldState, oldReason, oldRun string, attempt Attempt) bool {
	return source == nativeSource && oldState == "failed" && oldReason == "hosted_finished_incomplete" && oldRun == "" &&
		matchesRetainedHostedRecovery(ctx, project, attempt)
}
