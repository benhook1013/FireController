// Package tracking implements project-scoped milestones, work items and typed
// item links. It is generic: callers choose keys, labels and link targets, and
// FireController never reads repository files to populate it.
package tracking

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// Domain is the schema domain recorded in the store and checked by backups.
const Domain = "project_tracking"

// EnsureSchema runs during exclusive startup, after the core project schema.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, Domain)
}
