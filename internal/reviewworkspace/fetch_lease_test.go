//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows

package reviewworkspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestFetchScratchLeaseExcludesOtherManagersAndRetainsIdentity(t *testing.T) {
	dir := t.TempDir()
	lease, err := lockFetchScratch(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	identity, err := lease.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockFetchScratch(t.Context(), dir); !errors.Is(err, errMaterialize) || !errors.Is(err, errFetchScratchLeaseBusy) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("independent opener acquired an owned quarantine: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := lockFetchScratch(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	current, err := next.Stat()
	if err != nil || !os.SameFile(identity, current) {
		t.Fatalf("reacquisition did not retain original file identity: %v", err)
	}
	scratch := filepath.Join(dir, "fetch-finished")
	nested := filepath.Join(scratch, "scratch.git", "refs", "heads", "feature")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 70 {
		if err := os.WriteFile(filepath.Join(nested, fmt.Sprint(i)), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Normal bare Git layout includes nested refs in addition to pack files.
	pack := filepath.Join(scratch, "scratch.git", "objects", "pack")
	if err := os.MkdirAll(pack, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pack, "pack-fixture.idx"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanFetchScratchFixture(t, dir, func(path string) error {
		return removeFetchScratch(t.Context(), path)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("complete scratch cleanup left the finished tree: %v", err)
	}
	retained, err := os.Lstat(filepath.Join(dir, fetchScratchLeaseName))
	if err != nil || !os.SameFile(identity, retained) {
		t.Fatalf("cleanup removed or replaced the lease inode: %v", err)
	}
}
