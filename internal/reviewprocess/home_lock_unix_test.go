//go:build linux || darwin

package reviewprocess

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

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
	prepare := func() func(bool) {
		env, release, err := r.prepareHome(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var released sync.Once
		finish := func(clean bool) { released.Do(func() { release(clean, true) }) }
		t.Cleanup(func() { finish(false) })
		for _, e := range env {
			if home, ok := strings.CutPrefix(e, "HOME="); ok {
				if err := writeAtomic(filepath.Join(home, fixtureName), []byte("candidate")); err != nil {
					t.Fatal(err)
				}
				return finish
			}
		}
		t.Fatal("isolated HOME missing")
		return nil
	}
	release := prepare()
	childCtx, cancelChild := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelChild()
	child := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestSharedLoginLeaseHeldAcrossProcesses$")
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
	release(true)
	if data, err := os.ReadFile(target); err != nil || string(data) != "original" {
		t.Fatalf("writeback did not honor other process custody: %q %v", data, err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	prepare()(true)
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
	if release, err := acquireSharedLoginLease(t.Context(), home); err == nil {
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

func TestSharedLoginLeaseCancellationDoesNotLeaveLocalWaiters(t *testing.T) {
	f := newProcessFixture(t)
	shared := filepath.Join(f.dir, "shared")
	name := ".coderabbit/machine-id"
	if err := writeAtomic(filepath.Join(shared, name), []byte("original")); err != nil {
		t.Fatal(err)
	}
	r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		runCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const waiters = 8
		releases := make([]func(bool, bool), 0, waiters)
		for range waiters {
			env, release, err := r.prepareHome(runCtx)
			if err != nil {
				t.Fatal(err)
			}
			home := loginContractHome(t, env)
			if err := writeAtomic(filepath.Join(home, name), []byte("candidate")); err != nil {
				t.Fatal(err)
			}
			releases = append(releases, release)
		}
		hold, err := acquireSharedLoginLease(t.Context(), shared)
		if err != nil {
			t.Fatal(err)
		}
		defer hold()
		short, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer stop()
		if release, err := acquireSharedLoginLease(short, shared); !errors.Is(err, context.DeadlineExceeded) {
			if release != nil {
				release()
			}
			t.Fatalf("same-process contention did not honor caller deadline: %v", err)
		}
		startedAt := time.Now()
		result := make(chan error, 1)
		go func() {
			release, err := acquireSharedLoginLease(runCtx, shared)
			if release != nil {
				release()
			}
			result <- err
		}()
		finished := make(chan struct{}, waiters)
		for _, release := range releases {
			go func() {
				release(true, true)
				finished <- struct{}{}
			}()
		}
		// The real lock is still held. A waiter only becomes durably
		// blocked after its nonblocking lock probe, not during context setup.
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("contended admission returned before cancellation: %v", err)
		default:
		}
		if n := len(finished); n != 0 {
			t.Fatalf("%d release waits ended before caller cancellation", n)
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("contended admission ended for the wrong reason: %v", err)
			}
		default:
			t.Fatal("contended admission did not end after cancellation")
		}
		if n := len(finished); n != 0 || !time.Now().Equal(startedAt) {
			t.Fatalf("caller cancellation advanced clean writeback or its clock: %d done", n)
		}
		// Clean writeback owns the lease's normal bound, not the completed
		// command's context. Keep the real lease held until all waits end.
		for range waiters {
			<-finished
		}
		if elapsed := time.Since(startedAt); elapsed != 400*time.Millisecond {
			t.Fatalf("writeback lease wait = %s, want 400ms", elapsed)
		}
		if data, err := os.ReadFile(filepath.Join(shared, name)); err != nil || string(data) != "original" {
			t.Fatal("cancelled release changed retained state", err)
		}
	})
}

func TestManagedHomeReadsOneCooperatingPublication(t *testing.T) {
	t.Run("refresh both inputs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { checkManagedHomePublication(t, false) })
	})
	t.Run("create optional login", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { checkManagedHomePublication(t, true) })
	})
}

