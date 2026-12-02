package fixturestore

import (
	"context"
	"os"
	"path/filepath"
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
	if read("a") == read("b") {
		t.Fatal("fixture bootstrap identities are not isolated")
	}
}
