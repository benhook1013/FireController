package reviewprocess

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
			release(true)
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
