package fixturestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestTemplateCopiesKeepSchemaAndSeparateState(t *testing.T) {
	root := t.TempDir()
	install := func(ctx context.Context, s *core.Store) error {
		return s.EnsureSchema(ctx, "fixture_test", []string{"CREATE TABLE fixture_test_value (value TEXT NOT NULL)"})
	}
	a := Open(t, filepath.Join(root, "a"), t.Name(), install)
	b := Open(t, filepath.Join(root, "b"), t.Name(), install)
	if _, err := a.DB().Exec("INSERT INTO fixture_test_value VALUES ('first fixture only')"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := b.DB().QueryRow("SELECT count(*) FROM fixture_test_value").Scan(&count); err != nil || count != 0 {
		t.Fatalf("second fixture changed: rows=%d, err=%v", count, err)
	}
	read := func(dir string) string {
		t.Helper()
		bytes, err := os.ReadFile(filepath.Join(root, dir, "bootstrap-admin.token"))
		if err != nil {
			t.Fatal(err)
		}
		return string(bytes)
	}
	tokenA, tokenB := read("a"), read("b")
	if tokenA == tokenB {
		t.Fatal("fixture bootstrap identities are not isolated")
	}
	for _, key := range []string{"instance_id", "signing_key"} {
		readValue := func(store *core.Store) string {
			t.Helper()
			var value string
			if err := store.DB().QueryRow("SELECT value FROM metadata WHERE key=?", key).Scan(&value); err != nil || value == "" {
				t.Fatalf("fixture metadata missing: %s, %v", key, err)
			}
			return value
		}
		if readValue(a) == readValue(b) {
			t.Fatalf("fixture stores share %s", key)
		}
	}
	for _, pair := range []struct {
		store *core.Store
		token string
	}{{a, tokenA}, {b, tokenB}} {
		want := sha256.Sum256([]byte(strings.TrimSuffix(pair.token, "\n")))
		var got string
		if err := pair.store.DB().QueryRow("SELECT token_sha256 FROM credentials WHERE is_admin=1").Scan(&got); err != nil || got != hex.EncodeToString(want[:]) {
			t.Fatalf("fixture bootstrap digest does not match its administrator: %v", err)
		}
	}
}
