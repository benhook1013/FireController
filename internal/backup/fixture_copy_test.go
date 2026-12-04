package backup

import (
	"os"
	"path/filepath"
	"testing"
)

// copyFixtureTree gives a test its own private copy of a closed fixture
// directory, so one expensive fixture can serve several independent cases.
func copyFixtureTree(t *testing.T, from string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), filepath.Base(from))
	err := filepath.WalkDir(from, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("fixture %s is not a regular file", rel)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, body, info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
	return to
}

// bundleCopy gives a case its own copy of a completed bundle to damage.
func bundleCopy(t *testing.T, s Summary) Summary {
	t.Helper()
	s.Path = copyFixtureTree(t, s.Path)
	return s
}
