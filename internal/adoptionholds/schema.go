// Package adoptionholds retains source obligations without native review credit.
package adoptionholds

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func EnsureSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, "review_adoption_obligations")
}
