package reviewprocess

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestHomeWritebackWarnsOnlyForFailedPrivateRead(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared")
	name := ".coderabbit/machine-id"
	r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	for _, unavailable := range []bool{false, true} {
		env, release, err := r.prepareHome(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		home := loginContractHome(t, env)
		if unavailable {
			// A local filesystem type conflict prevents reading this
			// optional fixture; no provider or credentials are used.
			if err := os.MkdirAll(filepath.Join(home, name), 0700); err != nil {
				t.Fatal(err)
			}
		}
		var logs bytes.Buffer
		func() {
			defer captureHomeLogs(&logs)()
			release(true, true)
		}()
		if warned := strings.Contains(logs.String(), "reason=login_writeback_failed"); warned != unavailable {
			t.Fatalf("unexpected writeback diagnostic: %q", logs.String())
		}
		if strings.Contains(logs.String(), home) || strings.Contains(logs.String(), shared) {
			t.Fatal("writeback diagnostic exposed a private filesystem path")
		}
		if _, err := os.Stat(home); !os.IsNotExist(err) {
			t.Fatal("private home not cleaned up", err)
		}
	}
}

func TestCleanHomeWritebackSurvivesCommandCancellationAfterExit(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared")
	name := ".coderabbit/machine-id"
	if err := writeAtomic(filepath.Join(shared, name), nil); err != nil {
		t.Fatal(err)
	}
	r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	commandCtx, cancelCommand := context.WithCancel(t.Context())
	defer cancelCommand()
	env, release, err := r.prepareHome(commandCtx)
	if err != nil {
		t.Fatal(err)
	}
	home := loginContractHome(t, env)
	if got, err := os.ReadFile(filepath.Join(home, name)); err != nil || len(got) != 0 {
		t.Fatal("preparation did not copy the empty login fixture", err)
	}
	if err := writeAtomic(filepath.Join(home, name), []byte("ordinary-fixture")); err != nil {
		t.Fatal(err)
	}
	// The child has exited cleanly, but its context is done when release runs.
	cancelCommand()
	release(true, true)
	if got, err := os.ReadFile(filepath.Join(shared, name)); err != nil || string(got) != "ordinary-fixture" {
		t.Fatal("actual empty snapshot did not permit ordinary update", err)
	}
}

func TestHomeWritebackCanReplaceAnActuallyCopiedEmptyFixture(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared")
	name := ".coderabbit/machine-id"
	if err := writeAtomic(filepath.Join(shared, name), nil); err != nil {
		t.Fatal(err)
	}
	r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	env, release, err := r.prepareHome(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	home := loginContractHome(t, env)
	if got, err := os.ReadFile(filepath.Join(home, name)); err != nil || len(got) != 0 {
		t.Fatal("preparation did not copy the empty login fixture", err)
	}
	if err := writeAtomic(filepath.Join(home, name), []byte("ordinary-fixture")); err != nil {
		t.Fatal(err)
	}
	release(true, true)
	if got, err := os.ReadFile(filepath.Join(shared, name)); err != nil || string(got) != "ordinary-fixture" {
		t.Fatal("actual empty snapshot did not permit ordinary update", err)
	}
}

func TestKnownLoginWritebackDoesNotRequireLinuxDirectoryListing(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires ordinary Linux directory access checks")
	}
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared")
	const name = ".coderabbit/auth.json"
	target := filepath.Join(shared, name)
	if err := writeAtomic(target, []byte(`{"fixture":"original"}`)); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(target)
	if err := os.Chmod(parent, 0300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0700); err != nil {
			t.Error(err)
		}
	})
	r, err := New(f.manager, f.executable(t, "exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	env, release, err := r.prepareHome(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const refreshed = `{"fixture":"refreshed"}`
	if err := writeAtomic(filepath.Join(loginContractHome(t, env), name), []byte(refreshed)); err != nil {
		t.Fatal(err)
	}
	release(true, true)
	if got, err := os.ReadFile(target); err != nil || string(got) != refreshed {
		t.Fatal("known login could not be refreshed without listing its parent", err)
	}
}

func loginContractHome(t *testing.T, env []string) string {
	t.Helper()
	for _, entry := range env {
		if home, ok := strings.CutPrefix(entry, "HOME="); ok {
			if !filepath.IsAbs(home) {
				t.Fatal("isolated HOME must be absolute")
			}
			return home
		}
	}
	t.Fatal("missing isolated home")
	return ""
}

func TestIsolatedHomesReusePrivateRootWithoutReplacingIt(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	root := filepath.Join(f.dir, "isolated")
	shared := filepath.Join(f.dir, "shared")
	executable := f.executable(t, "exit 0")
	open := func() *Runner {
		r, err := New(f.manager, executable, map[string]string{"HOME": shared}, WithIsolatedHomes(root+string(os.PathSeparator)))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	open()
	before, err := os.Stat(root)
	if err != nil || before.Mode().Perm() != 0o700 {
		t.Fatal("new run-home root is not private", err)
	}
	r := open()
	after, err := os.Stat(root)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
		t.Fatal("opening an existing private run-home changed its identity or mode", err)
	}
	env, release, err := r.prepareHome(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release(true, true)
	if home := loginContractHome(t, env); filepath.Dir(home) != root {
		t.Fatal("run was not prepared under the private root")
	}
}

func TestIsolatedHomesRejectParentTraversalBeforeNormalization(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	inside := filepath.Join(f.dir, "inside")
	if err := os.Mkdir(inside, 0700); err != nil {
		t.Fatal(err)
	}
	root := inside + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "unintended"
	r := &Runner{home: f.dir}
	if err := WithIsolatedHomes(root)(r); !errorCode(err, "configuration_invalid") {
		t.Fatal("noncanonical run-home parent accepted", err)
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "unintended")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("option created the lexical path", err)
	}
}

func TestHomeLoginRevisionFollowsOrdinaryAtomicPublications(t *testing.T) {
	newIsolatedHomeFixture(t)
	path := filepath.Join(t.TempDir(), "ordinary-state")
	publish := func() {
		t.Helper()
		if err := writeAtomic(path, []byte("shared marker")); err != nil {
			t.Fatal(err)
		}
	}
	read := func() homeLoginSnapshot {
		t.Helper()
		snapshot, err := readSharedSnapshot(path, os.Stat)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = snapshot.file.Close() })
		return snapshot
	}
	publish()
	first, same := read(), read()
	if matches, err := sameHomeLoginRevision(first.file, same.file); err != nil || !matches {
		t.Fatal("ordinary reads of the same publication disagree", err)
	}
	publish()
	second := read()
	if !bytes.Equal(first.data, second.data) {
		t.Fatal("fixture publications used different contents")
	}
	if matches, err := sameHomeLoginRevision(first.file, second.file); err != nil || matches {
		t.Fatal("equal content concealed a new publication", err)
	}
}

func TestRunnerWritesBackAfterOutputCollectionCancellation(t *testing.T) {
	f := newIsolatedHomeFixture(t)
	shared := filepath.Join(f.dir, "shared")
	name := ".coderabbit/machine-id"
	if err := writeAtomic(filepath.Join(shared, name), []byte("original")); err != nil {
		t.Fatal(err)
	}
	r, err := New(f.manager, f.executable(t, "printf refreshed > \"$HOME/.coderabbit/machine-id\"; exit 0"), map[string]string{"HOME": shared}, WithIsolatedHomes(filepath.Join(f.dir, "homes")))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := r.runWithCompletion(ctx, f.dir, nil, 1024, 1024, nil, nil, func([]byte, bool) { cancel() })
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("collection callback did not cancel the command context")
	}
	if result.err != nil || !result.capture.Exited || result.capture.ExitCode != 0 || result.commandContextErr != nil {
		t.Fatalf("clean completion lost after output collection: %+v", result)
	}
	if body, err := os.ReadFile(filepath.Join(shared, name)); err != nil || string(body) != "refreshed" {
		t.Fatal("clean writeback was discarded", err)
	}
}
