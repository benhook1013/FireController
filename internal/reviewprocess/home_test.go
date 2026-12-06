package reviewprocess

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsolatedHomesKeepRunsApartAndKeepLogin(t *testing.T) {
	f := newProcessFixture(t)
	shared := filepath.Join(f.dir, "shared-home")
	if err := os.MkdirAll(filepath.Join(shared, ".coderabbit"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"auth.json": `{"token":"old"}`, "machine-id": "machine", "stats.json": `{"shared":true}`} {
		if err := os.WriteFile(filepath.Join(shared, ".coderabbit", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seen := filepath.Join(f.dir, "seen")
	if err := os.Mkdir(seen, 0o700); err != nil {
		t.Fatal(err)
	}
	// Each run sees copied login files only, writes its own stats and refreshes login.
	script := fmt.Sprintf(`test "$(cat "$HOME/.coderabbit/auth.json")" = '{"token":"old"}' -o "$(cat "$HOME/.coderabbit/auth.json")" = '{"token":"new"}' || exit 9
test -f "$HOME/.coderabbit/machine-id" || exit 9
test ! -e "$HOME/.coderabbit/stats.json" || exit 9
case "$XDG_CACHE_HOME" in "$HOME"/*) ;; *) exit 9;; esac
printf '%%s' "$HOME" > %q/$$
printf '{"run":true}' > "$HOME/.coderabbit/stats.json"
printf '{"token":"new"}' > "$HOME/.coderabbit/auth.json"
printf '%%s' %q`, seen, usageJSON("owner/repo", "owner", 4, 5, 12000, 3600000))
	r, err := New(f.manager, f.executable(t, script), map[string]string{"HOME": shared, "XDG_CACHE_HOME": filepath.Join(shared, ".cache")}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	// Same-workspace usage is fenced to the latest query, so run in sequence.
	for range 3 {
		if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
			t.Fatal(err)
		}
	}
	homes, _ := os.ReadDir(seen)
	distinct := map[string]bool{}
	for _, h := range homes {
		data, _ := os.ReadFile(filepath.Join(seen, h.Name()))
		distinct[string(data)] = true
		if _, err := os.Stat(string(data)); !os.IsNotExist(err) {
			t.Fatal("run home not removed", string(data))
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

func TestIsolatedHomesRequireConfiguredHome(t *testing.T) {
	f := newProcessFixture(t)
	if _, err := New(f.manager, f.executable(t, "exit 0"), nil, WithIsolatedHomes(filepath.Join(f.dir, "homes"))); !errorCode(err, "configuration_invalid") {
		t.Fatal("isolation without a HOME accepted", err)
	}
}

func TestIsolatedHomeRetainsNewMachineIDWithoutReplacingNewerFile(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(fmt.Sprint(concurrent), func(t *testing.T) {
			f := newProcessFixture(t)
			shared := filepath.Join(f.dir, "empty-profile")
			r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
			if err != nil {
				t.Fatal(err)
			}
			env, release, err := r.prepareHome()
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
	f := newProcessFixture(t)
	shared := filepath.Join(f.dir, "private-shared-home")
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
printf 'occupied' > %q
printf 'retained stdout'
printf 'retained stderr' >&2
exit 7`, usageJSON("owner/repo", "owner", 4, 5, 12000, 3600000), filepath.Join(shared, ".coderabbit"))
	root := filepath.Join(f.dir, "homes")
	r, err := New(f.manager, f.executable(t, script), map[string]string{"HOME": shared}, WithIsolatedHomes(root))
	if err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)

	if _, err := r.Usage(context.Background(), f.workspace, "owner/repo", "owner"); err != nil {
		t.Fatal("usage fixture did not establish a review permit", err)
	}
	capture, err := r.Review(context.Background(), f.workspace)
	if err != nil || !capture.Started || !capture.Exited || capture.ExitCode != 7 ||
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

func TestIsolatedHomesPreservePeerAndUnprovenHomesAcrossStartup(t *testing.T) {
	f := newProcessFixture(t)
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
	firstEnv, firstRelease, err := first.prepareHome()
	if err != nil {
		t.Fatal(err)
	}
	firstHome := homeFromEnv(firstEnv)
	peerFile := filepath.Join(firstHome, "owned-state")
	if err := os.WriteFile(peerFile, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}

	second := newRunner()
	secondEnv, secondRelease, err := second.prepareHome()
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
	f := newProcessFixture(t)
	root, shared := filepath.Join(f.dir, "homes"), filepath.Join(f.dir, "shared")
	if err := writeAtomic(filepath.Join(shared, ".coderabbit", "machine-id"), []byte("existing")); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(f.dir, "release-child")
	executable := f.executable(t, fmt.Sprintf(`set -e
while [ ! -f %q ]; do sleep 0.01; done
cat "$HOME/.coderabbit/machine-id"`, release))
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
			f := newProcessFixture(t)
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
			env, done, err := r.prepareHome()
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
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prior)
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
