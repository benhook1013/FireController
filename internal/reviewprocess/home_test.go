package reviewprocess

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// captureHomeLogs redirects both package loggers until the test restores them.
func captureHomeLogs(logs *bytes.Buffer) func() {
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	return func() {
		// SetDefault can overwrite the standard logger, so restore its settings last.
		slog.SetDefault(previous)
		log.SetOutput(writer)
		log.SetFlags(flags)
	}
}

func newIsolatedHomeFixture(t *testing.T) processFixture {
	t.Helper()
	if !supportsIsolatedHomes {
		t.Skip("isolated HOME requires a supported shared lease platform")
	}
	return newProcessFixture(t)
}

func TestReviewRechecksPreparedAdmissionAfterHomeLease(t *testing.T) {
	for _, reason := range []string{"source_changed", "expired", "fenced"} {
		t.Run(reason, func(t *testing.T) {
			f := newIsolatedHomeFixture(t)
			shared, homes := filepath.Join(f.dir, "shared"), filepath.Join(f.dir, "homes")
			count := filepath.Join(f.dir, "synthetic-runs")
			script := fmt.Sprintf(`if [ "$1" = usage ]; then printf '%%s' %q; else : > %s; fi`,
				usageJSON("owner/repo", "owner", 1, 3, 1000, 3600000), shellPath(count))
			r, err := New(f.manager, f.executable(t, script), map[string]string{"HOME": shared}, WithIsolatedHomes(homes))
			if err != nil {
				t.Fatal(err)
			}
			now := atomic.Int64{}
			now.Store(time.Now().UnixNano())
			r.now = func() time.Time { return time.Unix(0, now.Load()) }
			if _, err := r.Usage(t.Context(), f.workspace, "owner/repo", "owner"); err != nil {
				t.Fatal(err)
			}
			unlock, err := acquireSharedLoginLease(t.Context(), shared)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if unlock != nil {
					unlock()
				}
			}()
			type outcome struct {
				Capture
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				capture, err := r.Review(t.Context(), f.workspace)
				done <- outcome{capture, err}
			}()
			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			for {
				items, err := os.ReadDir(homes)
				if err != nil {
					t.Fatal(err)
				}
				if len(items) != 0 {
					break
				}
				select {
				case early := <-done:
					t.Fatalf("review returned before waiting for HOME: %v", early.err)
				case <-deadline.C:
					t.Fatal("review did not enter HOME preparation")
				case <-time.After(time.Millisecond):
				}
			}
			want := "permit_required"
			switch reason {
			case "source_changed":
				want = reason
				if err := exec.Command("git", "-C", f.workspace.Directory, "update-ref", "--no-deref", "HEAD", f.base).Run(); err != nil {
					t.Fatal(err)
				}
			case "expired":
				now.Add(int64(permitLifetime + time.Millisecond))
			case "fenced":
				key := keyFor(f.workspace)
				other := key
				other.directory += "-second"
				r.mu.Lock()
				r.fenceOlderQuotaPermits(other, "owner", r.usageGeneration[key].generation+1)
				r.mu.Unlock()
			}
			unlock()
			unlock = nil
			select {
			case got := <-done:
				if got.Started || !errorCode(got.err, want) {
					t.Fatalf("prepared admission: %+v", got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("review did not release prepared HOME")
			}
			if reason == "source_changed" {
				// Restore the exact authorized HEAD. The first failed review
				// still consumed its admission, so a retry needs fresh usage.
				if err := exec.Command("git", "-C", f.workspace.Directory, "update-ref", "--no-deref", "HEAD", f.candidate).Run(); err != nil {
					t.Fatal(err)
				}
				if retry, err := r.Review(t.Context(), f.workspace); retry.Started || !errorCode(err, "permit_required") {
					t.Fatalf("terminal pre-start refusal left a reusable permit: %+v, %v", retry, err)
				}
			}
			if _, err := os.Stat(count); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("synthetic review process ran: %v", err)
			}
			if left, err := os.ReadDir(homes); err != nil || len(left) != 0 {
				t.Fatalf("unused HOME retained: %v, %v", left, err)
			}
		})
	}
}

