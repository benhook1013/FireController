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
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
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
	// Copy only the main file, so first verify every committed WAL frame
	// has been checkpointed. Close alone does not report checkpoint failure.
	if err == nil {
		var busy, frames, copied int
		err = store.DB().QueryRowContext(ctx, "PRAGMA wal_checkpoint(FULL)").Scan(&busy, &frames, &copied)
		if err == nil && (busy != 0 || frames < 0 || frames != copied) {
			err = fmt.Errorf("fixture template checkpoint incomplete: busy=%d frames=%d copied=%d", busy, frames, copied)
		}
	}
	if err = errors.Join(err, store.Close()); err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(dir, "firecontroller.sqlite"))
}

func writeNewFixtureFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

// ExistingDatabaseURI addresses a fixture database that has already been
// created. Use the same absolute, escaped file path convention as core.Open.
func ExistingDatabaseURI(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	absolute = filepath.ToSlash(absolute)
	if !strings.HasPrefix(absolute, "/") {
		absolute = "/" + absolute
	}
	u := url.URL{Scheme: "file", Path: absolute, RawQuery: "mode=rw"}
	return u.String(), nil
}

func initializeFixtureIdentity(db *sql.DB, instance, signing, credential, principal, tokenHash string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	requireRows := func(result sql.Result, err error, want int64) error {
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != want {
			return fmt.Errorf("fixture template identity: updated %d rows, expected %d", n, want)
		}
		return nil
	}
	result, err := tx.Exec(`UPDATE metadata SET value=CASE key WHEN 'instance_id' THEN ? ELSE ? END WHERE key IN ('instance_id','signing_key')`, instance, signing)
	if err = requireRows(result, err, 2); err != nil {
		return err
	}
	var admins int
	if err := tx.QueryRow(`SELECT count(*) FROM credentials WHERE is_admin=1`).Scan(&admins); err != nil {
		return err
	}
	if admins != 1 {
		return fmt.Errorf("fixture template identity: expected one bootstrap administrator, found %d", admins)
	}
	result, err = tx.Exec(`UPDATE credentials SET id=?,principal_id=?,token_sha256=? WHERE is_admin=1 AND revoked=0`, credential, principal, tokenHash)
	if err = requireRows(result, err, 1); err != nil {
		return err
	}
	return tx.Commit()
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
	if err := writeNewFixtureFile(path, tmpl.bytes); err != nil {
		t.Fatal("create fresh fixture database:", err)
	}
	token := core.NewID("fc_admin")
	tokenHash := sha256.Sum256([]byte(token))
	signingKey := sha256.Sum256([]byte(core.NewID("fixture_signing")))
	dsn, err := ExistingDatabaseURI(path)
	if err != nil {
		t.Fatal("resolve copied fixture database:", err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	err = initializeFixtureIdentity(db, core.NewID("instance"), hex.EncodeToString(signingKey[:]),
		core.NewID("credential"), core.NewID("principal"), hex.EncodeToString(tokenHash[:]))
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal("initialize fixture identity:", err)
	}
	if err := writeNewFixtureFile(filepath.Join(dir, "bootstrap-admin.token"), []byte(token+"\n")); err != nil {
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
