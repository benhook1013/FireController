//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows

package reviewworkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestFetchScratchLeaseExcludesOtherManagersAndRetainsIdentity(t *testing.T) {
	const childDir = "FC_TEST_FETCH_LEASE_CHILD_DIR"
	const childMode = "FC_TEST_FETCH_LEASE_CHILD_MODE"
	if dir := os.Getenv(childDir); dir != "" {
		mode := os.Getenv(childMode)
		lease, err := lockFetchScratch(t.Context(), dir)
		if lease != nil {
			defer lease.Close()
		}
		if mode == "busy" && !errors.Is(err, errFetchScratchLeaseBusy) ||
			mode == "open" && (err != nil || lease == nil) ||
			mode != "busy" && mode != "open" {
			t.Fatalf("child could not establish %s lease result: %v", mode, err)
		}
		return
	}
	dir := t.TempDir()
	checkChild := func(mode string) {
		t.Helper()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestFetchScratchLeaseExcludesOtherManagersAndRetainsIdentity$")
		cmd.Env = append(os.Environ(), childDir+"="+dir, childMode+"="+mode)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("independent lease process %s: %v %s", mode, err, output)
		}
	}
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
	checkChild("busy")
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	checkChild("open")
	next, err := lockFetchScratch(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	current, err := next.Stat()
	if err != nil || !os.SameFile(identity, current) {
		t.Fatalf("reacquisition did not retain original file identity: %v", err)
	}
	scratch := filepath.Join(dir, disposedFetchScratchPrefix+"fixture")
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
