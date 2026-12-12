package reviewworkspace_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestJournalAttemptPreparationMatchesPruneIdentityBoundary(t *testing.T) {
	f := newFixture(t)
	root := filepath.Join(f.root, "workspaces")
	for _, id := range []string{"attempt_1", "review_attempt_" + strings.Repeat("a", 31), "review_attempt_" + strings.Repeat("A", 32)} {
		if _, err := f.manager.PrepareJournalAttempt(t.Context(), 42, id, f.candidate, f.base); err == nil {
			t.Fatalf("noncanonical attempt %q was accepted", id)
		}
		if _, err := os.Lstat(filepath.Join(root, id)); !os.IsNotExist(err) {
			t.Fatalf("invalid identity %q touched the workspace: %v", id, err)
		}
	}
	legacy, err := f.manager.Prepare(t.Context(), 42, "attempt_1", f.candidate, f.base)
	if err != nil {
		t.Fatal(err)
	}
	id := "review_attempt_" + strings.Repeat("e", 32)
	managed, err := f.manager.PrepareJournalAttempt(t.Context(), 42, id, f.candidate, f.base)
	if err != nil {
		t.Fatal(err)
	}
	n, err := f.manager.Prune(t.Context(), func(_ context.Context, got string) (bool, error) {
		if got != id {
			t.Fatalf("unmanaged identity reached the journal callback: %q", got)
		}
		return true, nil
	})
	if err != nil || n != 1 {
		t.Fatalf("expected canonical managed workspace pruned: %d, %v", n, err)
	}
	if _, err := os.Lstat(managed.Directory); !os.IsNotExist(err) {
		t.Fatalf("managed workspace remains: %v", err)
	}
	if _, err := os.Lstat(legacy.Directory); err != nil {
		t.Fatalf("unmanaged workspace was touched: %v", err)
	}
}

func TestPruneRetiresOnlyAuthorizedCheckoutsAndDefersCanceledRename(t *testing.T) {
	t.Run("ordinary checkout", func(t *testing.T) { testPruneRetiresOnlyAuthorizedCheckouts(t, false) })
	t.Run("preserves symlink target", func(t *testing.T) { testPruneRetiresOnlyAuthorizedCheckouts(t, true) })
}

