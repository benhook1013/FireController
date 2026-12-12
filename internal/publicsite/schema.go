package publicsite

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "public_site")
}
