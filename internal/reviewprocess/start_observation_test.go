package reviewprocess

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunReportsSuccessfulSpawnBeforeWaiting(t *testing.T) {
	if !processGroupsSupported {
		t.Skip("owned process groups are unavailable on this platform")
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("shell unavailable")
	}
	r := &Runner{executable: shell, now: time.Now}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan time.Time, 1)
	finished := make(chan runResult, 1)
	go func() {
		finished <- r.run(ctx, t.TempDir(), []string{"-c", "exec sleep 30"}, 1024, 1024, func(at time.Time) { started <- at })
	}()
	var at time.Time
	select {
	case at = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("spawn callback missing while running")
	}
	select {
	case <-finished:
		t.Fatal("process returned before callback could be observed")
	default:
	}
	cancel()
	result := <-finished
	if at.IsZero() || !result.capture.Started || !result.capture.Exited || ctx.Err() != context.Canceled || result.err == nil || result.capture.ExitCode != -1 {
		t.Fatal("spawn timestamp lost", result.capture)
	}
	r.executable = "/nonexistent/firecontroller-test-executable"
	called := false
	failed := r.run(t.Context(), t.TempDir(), nil, 1024, 1024, func(time.Time) { called = true })
	if called || failed.capture.Started {
		t.Fatal("failed spawn invented start")
	}
}

func TestRunReapsChildBeforePropagatingStartCallbackPanic(t *testing.T) {
	if !processGroupsSupported || !supportsIsolatedHomes {
		t.Skip("owned process groups and isolated homes are required")
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("shell unavailable")
	}
	homeRoot := filepath.Join(t.TempDir(), "isolated-homes")
	r := &Runner{executable: shell, now: time.Now, home: t.TempDir()}
	if err := WithIsolatedHomes(homeRoot)(r); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sentinel := &struct{ message string }{"synthetic start callback panic"}
	dir := t.TempDir()
	pid := 0
	func() {
		defer func() {
			if got := recover(); got != sentinel {
				t.Fatalf("callback panic did not propagate unchanged: %v", got)
			}
		}()
		r.run(ctx, dir, []string{"-c", `printf '%s\n' "$$" > child.pid; exec sleep 30`}, 1024, 1024, func(time.Time) {
			for ctx.Err() == nil {
				raw, err := os.ReadFile(filepath.Join(dir, "child.pid"))
				if err == nil && strings.HasSuffix(string(raw), "\n") {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
					break
				}
				time.Sleep(time.Millisecond)
			}
			panic(sentinel)
		})
	}()
	if pid <= 0 {
		t.Fatal("owned child did not report its PID before callback panic")
	}
	child, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Release()
	if err := child.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("owned child still visible after callback panic and cleanup: %v", err)
	}
	entries, err := os.ReadDir(homeRoot)
	if err != nil || len(entries) != 0 {
		t.Fatalf("panic skipped owned-process reaping/home release: %v (%d homes)", err, len(entries))
	}
}

func TestLaunchPermitVerifiesWithoutGlobalLockAndStillMustBeFresh(t *testing.T) {
	for _, expires := range []bool{false, true} {
		now := time.Now()
		key := workspaceKey{directory: "fixture"}
		permit := &usagePermit{workspace: key, issued: now}
		r := &Runner{now: func() time.Time { return now }, permits: map[workspaceKey]*usagePermit{key: permit}}
		verified, launches := false, 0
		verify := func(context.Context) error {
			if !r.mu.TryLock() {
				t.Fatal("workspace verification blocked unrelated admission")
			}
			r.mu.Unlock()
			verified = true
			if expires {
				now = now.Add(permitLifetime + time.Second)
			}
			return nil
		}
		launch := func() error {
			if !verified {
				t.Fatal("launch ran before verification")
			}
			if !r.mu.TryLock() {
				t.Fatal("process creation held the runner-wide lock")
			}
			r.mu.Unlock()
			launches++
			return nil
		}
		err := r.startWithReviewPermit(t.Context(), key, permit, verify, launch)
		if (!expires && (err != nil || launches != 1)) || (expires && (err == nil || launches != 0)) {
			t.Fatalf("expires=%t launches=%d err=%v", expires, launches, err)
		}
		if err := r.startWithReviewPermit(t.Context(), key, permit, verify, launch); err == nil {
			t.Fatal("consumed permit was reusable")
		}
	}
}

func TestReviewLaunchRefusesReplacedPermitDuringVerification(t *testing.T) {
	now := time.Now()
	key := workspaceKey{directory: "fixture"}
	permit := &usagePermit{workspace: key, issued: now}
	replacement := &usagePermit{workspace: key, issued: now}
	r := &Runner{now: func() time.Time { return now }, permits: map[workspaceKey]*usagePermit{key: permit}}
	err := r.startWithReviewPermit(t.Context(), key, permit, func(context.Context) error {
		r.mu.Lock()
		r.permits[key] = replacement
		r.mu.Unlock()
		return nil
	}, func() error {
		t.Fatal("old permit launched after replacement")
		return nil
	})
	if !errorCode(err, "permit_required") || r.permits[key] != replacement {
		t.Fatal("replacement permit was not preserved", err)
	}
}

func TestPendingQuotaObservationScopesWaitToOlderMatchingProbes(t *testing.T) {
	observation := workspaceKey{directory: "observing", repositoryCanonical: "owner/repo"}
	older := workspaceKey{directory: "older", repositoryCanonical: observation.repositoryCanonical}
	newer := workspaceKey{directory: "newer", repositoryCanonical: observation.repositoryCanonical}
	other := workspaceKey{directory: "other", repositoryCanonical: "owner/other"}
	r := &Runner{usageGeneration: map[workspaceKey]usageQuery{
		older: {launched: 1, organization: "owner"},
		other: {launched: 1, organization: "owner"},
	}}
	r.nextGeneration.Store(1)
	r.now = time.Now
	order, observedAt := r.beginPendingQuotaZero(observation, "owner")
	if observedAt.IsZero() {
		t.Fatal("quota observation did not retain its registration time")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usageGeneration[newer] = usageQuery{launched: order + 1, organization: "owner"}
	if r.pendingQuotaWait(older) != r.pendingQuotaZeros[order].done ||
		r.pendingQuotaWait(other) != nil || r.pendingQuotaWait(newer) != nil {
		t.Fatal("only older matching probes should wait for verification")
	}
}
