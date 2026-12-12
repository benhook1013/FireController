package reviewexec

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/fixturestore"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

func openHTTPFixtureStore(t *testing.T, dir string) *core.Store {
	t.Helper()
	return fixturestore.Open(t, dir, "reviewexec-http", reviews.EnsureSchema, EnsureSchema)
}

// attemptFixtureCopies captures committed synthetic rows before any case
// mutates them. Each case gets a private database and its own store and engine.
// Callers that use HTTP register their routes on the copy.
func attemptFixtureCopies(t *testing.T, seed *attemptFixture, options ...EngineOption) func(*testing.T) *attemptFixture {
	t.Helper()
	staging := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(staging, 0700); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(staging, "fixture.sqlite")
	if err := seed.store.Snapshot(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	database, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	admin, writer, reader, other := seed.admin, seed.writer, seed.reader, seed.other
	return func(t *testing.T) *attemptFixture {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "private")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "firecontroller.sqlite"), database, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bootstrap-admin.token"), []byte(admin+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		store, err := core.Open(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return attemptFixtureFromHTTP(t, &httpFixture{store: store, admin: admin, writer: writer, reader: reader, other: other}, options...)
	}
}
