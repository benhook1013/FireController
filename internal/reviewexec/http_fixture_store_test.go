package reviewexec

import (
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/fixturestore"
	"github.com/benhook1013/FireController/internal/reviews"
)

func openHTTPFixtureStore(t *testing.T, dir string) *core.Store {
	t.Helper()
	return fixturestore.Open(t, dir, "reviewexec-http", reviews.EnsureSchema, EnsureSchema)
}