func checkManagedHomePublication(t *testing.T, createLogin bool) {
	t.Helper()
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared")
	r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	publishFile := func(i int, contents string) {
		t.Helper()
		if err := writeAtomic(filepath.Join(shared, sharedHomeFiles[i]), []byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	if !createLogin {
		publishFile(0, `{"version":1}`)
	}
	publishFile(1, "first")
	hold, err := acquireSharedLoginLease(t.Context(), shared)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	finishPublication := func() { once.Do(hold) }
	defer finishPublication()
	if !createLogin {
		publishFile(0, `{"version":2}`)
	}
	type preparation struct {
		env     []string
		release func(bool, bool)
		err     error
	}
	result := make(chan preparation, 1)
	go func() {
		env, release, err := r.prepareHome(t.Context())
		result <- preparation{env: env, release: release, err: err}
	}()
	// Until the writer releases the real lease, the reader must remain
	// parked on its lock retry. Without that probe, it completes instead.
	synctest.Wait()
	select {
	case prepared := <-result:
		if prepared.release != nil {
			prepared.release(false, true)
		}
		t.Fatalf("snapshot completed before the managed publication: %v", prepared.err)
	default:
	}
	if createLogin {
		// The reader has already classified both entries and is waiting
		// for the writer's lease. Publish the optional input normally, without
		// replacing any existing file, before releasing the writer lease.
		target := filepath.Join(shared, sharedHomeFiles[0])
		if err := writeHomeFile(target, []byte(`{"version":2}`), false); err != nil {
			t.Fatal(err)
		}
	}
	publishFile(1, "second")
	finishPublication()
	prepared := <-result
	if prepared.err != nil {
		t.Fatal(prepared.err)
	}
	defer prepared.release(true, true)
	home := loginContractHome(t, prepared.env)
	for i, want := range []string{`{"version":2}`, "second"} {
		got, err := os.ReadFile(filepath.Join(home, sharedHomeFiles[i]))
		if err != nil || string(got) != want {
			t.Fatal("private home did not retain the completed managed pair", i, err)
		}
	}
}

func TestLinkedOnlyHomeSnapshotsWithoutALeaseFile(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	for _, optional := range []bool{false, true} {
		t.Run(fmt.Sprintf("optional-absent-%t", optional), func(t *testing.T) {
			shared, owner := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(shared, ".coderabbit"), 0o700); err != nil {
				t.Fatal(err)
			}
			for i, body := range []string{`{"version":1}`, "linked-id"} {
				if optional && i == 1 {
					continue
				}
				target := filepath.Join(owner, filepath.Base(sharedHomeFiles[i]))
				if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(shared, sharedHomeFiles[i])); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(shared, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(shared, 0o700) })
			r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
			if err != nil {
				t.Fatal(err)
			}
			env, release, err := r.prepareHome(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			home := loginContractHome(t, env)
			for i, want := range []string{`{"version":1}`, "linked-id"} {
				if optional && i == 1 {
					continue
				}
				if got, err := os.ReadFile(filepath.Join(home, sharedHomeFiles[i])); err != nil || string(got) != want {
					t.Fatal("could not copy linked input into private HOME", i, err)
				}
			}
			release(true, true)
			if _, err := os.Lstat(filepath.Join(shared, sharedLoginLeaseName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("read-only input snapshot created a lease file", err)
			}
		})
	}
}

func TestSharedLoginLeaseReusableUnderRestrictiveUmask(t *testing.T) {
	const homeEnv = "TEST_SHARED_LOGIN_RESTRICTIVE_UMASK_HOME"
	if home := os.Getenv(homeEnv); home != "" {
		for _, mask := range []int{0200, 0400} {
			t.Run(fmt.Sprintf("%04o", mask), func(t *testing.T) {
				home := t.TempDir()
				if err := writeAtomic(filepath.Join(home, ".coderabbit", "auth.json"), []byte("ordinary managed login fixture")); err != nil {
					t.Fatal(err)
				}
				root := t.TempDir()
				shared := filepath.Join(root, "nested", "shared")
				isolated := filepath.Join(root, "nested", "isolated")
				r := &Runner{home: home}
				old := unix.Umask(mask)
				defer unix.Umask(old)
				if err := WithIsolatedHomes(isolated)(r); err != nil {
					t.Fatal(err)
				}
				fresh, err := acquireSharedLoginLease(t.Context(), shared)
				if err != nil {
					t.Fatal(err)
				}
				fresh()
				sharedFile := filepath.Join(shared, ".coderabbit", "machine-id")
				if err := writeHomeFile(sharedFile, []byte("new private fixture"), false); err != nil {
					t.Fatal(err)
				}
				for _, dir := range []string{filepath.Dir(shared), shared, filepath.Dir(sharedFile), isolated} {
					info, err := os.Stat(dir)
					if err != nil || info.Mode().Perm() != 0700 {
						t.Fatal("wrong directory mode", info, err)
					}
				}
				path := filepath.Join(home, sharedLoginLeaseName)
				unfinished, err := os.CreateTemp(home, sharedLoginLeaseName+".pending-")
				if err != nil {
					t.Fatal(err)
				}
				defer unfinished.Close()
				defer os.Remove(unfinished.Name())
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unfinished inode unexpectedly visible as the live lease", err)
				}

				first, err := acquireSharedLoginLease(t.Context(), home)
				if err != nil {
					t.Fatal(err)
				}
				first()
				if err := publishSharedLoginLease(unfinished, path); !errors.Is(err, os.ErrExist) {
					t.Fatal("racing initialization replaced a published lease", err)
				}
				before, err := os.Stat(path)
				if err != nil || before.Mode().Perm() != 0600 {
					t.Fatalf("new lease mode: %v, %v", before, err)
				}
				next, err := acquireSharedLoginLease(t.Context(), home)
				if err != nil {
					t.Fatal(err)
				}
				next = sync.OnceFunc(next)
				defer next()
				after, err := os.Stat(path)
				if err != nil || !os.SameFile(before, after) {
					t.Fatal("lease did not reuse its original inode", err)
				}
				next()
				env, release, err := r.prepareHome(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer release(false, true)
				private := loginContractHome(t, env)
				for _, dir := range []string{private, filepath.Join(private, ".coderabbit")} {
					mode, err := os.Stat(dir)
					if err != nil || mode.Mode().Perm() != 0700 {
						t.Fatal("unsafe/unusable private directory mode", mode, err)
					}
				}
				body, err := os.ReadFile(filepath.Join(private, ".coderabbit", "auth.json"))
				if err != nil || string(body) != "ordinary managed login fixture" {
					t.Fatal("managed login was not copied", err)
				}
			})
		}
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSharedLoginLeaseReusableUnderRestrictiveUmask$")
	cmd.Env = append(os.Environ(), homeEnv+"="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated umask check: %v\n%s", err, out)
	}
}

type runHomeOwnershipFixture struct {
	os.FileInfo
	uid uint32
}

func (f runHomeOwnershipFixture) Sys() any { return &syscall.Stat_t{Uid: f.uid} }

func TestRunHomeRootRequiresEffectiveOwner(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !ownedRunHomeRoot(info) || ownedRunHomeRoot(runHomeOwnershipFixture{
		FileInfo: info, uid: uint32(os.Geteuid()) + 1,
	}) {
		t.Fatal("run-home ownership was not scoped to the effective user")
	}
}

func TestPrivateRunHomeRemovesReadOnlyLoginDirectory(t *testing.T) {
	modes := []os.FileMode{0o500}
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		modes = append(modes, 0o300)
	}
	for _, mode := range modes {
		t.Run(fmt.Sprintf("%o", mode), func(t *testing.T) {
			run := filepath.Join(t.TempDir(), "run")
			if err := makePrivateRunDirectory(run); err != nil {
				t.Fatal(err)
			}
			identity, err := os.Lstat(run)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(run, ".coderabbit")
			if err := makePrivateRunDirectory(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte("synthetic login"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			if mode == 0o300 {
				if _, readErr := os.ReadDir(dir); !errors.Is(readErr, os.ErrPermission) {
					t.Fatalf("test directory did not deny listing: %v", readErr)
				}
			}
			if err := removePrivateRunHome(run, identity); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(run); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("run home with private login remained", err)
			}
		})
	}
}

func TestPrivateRunHomeRepairsWritableCustodyForNestedXDGDirectories(t *testing.T) {
	run := filepath.Join(t.TempDir(), "run")
	if err := makePrivateRunDirectory(run); err != nil {
		t.Fatal(err)
	}
	identity, err := os.Lstat(run)
	if err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	if err := os.Chmod(external, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(external, 0o700)
	externalBefore, err := os.Stat(external)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(run, "outside")); err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{".cache", ".config", ".local/share/data"} {
		target := filepath.Join(run, relative)
		if err := os.MkdirAll(target, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "fixture"), []byte("synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(target, 0700) })
	}
	if err := removePrivateRunHome(run, identity); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(run); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("owned run home remained", err)
	}
	if info, err := os.Stat(external); err != nil || !os.SameFile(externalBefore, info) || info.Mode() != externalBefore.Mode() {
		t.Fatal("external target changed", err)
	}
}

func TestPrivateRunHomeRepairsUnreadableRootWithoutFollowingNames(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires unprivileged Linux")
	}
	for _, mode := range []os.FileMode{0o300, 0o600} {
		t.Run(fmt.Sprintf("%o", mode), func(t *testing.T) {
			run := filepath.Join(t.TempDir(), "run")
			if err := makePrivateRunDirectory(run); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(run, 0700) })
			identity, err := os.Lstat(run)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(run, "fixture"), []byte("synthetic"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(run, mode); err != nil {
				t.Fatal(err)
			}
			if err := removePrivateRunHome(run, identity); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(run); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unreadable owned directory remained", err)
			}
		})
	}
}

func TestPrivateRunHomeRetriesRemovalAtRepairDepthLimit(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires unprivileged Linux")
	}
	run := filepath.Join(t.TempDir(), "run")
	deep := run
	for range 32 {
		deep = filepath.Join(deep, "nested")
	}
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	identity, err := os.Lstat(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "legitimate-fixture"), []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(deep, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(deep, 0o700)
	if err := removePrivateRunHome(run, identity); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(run); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partially repaired tree was not removed", err)
	}
}
