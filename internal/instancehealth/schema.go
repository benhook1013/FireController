// Package instancehealth records instance-level problems (backups, restarts,
// stuck review operations, disk, memory and restore proof), tells the
// configured operator workers through the Controller inbox and pushes critical
// issues to a private ntfy topic. The issue table records only that a problem
// is open and who was told; the facts stay in their own stores.
package instancehealth

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const Domain = "instance_health"

func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, Domain)
}
