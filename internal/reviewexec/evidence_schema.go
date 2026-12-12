package reviewexec

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// EnsureEvidenceSchema installs the private immutable capture ledger at startup.
func EnsureEvidenceSchema(ctx context.Context, store *core.Store) error {
	if err := store.EnsureSchema(ctx, "review_evidence"); err != nil {
		return err
	}
	return store.EnsureSchema(ctx, "review_hosted_submission_evidence")
}

const HostedSubmissionEvidenceTableSQL = `CREATE TABLE review_hosted_submission_evidence(attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),project_id TEXT NOT NULL REFERENCES projects(id),head_sha TEXT NOT NULL CHECK(length(head_sha)=40),trigger_id TEXT NOT NULL CHECK(length(trigger_id) BETWEEN 1 AND 19),submitted_at TEXT NOT NULL CHECK(length(submitted_at) BETWEEN 20 AND 30),observed_at TEXT NOT NULL CHECK(length(observed_at) BETWEEN 20 AND 30))`