func testPruneRetiresOnlyAuthorizedCheckouts(t *testing.T, withSymlink bool) {
	f := newFixture(t)
	id := "review_attempt_" + strings.Repeat("a", 32)
	protected := "review_attempt_" + strings.Repeat("b", 32)
	for _, id := range []string{id, protected} {
		if _, err := f.manager.Prepare(t.Context(), 42, id, f.candidate, f.base); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "preserved.txt")
	write(t, outside, "preserve unrelated file", 0600)
	if withSymlink {
		requirePruneSymlink(t, outside, filepath.Join(f.root, "workspaces", id, "nested-link"))
	}
	unknown := filepath.Join(f.root, "workspaces", "unknown-directory")
	if err := os.Mkdir(unknown, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	n, err := f.manager.Prune(ctx, func(_ context.Context, got string) (bool, error) {
		if got == id {
			cancel()
			return true, nil
		}
		return false, nil
	})
	if !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatal("interruption not observed", n, err)
	}
	if _, err = os.Stat(filepath.Join(f.root, "workspaces", id)); err != nil {
		t.Fatal("canceled checkout moved", err)
	}
	if _, err = os.Stat(filepath.Join(f.root, "workspaces", ".retired-"+id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("canceled checkout entered cleanup", err)
	}
	n, err = f.manager.Prune(t.Context(), func(_ context.Context, got string) (bool, error) { return got == id, nil })
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	for _, path := range []string{outside, unknown, f.cache, filepath.Join(f.root, "workspaces", protected)} {
		if _, err = os.Stat(path); err != nil {
			t.Fatal("unrelated/recoverable state removed", path, err)
		}
	}
	n, err = f.manager.Prune(t.Context(), func(context.Context, string) (bool, error) { return false, nil })
	if err != nil || n != 0 {
		t.Fatal("cleanup replay changed state", n, err)
	}
}

func TestPruneSkipsTopLevelSymlinksAndIsBounded(t *testing.T) {
	t.Run("top-level symlink", func(t *testing.T) {
		f := newFixture(t)
		external := t.TempDir()
		id := "review_attempt_" + strings.Repeat("f", 32)
		requirePruneSymlink(t, external, filepath.Join(f.root, "workspaces", id))
		if n, err := f.manager.Prune(t.Context(), func(context.Context, string) (bool, error) { t.Fatal("symlink admitted"); return true, nil }); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	})
	f := newFixture(t)
	for i := 0; i < 18; i++ {
		if err := os.Mkdir(filepath.Join(f.root, "workspaces", fmt.Sprintf("review_attempt_%032x", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := f.manager.Prune(t.Context(), func(context.Context, string) (bool, error) { return true, nil }); err != nil || n != 16 {
		t.Fatal("batch unbounded", n, err)
	}
	if n, err := f.manager.Prune(t.Context(), func(context.Context, string) (bool, error) { return true, nil }); err != nil || n != 2 {
		t.Fatal("next batch failed", n, err)
	}

}

func requirePruneSymlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	// Windows ERROR_PRIVILEGE_NOT_HELD is not always os.ErrPermission.
	if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.Errno(1314))) {
		t.Skip("current Windows process cannot create symbolic links")
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestPruneContinuesPastUnremovableRetiredCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX directory permissions")
	}
	f := newFixture(t)
	root := filepath.Join(f.root, "workspaces")
	bad, good := "review_attempt_"+strings.Repeat("a", 32), "review_attempt_"+strings.Repeat("b", 32)
	retired := filepath.Join(root, ".retired-"+bad)
	if err := os.Mkdir(retired, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(retired, "protected")
	probe := filepath.Join(retired, "permission-probe")
	write(t, file, "preserve until retry", 0600)
	write(t, probe, "probe", 0600)
	if err := os.Chmod(retired, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(retired, 0700) })
	if err := os.Remove(probe); !errors.Is(err, os.ErrPermission) {
		t.Skipf("current filesystem does not enforce directory permission fixture: %v", err)
	}
	if err := os.Mkdir(filepath.Join(root, good), 0700); err != nil {
		t.Fatal(err)
	}
	allow := func(_ context.Context, id string) (bool, error) { return id == bad || id == good, nil }
	n, err := f.manager.Prune(t.Context(), allow)
	if n != 1 || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("independent checkout was not removed while reporting failed cleanup: %d %v", n, err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("failed retired checkout was not retained: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, good)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("eligible checkout still exists: %v", err)
	}
	if err := os.Chmod(retired, 0700); err != nil {
		t.Fatal(err)
	}
	if n, err := f.manager.Prune(t.Context(), allow); n != 1 || err != nil {
		t.Fatalf("independent failure could not be retried: %d %v", n, err)
	}
}

func TestPruningWorkerIsSingleOwnedAndStopsOnCancellation(t *testing.T) {
	f := newFixture(t)
	id := "review_attempt_" + strings.Repeat("c", 32)
	if err := os.Mkdir(filepath.Join(f.root, "workspaces", id), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := make(chan struct{}, 1)
	eligible := func(context.Context, string) (bool, error) {
		select {
		case observed <- struct{}{}:
		default:
		}
		return false, nil
	}
	done, err := f.manager.StartPruning(ctx, eligible, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.manager.StartPruning(ctx, eligible, nil); err == nil {
		t.Fatal("duplicate worker started")
	}
	select {
	case <-observed:
	case <-time.After(5 * time.Second):
		t.Fatal("initial pass did not run")
	}
	cancel()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("maintenance did not stop")
	}
	restarted, stopRestart := context.WithCancel(t.Context())
	again, err := f.manager.StartPruning(restarted, eligible, nil)
	stopRestart()
	if err != nil {
		t.Fatal("terminal result did not release worker exclusion", err)
	}
	select {
	case err := <-again:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker did not stop")
	}
	if _, err = os.Stat(filepath.Join(f.root, "workspaces", id)); err != nil {
		t.Fatal("protected attempt removed", err)
	}
}

func TestPrunePrioritizesInterruptedTreesOverNewCandidates(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 17; i++ {
		if err := os.Mkdir(filepath.Join(f.root, "workspaces", fmt.Sprintf("review_attempt_%032x", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	retired := filepath.Join(f.root, "workspaces", ".retired-review_attempt_"+strings.Repeat("f", 32))
	if err := os.Mkdir(retired, 0700); err != nil {
		t.Fatal(err)
	}
	if n, err := f.manager.Prune(t.Context(), func(context.Context, string) (bool, error) { return true, nil }); err != nil || n != 16 {
		t.Fatal(n, err)
	}
	if _, err := os.Stat(retired); !os.IsNotExist(err) {
		t.Fatal("interrupted cleanup was left behind new work", err)
	}
}

func TestPruneDeepRetiredCheckoutKeepsDescriptorsBounded(t *testing.T) {
	t.Run("ordinary checkout", func(t *testing.T) { testPruneDeepRetiredCheckout(t, false) })
	t.Run("preserves symlink target", func(t *testing.T) { testPruneDeepRetiredCheckout(t, true) })
}

func testPruneDeepRetiredCheckout(t *testing.T, withSymlink bool) {
	f := newFixture(t)
	id := "review_attempt_" + strings.Repeat("e", 32)
	retired := filepath.Join(f.root, "workspaces", ".retired-"+id)
	deep := retired
	for range 256 {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0700); err != nil {
		t.Fatal(err)
	}
	// Also span more than one scan page without retaining a directory stream.
	for i := range 129 {
		write(t, filepath.Join(deep, fmt.Sprintf("leaf-%03d", i)), "disposable", 0600)
	}
	preserved := filepath.Join(t.TempDir(), "outside")
	write(t, preserved, "outside", 0600)
	if withSymlink {
		requirePruneSymlink(t, preserved, filepath.Join(deep, "outside-link"))
	}
	n, err := f.manager.Prune(t.Context(), func(_ context.Context, got string) (bool, error) { return got == id, nil })
	if n != 1 || err != nil {
		t.Fatalf("deep retired cleanup: %d %v", n, err)
	}
	if _, err := os.Stat(retired); !os.IsNotExist(err) {
		t.Fatalf("retired checkout survived cleanup: %v", err)
	}
	if got, err := os.ReadFile(preserved); err != nil || string(got) != "outside" {
		t.Fatalf("cleanup touched data outside the retired checkout: %q %v", got, err)
	}
}

func TestPruningMaintenanceSharesDeadlineAfterPrune(t *testing.T) {
	f := newFixture(t)
	id := "review_attempt_" + strings.Repeat("d", 32)
	path := filepath.Join(f.root, "workspaces", id)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(f.root, "fetch-scratch", "fetch-disposed-v1-fixture")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var original time.Time
	observed := make(chan error, 1)
	sentinel := errors.New("maintenance refused")
	done, err := f.manager.StartPruningWithMaintenance(ctx, func(c context.Context, _ string) (bool, error) {
		var ok bool
		original, ok = c.Deadline()
		if !ok {
			t.Error("missing prune deadline")
		}
		return true, nil
	}, func(err error) { observed <- err; cancel() }, func(c context.Context) error {
		deadline, ok := c.Deadline()
		if !ok || !deadline.Equal(original) {
			t.Error("maintenance extended original pass deadline")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Error("maintenance ran before completed prune", err)
		}
		return sentinel
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-observed:
		if !errors.Is(err, sentinel) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no maintenance result")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("maintenance callback failure prevented independent scratch cleanup", err)
	}
}

func TestPruningMaintenanceContinuesAfterIndependentCheckoutFailure(t *testing.T) {
	f := newFixture(t)
	id := "review_attempt_" + strings.Repeat("e", 32)
	path := filepath.Join(f.root, "workspaces", id)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "workspaces", ".retired-"+id), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(f.root, "fetch-scratch", "fetch-disposed-v1-fixture")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reported := make(chan error, 1)
	var calls atomic.Int64
	done, err := f.manager.StartPruningWithMaintenance(ctx, func(context.Context, string) (bool, error) {
		return true, nil
	}, func(err error) {
		reported <- err
		cancel()
	}, func(context.Context) error {
		calls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-reported:
		if err.Error() != "review workspace already exists" {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("checkout failure was not reported")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}
	if calls.Load() != 1 {
		t.Fatal("independent maintenance was not run")
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retained scratch was not pruned", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("conflicted checkout was modified", err)
	}
}

func TestPruningMaintenanceRefusesFailedOrCanceledPrune(t *testing.T) {
	for _, mode := range []string{"failure", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			id := "review_attempt_" + strings.Repeat("e", 32)
			path := filepath.Join(f.root, "workspaces", id)
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int64
			sentinel := errors.New("native custody unknown")
			done, err := f.manager.StartPruningWithMaintenance(ctx, func(context.Context, string) (bool, error) {
				if mode == "cancel" {
					cancel()
					return false, nil
				}
				return false, sentinel
			}, func(err error) {
				if !errors.Is(err, sentinel) {
					t.Error(err)
				}
				cancel()
			}, func(context.Context) error { calls.Add(1); return nil })
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not stop")
			}
			if calls.Load() != 0 {
				t.Fatal("maintenance admitted after failed prune")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal("protected workspace changed", err)
			}
		})
	}
}

func TestPruningMaintenanceRetainsSingleWorkerAndCancellation(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	done, err := f.manager.StartPruningWithMaintenance(ctx, func(context.Context, string) (bool, error) { return false, nil }, nil, func(c context.Context) error {
		close(entered)
		<-c.Done()
		return c.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenance did not start")
	}
	if _, err := f.manager.StartPruning(ctx, func(context.Context, string) (bool, error) { return false, nil }, nil); err == nil {
		t.Fatal("second loop admitted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("callback cancellation lost")
	}
	// The buffered terminal value precedes deferred exclusion release.
	// Channel closure occurs after that defer and is the completion boundary.
	for range done {
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	next, err := f.manager.StartPruningWithMaintenance(stopped, func(context.Context, string) (bool, error) { return false, nil }, nil, func(context.Context) error { t.Error("canceled worker invoked callback"); return nil })
	if err != nil {
		t.Fatal("worker exclusion not released", err)
	}
	<-next
}

func TestPruneDeepTreeUnderSmallDescriptorLimit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("descriptor limit helper requires a Unix shell")
	}
	const child = "FIRECONTROLLER_PRUNE_SMALL_FD_CHILD"
	if os.Getenv(child) == "1" {
		// A shell started by this Go process inherits its post-startup limits.
		output, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", "ulimit -Sn; ulimit -Hn").CombinedOutput()
		limits := strings.Fields(string(output))
		if err != nil || len(limits) != 2 {
			t.Fatalf("reading the Go child's inherited limits: %q %v", output, err)
		}
		for _, limit := range limits {
			n, err := strconv.Atoi(limit)
			if err != nil || n < 1 || n > 64 {
				t.Fatalf("Go child descriptor limit was not bounded: %v", limits)
			}
		}
		testPruneDeepRetiredCheckout(t, false)
		return
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `limit=$(ulimit -Sn) || exit 125
case "$limit" in
    unlimited) limit=64 ;;
    *[!0-9]*|'') exit 125 ;;
    *) if [ "$limit" -gt 64 ]; then limit=64; fi ;;
esac
ulimit -Sn "$limit" && ulimit -Hn "$limit" || exit 125
exec "$@"`,
		"prune-small-fd", bin, "-test.run=^TestPruneDeepTreeUnderSmallDescriptorLimit$")
	cmd.Env = append(os.Environ(), child+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 125 {
			t.Fatalf("setting the child descriptor limit failed: %v\n%s", err, output)
		}
		t.Fatalf("deep deletion under a bounded descriptor limit failed: %v\n%s", err, output)
	}
}
