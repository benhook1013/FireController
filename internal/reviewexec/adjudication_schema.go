package reviewexec

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// EnsureAdjudicationSchema installs the disposition ledger at startup.
func EnsureAdjudicationSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "review_adjudication")
}