func TestIsolatedHomesKeepRunsApartAndKeepLogin(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared-home")
	if err := os.MkdirAll(filepath.Join(shared, ".coderabbit"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"auth.json": `{"token":"old"}`, "machine-id": "machine", "stats.json": `{"shared":true}`} {
		if err := os.WriteFile(filepath.Join(shared, ".coderabbit", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seen := filepath.Join(f.dir, "seen homes")
	if err := os.Mkdir(seen, 0o700); err != nil {
		t.Fatal(err)
	}
	// Each run sees copied login files only and writes its own stats.
	// The independent expectation changes only after the first run returns.
	expectedLogin := filepath.Join(f.dir, "fixture's expected login")
	shLiteral := func(value string) string {
		return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
	}
	script := fmt.Sprintf(`expected=$(cat %s) || exit 9
login=$(cat "$HOME/.coderabbit/auth.json") || exit 9
test "$login" = "$expected" || exit 9
test -f "$HOME/.coderabbit/machine-id" || exit 9
test ! -e "$HOME/.coderabbit/stats.json" || exit 9
case "$XDG_CACHE_HOME" in "$HOME"/*) ;; *) exit 9;; esac
printf '%%s' "$HOME" > %s/$$
printf '{"run":true}' > "$HOME/.coderabbit/stats.json" || exit 9
printf '{"token":"new"}' > "$HOME/.coderabbit/auth.json"
printf '%%s' %s`, shLiteral(expectedLogin), shLiteral(seen), shLiteral(usageJSON("owner/repo", "owner", 4, 5, 12000, 3600000)))
	homeRoot := filepath.Join(f.dir, "homes")
	r, err := New(f.manager, f.executable(t, script), map[string]string{"HOME": shared, "XDG_CACHE_HOME": filepath.Join(shared, ".cache")}, WithIsolatedHomes(homeRoot))
	if err != nil {
		t.Fatal(err)
	}
	// Same-workspace usage is fenced to the latest query, so run in sequence.
	for i := range 3 {
		want := `{"token":"old"}`
		if i > 0 {
			want = `{"token":"new"}`
		}
		if err := os.WriteFile(expectedLogin, []byte(want), 0o600); err != nil {
			t.Fatal("set test login expectation", err)
		}
		if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
			t.Fatal(err)
		}
	}
	homes, err := os.ReadDir(seen)
	if err != nil {
		t.Fatal("read recorded run homes", err)
	}
	distinct := map[string]bool{}
	for _, h := range homes {
		data, err := os.ReadFile(filepath.Join(seen, h.Name()))
		if err != nil {
			t.Fatal("read recorded run home", err)
		}
		home := string(data)
		if !filepath.IsAbs(home) || filepath.Dir(home) != homeRoot {
			t.Fatal("run did not record a valid isolated HOME")
		}
		distinct[home] = true
		if _, err := os.Stat(home); !os.IsNotExist(err) {
			t.Fatal("run home not removed", home)
		}
	}
	if len(distinct) != 3 {
		t.Fatal("runs shared a home", distinct)
	}
	if data, _ := os.ReadFile(filepath.Join(shared, ".coderabbit", "stats.json")); string(data) != `{"shared":true}` {
		t.Fatal("shared stats touched", string(data))
	}
	if data, _ := os.ReadFile(filepath.Join(shared, ".coderabbit", "auth.json")); string(data) != `{"token":"new"}` {
		t.Fatal("refreshed login lost", string(data))
	}
}

func TestFailedProcessDoesNotPublishIsolatedLogin(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared-home")
	auth := filepath.Join(shared, ".coderabbit", "auth.json")
	const original = `{"fixture":"original"}`
	if err := writeAtomic(auth, []byte(original)); err != nil {
		t.Fatal(err)
	}
	homeRoot := filepath.Join(f.dir, "homes")
	r, err := New(f.manager, f.executable(t, `printf '{"fixture":"changed"}' > "$HOME/.coderabbit/auth.json" || exit 9
printf '%s' "$HOME"
exit 2`), map[string]string{"HOME": shared}, WithIsolatedHomes(homeRoot))
	if err != nil {
		t.Fatal(err)
	}
	result := r.run(t.Context(), f.workspace.Directory, []string{"usage", "--agent"}, maxUsageOutput, maxErrorOutput)
	capture := result.capture
	if result.err != nil || !capture.Started || !capture.Exited || capture.ExitCode != 2 {
		t.Fatal("failed command lost its ordinary exit facts")
	}
	if _, err := classifyUsageRun(result, "owner/repo", "owner"); !errorCode(err, "usage_unavailable") {
		t.Fatal("failed command unexpectedly counted as a successful usage read", err)
	}
	runHome := string(capture.Stdout)
	if filepath.Dir(runHome) != homeRoot {
		t.Fatal("command did not run with its isolated home")
	}
	if _, err := os.Stat(runHome); !os.IsNotExist(err) {
		t.Fatal("exited command left its isolated home behind", err)
	}
	if got, err := os.ReadFile(auth); err != nil || string(got) != original {
		t.Fatal("failed command changed the shared fixture login", err)
	}
}

func TestIsolatedHomesRequireConfiguredHome(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	if _, err := New(f.manager, f.executable(t, "exit 0"), nil, WithIsolatedHomes(filepath.Join(f.dir, "homes"))); !errorCode(err, "configuration_invalid") {
		t.Fatal("isolation without a HOME accepted", err)
	}
}

func TestIsolatedHomeRetainsNewMachineIDWithoutReplacingNewerFile(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(fmt.Sprint(concurrent), func(t *testing.T) {
			f := newIsolatedHomeFixture(t)
			shared := filepath.Join(f.dir, "empty-profile")
			r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
			if err != nil {
				t.Fatal(err)
			}
			env, release, err := r.prepareHome(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			home := ""
			for _, e := range env {
				if value, ok := strings.CutPrefix(e, "HOME="); ok {
					home = value
				}
			}
			if home == "" {
				t.Fatal("missing isolated home")
			}
			name := ".coderabbit/machine-id"
			if err := writeAtomic(filepath.Join(home, name), []byte("local-machine")); err != nil {
				t.Fatal(err)
			}
			want := "local-machine"
			if concurrent {
				want = "other-machine"
				if err := writeAtomic(filepath.Join(shared, name), []byte(want)); err != nil {
					t.Fatal(err)
				}
			}
			release(true, true)
			if data, err := os.ReadFile(filepath.Join(shared, name)); err != nil || string(data) != want {
				t.Fatalf("shared machine ID: got %q, %v; want %q", data, err, want)
			}
			if _, err := os.Stat(home); !os.IsNotExist(err) {
				t.Fatal("finished run home was not removed", err)
			}
		})
	}
}

func TestIsolatedHomeWritebackDiagnosticDoesNotChangeReviewCapture(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "private-$fixture'home")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	// The two private refreshes are valid. The shared directory becomes
	// unwritable as a directory only after preparation, so both publications fail.
	script := fmt.Sprintf(`set -e
if [ "$1" = usage ]; then printf '%%s' %q; exit 0; fi
mkdir "$HOME/.coderabbit"
printf '{"token":"private-refreshed-token"}' > "$HOME/.coderabbit/auth.json"
printf 'private-machine-id' > "$HOME/.coderabbit/machine-id"
printf 'occupied' > %s
printf 'retained stdout'
printf 'retained stderr' >&2
exit 0`, usageJSON("owner/repo", "owner", 4, 5, 12000, 3600000), shellPath(filepath.Join(shared, ".coderabbit")))
	root := filepath.Join(f.dir, "homes")
	r, err := New(f.manager, f.executable(t, script), map[string]string{"HOME": shared}, WithIsolatedHomes(root))
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	defer captureHomeLogs(&logs)()

	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal("usage fixture did not establish a review permit", err)
	}
	capture, err := r.Review(context.Background(), f.workspace)
	if err != nil || !capture.Started || !capture.Exited || capture.ExitCode != 0 ||
		string(capture.Stdout) != "retained stdout" || string(capture.Stderr) != "retained stderr" {
		t.Fatal("local persistence failure changed the provider capture", err)
	}
	if got := logs.String(); strings.Count(got, "reason=login_writeback_failed") != 1 ||
		strings.Contains(got, shared) || strings.Contains(got, "private-refreshed-token") ||
		strings.Contains(got, "private-machine-id") || strings.Contains(got, ".coderabbit") {
		t.Fatal("expected one sanitized writeback warning")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("private run home was not released", err)
	}
}

func TestIsolatedHomePublicationFailureKeepsReviewCapture(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared-home")
	dir := filepath.Join(shared, ".coderabbit")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(dir, "auth.json")
	machine := filepath.Join(dir, "machine-id")
	const original = `{"token":"original-login"}`
	if err := os.WriteFile(auth, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	// The HOME can still hold its lease and both managed login paths can be
	// checked. The ordinary writer cannot create a temp file in the app directory.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error("restore test directory permissions", err)
		}
	})
	if probe, err := os.CreateTemp(dir, ".permission-check-"); err == nil {
		if err := errors.Join(probe.Close(), os.Remove(probe.Name())); err != nil {
			t.Fatal(err)
		}
		t.Skip("runner bypasses the app directory's write permissions")
	} else if !errors.Is(err, fs.ErrPermission) {
		t.Fatal("expected ordinary directory write denial", err)
	}
	for _, path := range []string{auth, machine} {
		if linked, err := sharedLoginLink(path); err != nil || linked {
			t.Fatalf("ordinary managed login path did not pass validation: linked=%v, error=%v", linked, err)
		}
	}

	script := fmt.Sprintf(`set -e
if [ "$1" = usage ]; then printf '%%s' %q; exit 0; fi
test -f "$HOME/.coderabbit/auth.json"
printf '{"token":"refreshed-login"}' > "$HOME/.coderabbit/auth.json"
printf 'refreshed-machine' > "$HOME/.coderabbit/machine-id"
printf 'retained stdout'
printf 'retained stderr' >&2
exit 0`, usageJSON("owner/repo", "owner", 4, 5, 12000, 3600000))
	root := filepath.Join(f.dir, "homes")
	r, err := New(f.manager, f.executable(t, script), map[string]string{"HOME": shared}, WithIsolatedHomes(root))
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	defer captureHomeLogs(&logs)()

	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal("usage fixture did not establish a review permit", err)
	}
	capture, err := r.Review(context.Background(), f.workspace)
	if err != nil || !capture.Started || !capture.Exited || capture.ExitCode != 0 ||
		string(capture.Stdout) != "retained stdout" || string(capture.Stderr) != "retained stderr" {
		t.Fatal("publication failure changed the provider capture", err)
	}
	if got := logs.String(); strings.Count(got, "level=WARN") != 1 ||
		strings.Count(got, "reason=login_writeback_failed") != 1 ||
		strings.Contains(got, shared) || strings.Contains(got, ".coderabbit") ||
		strings.Contains(got, "refreshed-login") || strings.Contains(got, "refreshed-machine") ||
		strings.Contains(got, fs.ErrPermission.Error()) {
		t.Fatal("expected one sanitized publication warning")
	}
	if body, err := os.ReadFile(auth); err != nil || string(body) != original {
		t.Fatal("publication failure changed the shared login", err)
	}
	if _, err := os.Stat(machine); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("publication failure left a new shared file", err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("private run home was not released", err)
	}
}

