package backup

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// EnsureManagedSchema installs only local operator scheduling facts. These rows
// neither authorize provider work nor participate in worker events or receipts.
func EnsureManagedSchema(ctx context.Context, store *core.Store) error {
	if ctx == nil || store == nil {
		return unavailable()
	}
	if err := store.EnsureSchema(ctx, "managed_backups"); err != nil {
		return err
	}
	// A protected copy proven missing or corrupt leaves the keeper set so a
	// fresh copy can replace it. Its row stays retained for older binaries,
	// which then fall back to stopping growth; its bytes are never deleted.
	if err := store.EnsureSchema(ctx, managedUnusableDomain); err != nil {
		return err
	}
	return store.EnsureSchema(ctx, "managed_backup_publications")
}

const managedUnusableDomain = "managed_backup_unusable"
