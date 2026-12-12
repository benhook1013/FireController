package reviewexec

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// EnsurePolicySchema installs project policy storage independently of execution.
func EnsurePolicySchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "review_policy")
}
