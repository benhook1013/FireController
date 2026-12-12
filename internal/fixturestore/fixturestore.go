// Package fixturestore opens test stores from a schema built once per test
// process. Replaying every historical migration for every fixture dominated
// the race suite: under the race detector a fresh review schema costs seconds,
// while copying the finished database file costs milliseconds.
//
// Only tests import this package. Tests of migrations, bootstrap or schema
// compatibility must keep opening fresh stores with core.Open.
package fixturestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// Ensure installs one domain schema, such as reviews.EnsureSchema.
type Ensure func(context.Context, *core.Store) error

type template struct {
	once  sync.Once
	bytes []byte
	err   error
}

var templates sync.Map

func build(ensures []Ensure) ([]byte, error) {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "firecontroller-test-schema-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	store, err := core.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	for _, ensure := range ensures {
		if err == nil {
			err = ensure(ctx, store)
		}
	}
	// Close checkpoints the write-ahead log into the main database file.
	if err = errors.Join(err, store.Close()); err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(dir, "firecontroller.sqlite"))
}

// Open creates dir and opens a store whose schema matches running ensures,
// in order, on a fresh store. key names that ensure list: callers that pass
// the same key must pass the same list. Every store gets its own instance,
// signing and bootstrap administrator identities, and dir holds its own
// bootstrap-admin.token as after a fresh core.Open.
func Open(t testing.TB, dir, key string, ensures ...Ensure) *core.Store {
	t.Helper()
	value, _ := templates.LoadOrStore(key, &template{})
	tmpl := value.(*template)
	tmpl.once.Do(func() { tmpl.bytes, tmpl.err = build(ensures) })
	if tmpl.err != nil {
		t.Fatal("build fixture schema:", tmpl.err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "firecontroller.sqlite")
	if err := os.WriteFile(path, tmpl.bytes, 0600); err != nil {
		t.Fatal(err)
	}
	token := core.NewID("fc_admin")
	tokenHash := sha256.Sum256([]byte(token))
	signingKey := sha256.Sum256([]byte(core.NewID("fixture_signing")))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`UPDATE metadata SET value=CASE key WHEN 'instance_id' THEN ? ELSE ? END WHERE key IN ('instance_id','signing_key')`,
		core.NewID("instance"), hex.EncodeToString(signingKey[:]))
	if err == nil {
		_, err = db.Exec(`UPDATE credentials SET id=?,principal_id=?,token_sha256=? WHERE is_admin=1`,
			core.NewID("credential"), core.NewID("principal"), hex.EncodeToString(tokenHash[:]))
	}
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal("initialize fixture identity:", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bootstrap-admin.token"), []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := core.Open(t.Context(), dir)
	if err != nil {
		t.Fatal("open fixture store:", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// The copied schema is current, so these only run the cheap compatibility
	// checks.
	for _, ensure := range ensures {
		if err := ensure(t.Context(), store); err != nil {
			t.Fatal("verify fixture schema:", err)
		}
	}
	return store
}