func TestIsolatedHomesPreservePeerAndUnprovenHomesAcrossStartup(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared, root := filepath.Join(f.dir, "shared-home"), filepath.Join(f.dir, "homes")
	executable := f.executable(t, "exit 0")
	newRunner := func() *Runner {
		t.Helper()
		r, err := New(f.manager, executable, map[string]string{"HOME": shared}, WithIsolatedHomes(root))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	homeFromEnv := func(env []string) string {
		t.Helper()
		for _, e := range env {
			if home, ok := strings.CutPrefix(e, "HOME="); ok && home != "" {
				return home
			}
		}
		t.Fatal("missing isolated home")
		return ""
	}
	first := newRunner()
	firstEnv, firstRelease, err := first.prepareHome(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	firstHome := homeFromEnv(firstEnv)
	peerFile := filepath.Join(firstHome, "owned-state")
	if err := os.WriteFile(peerFile, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}

	second := newRunner()
	secondEnv, secondRelease, err := second.prepareHome(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	secondHome := homeFromEnv(secondEnv)
	if secondHome == firstHome {
		t.Fatal("runners shared an owned home")
	}
	if data, err := os.ReadFile(peerFile); err != nil || string(data) != "first" {
		t.Fatal("second runner startup removed the first runner's owned state", err)
	}
	secondRelease(false, false)
	firstRelease(true, true)
	if _, err := os.Stat(firstHome); !os.IsNotExist(err) {
		t.Fatal("first runner did not release its own exited home", err)
	}

	_ = newRunner()
	if _, err := os.Stat(secondHome); err != nil {
		t.Fatal("a new runner reclaimed a home without process exit proof", err)
	}
}

func TestIsolatedHomePeerStartupLeavesRunningChildHome(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	root, shared := filepath.Join(f.dir, "homes"), filepath.Join(f.dir, "shared")
	if err := writeAtomic(filepath.Join(shared, ".coderabbit", "machine-id"), []byte("existing")); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(f.dir, "release-child")
	executable := f.executable(t, fmt.Sprintf(`set -e
while [ ! -f %s ]; do sleep 0.01; done
cat "$HOME/.coderabbit/machine-id"`, shellPath(release)))
	newRunner := func() (*Runner, error) {
		return New(f.manager, executable, map[string]string{"HOME": shared}, WithIsolatedHomes(root))
	}
	first, err := newRunner()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := first.run(ctx, f.dir, nil, 128, 128, func(time.Time) {
		if _, err := newRunner(); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Error(err)
		}
	})
	if result.err != nil || !result.capture.Started || !result.capture.Exited ||
		result.capture.ExitCode != 0 || string(result.capture.Stdout) != "existing" {
		t.Fatal("peer startup disturbed the running child's private home", result.err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("the exited child's owned home was not released", err)
	}
}

func TestIsolatedHomeTreatsObservedSharedLoginLinksAsReadOnly(t *testing.T) {
	for _, test := range []struct {
		name    string
		atCopy  bool
		parent  bool
		changed bool
		removed bool
	}{
		{name: "linked-file", atCopy: true, changed: true},
		{name: "linked-parent", atCopy: true, parent: true, changed: true},
		{name: "link-appears", changed: true},
		{name: "link-becomes-regular", atCopy: true, changed: true, removed: true},
		{name: "unchanged-link", atCopy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newIsolatedHomeFixture(t)
			shared := filepath.Join(f.dir, "shared-private")
			configDir := filepath.Join(shared, ".coderabbit")
			configPath := filepath.Join(configDir, "auth.json")
			externalDir := filepath.Join(f.dir, "external-private")
			externalPath := filepath.Join(externalDir, "auth.json")
			const original = `{"token":"private-existing"}`
			const refreshed = `{"token":"private-refresh"}`
			if err := writeAtomic(externalPath, []byte(original)); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(shared, 0o700); err != nil {
				t.Fatal(err)
			}
			if !test.parent {
				if err := os.MkdirAll(configDir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			link, bound := configPath, externalPath
			if test.parent {
				link, bound = configDir, externalDir
			}
			if test.atCopy {
				if err := os.Symlink(bound, link); err != nil {
					t.Skip("symbolic links unavailable")
				}
			} else if err := writeAtomic(configPath, []byte(original)); err != nil {
				t.Fatal(err)
			}
			r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
			if err != nil {
				t.Fatal(err)
			}
			env, done, err := r.prepareHome(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			home := ""
			for _, value := range env {
				if path, ok := strings.CutPrefix(value, "HOME="); ok {
					home = path
				}
			}
			if home == "" {
				t.Fatal("private copy missing")
			}
			runPath := filepath.Join(home, ".coderabbit", "auth.json")
			if data, err := os.ReadFile(runPath); err != nil || string(data) != original {
				t.Fatal("existing input was not copied into the private home", err)
			}
			if test.changed {
				if err := writeAtomic(runPath, []byte(refreshed)); err != nil {
					t.Fatal(err)
				}
			}
			if !test.atCopy || test.removed {
				if err := os.Remove(configPath); err != nil {
					t.Fatal(err)
				}
			}
			if test.removed {
				if err := writeAtomic(configPath, []byte(original)); err != nil {
					t.Fatal(err)
				}
			} else if !test.atCopy {
				if err := os.Symlink(bound, link); err != nil {
					t.Skip("symbolic links unavailable")
				}
			}

			var logs bytes.Buffer
			defer captureHomeLogs(&logs)()
			done(true, true)
			if !test.removed {
				if current, err := os.Readlink(link); err != nil || current != bound {
					t.Fatal("configured symlink was not preserved", err)
				}
			}
			for _, path := range []string{configPath, externalPath} {
				if data, err := os.ReadFile(path); err != nil || string(data) != original {
					t.Fatal("shared input was unexpectedly rewritten", err)
				}
			}
			want := 0
			if test.changed {
				want = 1
			}
			got := logs.String()
			if strings.Count(got, "reason=login_writeback_link_read_only") != want ||
				strings.Contains(got, filepath.Base(shared)) || strings.Contains(got, filepath.Base(externalDir)) ||
				strings.Contains(got, "private-existing") || strings.Contains(got, "private-refresh") {
				t.Fatal("unexpected or unsafe linked-input diagnostic")
			}
		})
	}
}

func TestSharedSnapshotRetriesOnlyObservedReplacement(t *testing.T) {
	if !supportsIsolatedHomes {
		t.Skip("isolated HOME unavailable")
	}
	for _, phase := range []string{"once", "always", "missing"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ordinary-state")
			if err := writeAtomic(path, []byte("initial")); err != nil {
				t.Fatal(err)
			}
			calls := 0
			snapshot, err := readSharedSnapshot(path, func(path string) (fs.FileInfo, error) {
				calls++
				if phase == "missing" && calls == 2 {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else if calls == 2 || phase == "always" && calls%2 == 0 {
					if err := writeAtomic(path, []byte("replacement")); err != nil {
						t.Fatal(err)
					}
				}
				return os.Stat(path)
			})
			if snapshot.file != nil {
				defer snapshot.file.Close()
			}
			data := snapshot.data
			switch phase {
			case "once":
				if err != nil || string(data) != "replacement" || calls != 4 {
					t.Fatal("a single replacement was not re-read", err, calls)
				}
			case "always":
				if !errors.Is(err, errHomeFileReplaced) || data != nil || calls != 6 {
					t.Fatal("repeated replacements were not bounded", err, calls)
				}
			case "missing":
				if !errors.Is(err, errHomeFileReplaced) || data != nil || calls != 3 {
					t.Fatal("an observed file was misclassified as initially absent", err, calls)
				}
			}
		})
	}
}

func TestHomeFileReadersEnforceSizeLimit(t *testing.T) {
	if !supportsIsolatedHomes {
		t.Skip("requires matching lease-platform support")
	}
	for name, read := range map[string]func(string) ([]byte, error){"shared": readShared, "private": readSmall} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "login")
			if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, maxHomeFile); err != nil {
				t.Fatal(err)
			}
			if got, err := read(path); err != nil || len(got) != maxHomeFile {
				t.Fatalf("exact limit: read %d bytes, err %v", len(got), err)
			}
			if err := os.Truncate(path, maxHomeFile+1); err != nil {
				t.Fatal(err)
			}
			if got, err := read(path); len(got) != 0 || !errors.Is(err, errInvalidHomeFile) {
				t.Fatalf("over limit: read %d bytes, err %v", len(got), err)
			}
		})
	}
}

func TestIsolatedHomeOptionRejectsUnsupportedLeasePlatform(t *testing.T) {
	if supportsIsolatedHomes {
		t.Skip("requires matching lease-platform support")
	}
	parent := t.TempDir()
	root := filepath.Join(parent, "isolated")
	r := &Runner{home: parent}
	if err := WithIsolatedHomes(root)(r); !errorCode(err, "configuration_invalid") {
		t.Fatalf("got %v, want configuration_invalid", err)
	}
	if r.homeRoot != "" {
		t.Fatal("unsupported platform configured a home root")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("isolated root was touched: %v", err)
	}
}
