package reviewexec

import (
	"context"
	"database/sql"
)

// frontSelection says whether automatic planning will actually pick a ready
// front. Source eligibility alone is not selection: automatic scheduling can be
// off for the lane, or an earlier automatic selection can already have consumed
// this exact PR state. Both leave the front ready but idle until a person
// requests a review or a digested fact changes. An empty result means another
// signal, such as a pending operation, already explains the lane.
func frontSelection(ctx context.Context, tx *sql.Tx, project, channel string, pull int64) (string, error) {
	var hasScheduling, hasSelections bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_scheduling'),EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_automatic_selections')`).Scan(&hasScheduling, &hasSelections); err != nil {
		return "", err
	}
	if !hasScheduling || !hasSelections {
		return "", nil
	}
	s, err := readScheduling(ctx, tx, project)
	if err != nil {
		return "", err
	}
	if channel == "cli" && !s.AutomaticCLI || channel == "hosted" && !s.AutomaticHosted {
		return "manual", nil
	}
	pending, err := automaticHostedPendingPullChannel(ctx, tx, project, pull, channel)
	if err != nil || pending {
		return "", err
	}
	basis, err := automaticPullBasisChannel(ctx, tx, project, pull, channel)
	if err != nil {
		return "", err
	}
	var seen bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE project_id=? AND pull_number=? AND pull_basis_sha256=?)`, project, pull, basis).Scan(&seen); err != nil {
		return "", err
	}
	if seen {
		return "retained", nil
	}
	return "automatic", nil
}
