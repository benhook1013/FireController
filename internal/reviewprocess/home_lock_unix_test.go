//go:build linux || darwin

package reviewprocess

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSharedLoginLeaseHeldAcrossProcesses(t *testing.T) {
	if path := os.Getenv("TEST_SHARED_LOGIN_LEASE_PATH"); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		fmt.Println("lease held")
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	f := newProcessFixture(t)
	shared := filepath.Join(f.dir, "shared-home")
	const fixtureName = ".coderabbit/machine-id"
	target := filepath.Join(shared, fixtureName)
	if err := writeAtomic(target, []byte("original")); err != nil {
		t.Fatal(err)
	}
	r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	prepare := func() func(bool, bool) {
		env, release, err := r.prepareHome()
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range env {
			if home, ok := strings.CutPrefix(e, "HOME="); ok {
				if err := writeAtomic(filepath.Join(home, fixtureName), []byte("candidate")); err != nil {
					t.Fatal(err)
				}
				return release
			}
		}
		t.Fatal("isolated HOME missing")
		return nil
	}
	release := prepare()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSharedLoginLeaseHeldAcrossProcesses$")
	child.Env = append(os.Environ(), "TEST_SHARED_LOGIN_LEASE_PATH="+filepath.Join(shared, ".firecontroller-review-login.lock"))
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "lease held\n" {
		t.Fatalf("fixture subprocess did not hold its lease: %q %v", line, err)
	}
	release(true, true)
	if data, err := os.ReadFile(target); err != nil || string(data) != "original" {
		t.Fatalf("writeback did not honor other process custody: %q %v", data, err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	prepare()(true, true)
	if data, err := os.ReadFile(target); err != nil || string(data) != "candidate" {
		t.Fatalf("released lease still blocked independent writeback: %q %v", data, err)
	}
}

func TestSharedLoginLeaseRejectsLinkedLock(t *testing.T) {
	home := t.TempDir()
	other := filepath.Join(t.TempDir(), "untouched")
	if err := os.WriteFile(other, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, sharedLoginLeaseName)
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if release, err := acquireSharedLoginLease(home); err == nil {
		release()
		t.Fatal("linked lease was accepted")
	}
	if target, err := os.Readlink(link); err != nil || target != other {
		t.Fatalf("operator link changed: %q %v", target, err)
	}
	if data, err := os.ReadFile(other); err != nil || string(data) != "fixture" {
		t.Fatalf("link target changed: %q %v", data, err)
	}
}
