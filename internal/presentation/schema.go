// Package presentation owns provider-free project appearance and immutable history.
package presentation

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "project_presentation")
}
