//go:build unix

package offsite

import (
	"os"
	"path/filepath"
	"testing"
)

// A cleanup that cannot remove some contents keeps the ownership marker, so
// the next run can still reclaim the workspace once the contents are fixed.
func TestRemoveWorkspaceKeepsMarkerUntilContentsAreGone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Join(t.TempDir(), "work")
	stuck := filepath.Join(dir, "verify-1")
	if os.MkdirAll(stuck, 0700) != nil || os.WriteFile(filepath.Join(dir, ".owner"), []byte("owner"), 0600) != nil || os.WriteFile(filepath.Join(stuck, "part"), []byte("x"), 0600) != nil || os.Chmod(stuck, 0500) != nil {
		t.Fatal("fixture")
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0700) })
	if removeWorkspace(dir) == nil {
		t.Fatal("cleanup reported success with contents left")
	}
	if _, err := os.Lstat(filepath.Join(dir, ".owner")); err != nil {
		t.Fatal("marker lost before contents were removed", err)
	}
	if os.Chmod(stuck, 0700) != nil || removeWorkspace(dir) != nil {
		t.Fatal("fixed workspace not removed")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("workspace remains", err)
	}
	if removeWorkspace(dir) != nil {
		t.Fatal("missing workspace is already clean")
	}
}
