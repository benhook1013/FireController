package reviews

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// EnsureSchema checks the reviews read-model schema during startup.
// Request handlers never perform DDL.
func EnsureSchema(ctx context.Context, store *core.Store) error {
	if err := store.EnsureSchema(ctx, "reviews"); err != nil {
		return err
	}
	if err := store.EnsureSchema(ctx, ActivityIndexDomain); err != nil {
		return err
	}
	if err := store.EnsureSchema(ctx, "review_retention_indexes"); err != nil {
		return err
	}
	if err := store.EnsureSchema(ctx, "review_hosted_request_times"); err != nil {
		return err
	}
	return EnsureNotificationSchema(ctx, store)
}
