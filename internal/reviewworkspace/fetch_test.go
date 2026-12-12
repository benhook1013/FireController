package reviewworkspace

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const fetchCandidate = "0123456789abcdef0123456789abcdef01234567"
const fetchBase = "89abcdef0123456789abcdef0123456789abcdef"

func TestFetchRetriesEmptyCacheWithoutDiscoveringParentRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("controlled Git wrapper requires Unix execution")
	}
	executable, err := exec.LookPath("git")
	if err != nil {
		t.Skip("real Git unavailable")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("controlled Git wrapper requires Python")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(directory string, args ...string) string {
		t.Helper()
		command := exec.Command(executable, args...)
		command.Dir = directory
		command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid"}
		value, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("owned fixture Git: %v %s", err, value)
		}
		return strings.TrimSpace(string(value))
	}
	source, parent := filepath.Join(dir, "source"), filepath.Join(dir, "parent.git")
	git(dir, "init", "--quiet", "--template=", source)
	file := filepath.Join(source, "source.txt")
	if err := os.WriteFile(file, []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(source, "add", "source.txt")
	git(source, "commit", "--quiet", "-m", "base")
	base := git(source, "rev-parse", "HEAD")
	git(dir, "clone", "--quiet", "--bare", "--template=", source, parent)
	if err := os.WriteFile(file, []byte("candidate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(source, "commit", "--quiet", "-am", "candidate")
	candidate := git(source, "rev-parse", "HEAD")
	flag, log := filepath.Join(dir, "failed-init"), filepath.Join(dir, "calls.jsonl")
	wrapper := filepath.Join(dir, "controlled-git")
	script := fmt.Sprintf(`#!%s
import json,os,sys
from pathlib import Path
a=sys.argv[1:]
with open(%q,'a') as log: log.write(json.dumps(a)+'\n')
if 'init' in a and not Path(%q).exists():
 Path(a[-1], 'setup-progress').touch()
 Path(%q).touch()
 sys.exit(91)
if 'fetch' in a:
 i=a.index('fetch')
 if a[i:]!=['fetch','--no-tags','--no-recurse-submodules','--no-write-fetch-head','--','https://github.com/owner/repo.git',%q,%q]:sys.exit(92)
 a[i+5]=%q
 a=['-c','protocol.file.allow=always']+a
for arg in a:
 if '://' in arg:sys.exit(93)
os.execv(%q,[%q]+a)
`, python, log, flag, flag, candidate, base, source, executable, executable)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	manager, err := New(filepath.Join(parent, "owned"), wrapper)
	if err != nil {
		t.Fatal(err)
	}
	cache, _ := manager.CachePath(77)
	if err := manager.Fetch(context.Background(), 77, "owner/repo", candidate, base, ""); !errors.Is(err, errMaterialize) {
		t.Fatalf("injected initialization failure: %v", err)
	}
	if _, err := os.Stat(flag); err != nil {
		t.Fatal("controlled init did not write its partial state")
	}
	entries, err := os.ReadDir(cache)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed init did not leave the expected empty cache: %v %v", entries, err)
	}
	if err := manager.Fetch(context.Background(), 77, "owner/repo", candidate, base, ""); err != nil {
		t.Fatalf("empty cache retry failed: %v", err)
	}
	if git(dir, "--git-dir="+cache, "rev-parse", "--is-bare-repository") != "true" {
		t.Fatal("retry did not initialize the exact cache")
	}
	for _, sha := range []string{candidate, base} {
		if git(dir, "--git-dir="+cache, "rev-parse", "--verify", sha+"^{commit}") != sha {
			t.Fatal("cache lost its pinned source object")
		}
	}
	probe := exec.Command(executable, "--git-dir="+parent, "cat-file", "-e", candidate+"^{commit}")
	if probe.Run() == nil {
		t.Fatal("fetch inherited and modified its parent repository")
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var args []string
		if json.Unmarshal([]byte(line), &args) != nil {
			t.Fatal("invalid controlled Git log")
		}
		root := filepath.Dir(filepath.Dir(cache))
		dirs, command := fetchTestGitDirOptions(t, args)
		if command[0] == "init" {
			assertFetchOwnedInit(t, args, dirs, command, root, cache)
		} else {
			assertFetchOwnedGitDir(t, args, root, cache)
		}
	}
}

const syntheticFetchToken = "operator-private-token"

type fetchFixture struct {
	manager         *Manager
	root, log       string
	candidate, base string
}

// shellQuoteFetchFixture preserves the stock executable's path as one shell word.
func shellQuoteFetchFixture(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func newFetchFixture(t *testing.T, behavior string) fetchFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake Git scripts require a Unix shell")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitPath := filepath.Join(dir, "fake-git")
	log := filepath.Join(dir, "args.log")
	stock, err := exec.LookPath("git")
	if err != nil {
		t.Skip("stock Git unavailable")
	}
	source := filepath.Join(dir, "source")
	fetchFixtureGit(t, dir, "init", "--quiet", "--template=", source)
	file := filepath.Join(source, "content.txt")
	if err := os.WriteFile(file, []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fetchFixtureGit(t, source, "add", "content.txt")
	fetchFixtureGit(t, source, "commit", "--quiet", "-m", "base")
	base := fetchFixtureGit(t, source, "rev-parse", "HEAD")
	if err := os.WriteFile(file, []byte("candidate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fetchFixtureGit(t, source, "commit", "--quiet", "-am", "candidate")
	candidate := fetchFixtureGit(t, source, "rev-parse", "HEAD")
	encodedFixture := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + syntheticFetchToken))
	wantAuth := "Authorization: Basic " + encodedFixture
	fetchedCandidate, fetchPrefix, fetchSuffix := candidate, "exec ", ""
	if behavior == "base-only" {
		fetchedCandidate, behavior, fetchPrefix = base, "", ""
		fetchSuffix = "\n  : > " + shellQuoteFetchFixture(filepath.Join(dir, "base-only-transferred"))
	}
	script := fmt.Sprintf(`auth=unexpected
if [ "${GIT_CONFIG_COUNT-unset}|${GIT_CONFIG_KEY_0-unset}|${GIT_CONFIG_VALUE_0-unset}" = "unset|unset|unset" ]; then
  auth=absent
elif [ "${GIT_CONFIG_COUNT-unset}" = 1 ] && [ "${GIT_CONFIG_KEY_0-unset}" = http.extraHeader ] && [ "${GIT_CONFIG_VALUE_0-unset}" = %q ]; then
  auth=synthetic
fi
(
  argc=$#
  for arg do
    case "$arg" in *%q*|*%q*|"Authorization:"*|http.extraHeader=Authorization:*) set -- "$@" '[redacted]' ;; *) set -- "$@" "$arg" ;; esac
  done
  shift "$argc"
  printf '%%s\000' CALL "$auth" "$(pwd -P)" "$argc" "$@"
) >> %s
argc=$#
i=0
found_fetch=false
for arg do
  if [ "$arg" = fetch ]; then
    found_fetch=true
    break
  fi
  set -- "$@" "$arg"
  i=$((i+1))
done
if "$found_fetch"; then
  [ "$((argc-i))" -eq 8 ] || exit 92
  (
    shift "$i"
    [ "$1" = fetch ] && [ "$2" = --no-tags ] && [ "$3" = --no-recurse-submodules ] &&
    [ "$4" = --no-write-fetch-head ] && [ "$5" = -- ] &&
    { [ "$6" = https://github.com/owner/repo.git ] || [ "$6" = https://github.com/org_name/re.po.git ]; } &&
    [ "$7" = %q ] && [ "$8" = %q ]
  ) || exit 92
  %s
  shift "$argc"
  %s%s -c protocol.file.allow=always -c fetch.unpackLimit=1 -c pack.writeReverseIndex=false "$@" fetch --no-tags --no-recurse-submodules --no-write-fetch-head -- %s %q %q%s
  exit 0
fi
shift "$argc"
for arg do
  case "$arg" in *://*) exit 93 ;; esac
done
exec %s "$@"
`, wantAuth, syntheticFetchToken, encodedFixture, shellQuoteFetchFixture(log), candidate, base, behavior, fetchPrefix, shellQuoteFetchFixture(stock), shellQuoteFetchFixture(source), fetchedCandidate, base, fetchSuffix, shellQuoteFetchFixture(stock))
	if err := os.WriteFile(gitPath, []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "private-data|Authorization-fixture")
	manager, err := New(root, gitPath)
	if err != nil {
		t.Fatal(err)
	}
	return fetchFixture{manager: manager, root: root, log: log, candidate: candidate, base: base}
}

func (f fetchFixture) fetch(ctx context.Context, repositoryID int64, repo, candidate, base, token string) error {
	return f.manager.Fetch(ctx, repositoryID, repo, candidate, base, token)
}

type fetchCallRecord struct {
	auth string
	dir  string
	args []string
}

func (f fetchFixture) callRecords(t *testing.T) []fetchCallRecord {
	t.Helper()
	raw, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 || raw[len(raw)-1] != 0 {
		t.Fatal("truncated private fake-git record")
	}
	var result []fetchCallRecord
	for fields := strings.Split(string(raw[:len(raw)-1]), "\x00"); len(fields) != 0; {
		if len(fields) < 4 || fields[0] != "CALL" {
			t.Fatal("bad private fake-git record")
		}
		argc, err := strconv.Atoi(fields[3])
		if err != nil || argc < 0 || argc > len(fields)-4 {
			t.Fatal("bad private fake-git argument count")
		}
		result = append(result, fetchCallRecord{auth: fields[1], dir: fields[2], args: fields[4 : 4+argc : 4+argc]})
		fields = fields[4+argc:]
	}
	return result
}

func (f fetchFixture) calls(t *testing.T) [][]string {
	t.Helper()
	var args [][]string
	for _, call := range f.callRecords(t) {
		args = append(args, call.args)
	}
	return args
}

func TestFetchUsesFixedURLPinnedObjectsAndPrivateTokenEnvironment(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "88")
	t.Setenv("GIT_CONFIG_KEY_0", "ambient.key")
	t.Setenv("GIT_CONFIG_VALUE_0", "ambient-secret")
	f := newFetchFixture(t, ":")
	const token = syntheticFetchToken
	if err := f.fetch(context.Background(), 41, "owner/repo", f.candidate, f.base, token); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	records := f.callRecords(t)
	cache := filepath.Join(f.root, "repositories", "41.git")
	var fetchCall []string
	var fetchRecord fetchCallRecord
	var scratch string
	initTargets := make(map[string]int)
	configPrefix := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.autocrlf=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "credential.helper=", "-c", "http.followRedirects=false"}
	for _, record := range records {
		call := record.args
		if !hasPrefix(call, configPrefix) {
			t.Fatalf("Git command omitted fixed isolation config: %q", call)
		}
		dirs, command := fetchTestGitDirOptions(t, call)
		if command[0] == "init" {
			initTargets[assertFetchOwnedInit(t, call, dirs, command, f.root, cache)]++
			continue
		}
		dir := assertFetchOwnedGitDir(t, call, f.root, cache)
		if command[0] == "fetch" {
			if fetchCall != nil {
				t.Fatalf("unexpected second fetch: %q", call)
			}
			fetchCall, scratch, fetchRecord = command, dir, record
		}
	}
	if fetchCall == nil || len(initTargets) != 2 || initTargets[cache] != 0 || initTargets[scratch] != 1 {
		t.Fatalf("expected a staged cache init and a separate fetched scratch init: %v, fetch=%q", initTargets, fetchCall)
	}
	want := []string{"fetch", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--", "https://github.com/owner/repo.git", f.candidate, f.base}
	if !equalStrings(fetchCall, want) {
		t.Fatalf("fetch vector omitted or changed pinned inputs: %q", fetchCall)
	}
	for _, record := range records {
		call := record.args
		if containsSequence(call, []string{"[redacted]"}) {
			t.Fatal("token or authorization was passed in argv")
		}
	}
	if len(records) < 5 {
		t.Fatalf("expected init, bare check, fetch and two object checks; got %d", len(records))
	}
	// Fetch has already removed its scratch child; resolve its surviving root.
	rootDir, err := filepath.EvalSymlinks(f.root)
	scratchRelative, relErr := filepath.Rel(f.root, scratch)
	if err != nil || relErr != nil || fetchRecord.dir != filepath.Join(rootDir, scratchRelative) || fetchRecord.auth != "synthetic" {
		t.Fatal("the pinned scratch fetch did not receive its isolated synthetic authorization configuration")
	}
	for _, record := range records {
		_, command := fetchTestGitDirOptions(t, record.args)
		wantAuth := "absent"
		if command[0] == "fetch" {
			wantAuth = "synthetic"
		}
		if record.auth != wantAuth {
			t.Fatalf("unexpected authorization class for %s: %s", command[0], record.auth)
		}
	}
	encodedToken := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	if data, err := os.ReadFile(filepath.Join(f.root, "repositories", "41.git", "config")); err != nil ||
		strings.Contains(string(data), token) || strings.Contains(string(data), encodedToken) || strings.Contains(string(data), "github.com") {
		t.Fatalf("stock Git persisted credentials or a remote: %v", err)
	}
	info, err := os.Stat(filepath.Join(f.root, "repositories", "41.git"))
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("cache directory is not private: info=%v err=%v", info, err)
	}
}

func TestFetchPublicModeNoTokenAndExistingCacheReuse(t *testing.T) {
	f := newFetchFixture(t, ":")
	if err := f.fetch(context.Background(), 42, "org_name/re.po", f.candidate, f.base, ""); err != nil {
		t.Fatal(err)
	}
	first := len(f.calls(t))
	if err := f.fetch(context.Background(), 42, "org_name/re.po", f.candidate, f.base, ""); err != nil {
		t.Fatalf("refresh existing cache: %v", err)
	}
	calls := f.calls(t)
	if first == 0 || len(calls) <= first {
		t.Fatalf("existing cache not refreshed: first=%d all=%d", first, len(calls))
	}
	for _, call := range calls[first:] {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "init --bare") {
			t.Fatalf("existing bare cache reinitialized: %q", call)
		}
	}
	for _, record := range f.callRecords(t) {
		if record.auth != "absent" {
			t.Fatal("public fetch received authorization configuration")
		}
	}
}

func TestFetchValidationDoesNotTouchCacheOrRunGit(t *testing.T) {
	f := newFetchFixture(t, ":")
	tests := []struct {
		name                         string
		id                           int64
		repo, candidate, base, token string
	}{
		{"bad id", 0, "owner/repo", f.candidate, f.base, ""},
		{"extra path", 5, "owner/repo/name", f.candidate, f.base, ""},
		{"url injection", 5, "owner/repo?x=1", f.candidate, f.base, ""},
		{"dot owner", 5, ".../repo", f.candidate, f.base, ""},
		{"bad sha", 5, "owner/repo", "HEAD", f.base, ""},
		{"token newline", 5, "owner/repo", f.candidate, f.base, "secret\nheader"},
		{"token control", 5, "owner/repo", f.candidate, f.base, "secret\x7f"},
		{"token too long", 5, "owner/repo", f.candidate, f.base, strings.Repeat("x", 257)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := f.fetch(context.Background(), test.id, test.repo, test.candidate, test.base, test.token); !errors.Is(err, errInput) {
				t.Fatalf("invalid input error=%v", err)
			}
		})
	}
	if _, err := os.Stat(f.log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid inputs invoked Git: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "repositories")); err != nil {
		t.Fatalf("manager layout missing: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(f.root, "repositories"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("invalid inputs touched cache: %v %v", entries, err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.fetch(canceled, 70, "owner/repo", f.candidate, f.base, ""); !errors.Is(err, errMaterialize) || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled fetch result: %v", err)
	}
	entries, err = os.ReadDir(filepath.Join(f.root, "repositories"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("pre-canceled fetch touched cache: %v %v", entries, err)
	}
}

func TestFixedBareInitializationVectorUsesOnlyTemporaryDirectory(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache.git")
	args := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.autocrlf=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "credential.helper=", "-c", "http.followRedirects=false", "init", "--bare", "--template=", "--", cache}
	command := exec.Command(gitPath, args...)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("temporary bare init vector: %v %s", err, output)
	}
	verify := exec.Command(gitPath, "--git-dir", cache, "rev-parse", "--is-bare-repository")
	verify.Env = command.Env
	if output, err := verify.Output(); err != nil || strings.TrimSpace(string(output)) != "true" {
		t.Fatalf("temporary cache not bare: %v %q", err, output)
	}
	remote := exec.Command(gitPath, "--git-dir", cache, "remote")
	remote.Env = command.Env
	if output, err := remote.Output(); err != nil || len(output) != 0 {
		t.Fatalf("bare initialization unexpectedly configured a remote: %v %q", err, output)
	}
}

func TestFetchRejectsNonBareAndSymlinkCacheWithoutReplacing(t *testing.T) {
	dir := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	root := filepath.Join(dir, "private-data")
	manager, err := New(root, gitPath)
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(root, "repositories", "43.git")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(cache, "preserved-invalid-state")
	if err := os.WriteFile(sentinel, []byte("preserve me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.Fetch(context.Background(), 43, "owner/repo", fetchCandidate, fetchBase, ""); !errors.Is(err, errMaterialize) {
		t.Fatalf("non-bare cache result: %v", err)
	}
	entries, err := os.ReadDir(cache)
	value, readErr := os.ReadFile(sentinel)
	if err != nil || len(entries) != 1 || readErr != nil || string(value) != "preserve me" {
		t.Fatalf("nonempty invalid cache changed: %v %v %v", entries, err, readErr)
	}
	if runtime.GOOS != "windows" {
		f2 := newFetchFixture(t, ":")
		target := filepath.Join(f2.root, "do-not-touch")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(f2.root, "repositories", "44.git")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := f2.fetch(context.Background(), 44, "owner/repo", f2.candidate, f2.base, ""); !errors.Is(err, errConfiguration) {
			t.Fatalf("symlink cache result: %v", err)
		}
		if _, err := os.Stat(f2.log); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("symlink cache invoked Git: %v", err)
		}
		entries, err := os.ReadDir(target)
		if err != nil || len(entries) != 0 {
			t.Fatalf("symlink target changed: %v %v", entries, err)
		}
	}
}

func TestFetchFixtureForwardsBothGitDirectoryForms(t *testing.T) {
	f := newFetchFixture(t, "")
	for _, split := range []bool{false, true} {
		bare := filepath.Join(t.TempDir(), "fixture.git")
		fetchFixtureGit(t, filepath.Dir(bare), "init", "--quiet", "--bare", "--template=", "--", bare)
		args := []string{"--git-dir=" + bare}
		if split {
			args = []string{"--git-dir", bare}
		}
		args = append(args, "fetch", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--", "https://github.com/owner/repo.git", f.candidate, f.base)
		// The wrapper substitutes its local fixture source: no network call.
		if _, err := f.manager.fetchOutput(t.Context(), filepath.Dir(bare), "", args...); err != nil {
			t.Fatalf("wrapper refused split=%v: %v", split, err)
		}
		if got := fetchFixtureGit(t, filepath.Dir(bare), "--git-dir="+bare, "rev-parse", f.candidate+"^{commit}"); got != f.candidate {
			t.Fatal("fixture fetch used the wrong destination")
		}
	}
}

func TestFetchRejectsSuccessfulTransferOfOnlyTheBase(t *testing.T) {
	f := newFetchFixture(t, "base-only")
	if f.candidate == f.base {
		t.Fatal("fixture must select distinct commits")
	}
	if err := f.fetch(t.Context(), 77, "owner/repo", f.candidate, f.base, ""); !errors.Is(err, errMaterialize) {
		t.Fatalf("Fetch accepted a transfer missing its candidate: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.root), "base-only-transferred")); err != nil {
		t.Fatal("controlled base-only transfer did not succeed", err)
	}
	cache, err := f.manager.CachePath(77)
	if err != nil {
		t.Fatal(err)
	}
	published, err := os.ReadDir(filepath.Join(cache, "objects", "pack"))
	if err != nil || len(published) != 0 {
		t.Fatalf("unqualified pack reached the shared cache: %v %v", published, err)
	}
}

func TestFetchVerifiesExactFetchedCommitsWithoutFallback(t *testing.T) {
	executable, err := exec.LookPath("git")
	if err != nil {
		t.Skip("stock Git unavailable")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(filepath.Join(root, "manager"), executable)
	if err != nil {
		t.Fatal(err)
	}
	source, checkout := filepath.Join(root, "source"), filepath.Join(root, "bare")
	fetchFixtureGit(t, root, "init", "--quiet", "--template=", "--", source)
	fetchFixtureGit(t, source, "commit", "--quiet", "--allow-empty", "-m", "base fixture")
	base := fetchFixtureGit(t, source, "rev-parse", "HEAD")
	fetchFixtureGit(t, source, "commit", "--quiet", "--allow-empty", "-m", "next fixture")
	candidate := fetchFixtureGit(t, source, "rev-parse", "HEAD")
	fetchFixtureGit(t, root, "init", "--quiet", "--bare", "--template=", "--", checkout)
	gitDir := "--git-dir=" + checkout
	fetch := func(sha string) {
		t.Helper()
		fetchFixtureGit(t, root, "-c", "protocol.file.allow=always", gitDir, "fetch",
			"--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--", source, sha)
	}
	// A valid local fetch for an earlier selection is not evidence for a
	// later comparison. Use stock Git for both and invoke the same
	// post-fetch closure validator used by the production scratch sequence.
	fetch(base)
	if got := fetchFixtureGit(t, root, gitDir, "rev-parse", "--verify", base+"^{commit}"); got != base || candidate == base {
		t.Fatal("fixture requires two distinct source commits and one exact retained commit")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var observed [][]string
	output := func(args ...string) (string, error) {
		observed = append(observed, append([]string(nil), args...))
		return m.fetchOutput(ctx, checkout, "", args...)
	}
	if err := checkFetchObjectClosure(output, checkout, candidate, base); !errors.Is(err, errMaterialize) {
		t.Fatalf("post-fetch validator accepted an unobserved candidate: %v", err)
	}
	want := [][]string{
		{gitDir, "rev-parse", "--is-bare-repository"},
		{gitDir, "rev-parse", "--is-shallow-repository"},
		{gitDir, "rev-parse", "--verify", candidate + "^{commit}"},
	}
	if !reflect.DeepEqual(observed, want) {
		t.Fatalf("expected exact candidate verification after successful setup and fetch, got %v", observed)
	}
	wrongCandidate := func(args ...string) (string, error) {
		if reflect.DeepEqual(args, want[2]) {
			return base, nil
		}
		return output(args...)
	}
	if err := checkFetchObjectClosure(wrongCandidate, checkout, candidate, base); !errors.Is(err, errMaterialize) {
		t.Fatalf("post-fetch validator accepted a different successful rev-parse result: %v", err)
	}
	fetch(candidate)
	fresh, stopFresh := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopFresh()
	ctx = fresh
	observed = nil
	if err := checkFetchObjectClosure(output, checkout, candidate, base); err != nil {
		t.Fatalf("post-fetch validator refused the exact valid pair: %v", err)
	}
	want = append(want, []string{gitDir, "rev-parse", "--verify", base + "^{commit}"},
		[]string{gitDir, "rev-list", "--objects", "--missing=error", "--quiet", candidate, base})
	if !reflect.DeepEqual(observed, want) {
		t.Fatalf("exact closure used a fallback or skipped a required check: %v", observed)
	}
	observed = nil
	closureFailure := func(args ...string) (string, error) {
		if reflect.DeepEqual(args, want[len(want)-1]) {
			observed = append(observed, args)
			return "", fmt.Errorf("%w: decoding closure failed", errMaterialize)
		}
		return output(args...)
	}
	if err := checkFetchObjectClosure(closureFailure, checkout, candidate, base); !errors.Is(err, errMaterialize) || !reflect.DeepEqual(observed, want) {
		t.Fatalf("a failed closure walk must refuse the otherwise exact pair: %v, %v", err, observed)
	}
}

func TestFetchCancellationBoundsAndCooperativeSerialization(t *testing.T) {
	entered := filepath.Join(t.TempDir(), "fetch-entered")
	f := newFetchFixture(t, ": > "+shellQuoteFetchFixture(entered)+"; exec sleep 30")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	exited := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			t.Error("cancelled fixture fetch did not exit before fixture cleanup")
		}
	})
	go func() { defer close(exited); done <- f.fetch(ctx, 51, "owner/repo", f.candidate, f.base, "") }()
	startLimit := time.NewTimer(5 * time.Second)
	defer startLimit.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("fetch exited before entering wrapper: %v", err)
		case <-startLimit.C:
			t.Fatal("fetch wrapper was not entered")
		case <-ticker.C:
		}
	}
	// The earlier transfer remains held inside the local fixture until
	// canceled. A caller waiting on the same cache cannot report it ready.
	waiting, stopWaiting := context.WithTimeout(t.Context(), 150*time.Millisecond)
	waitErr := f.fetch(waiting, 51, "owner/repo", f.candidate, f.base, "")
	stopWaiting()
	if !errors.Is(waitErr, context.DeadlineExceeded) || !errors.Is(waitErr, errMaterialize) {
		t.Fatalf("waiting fetch returned before the cache was usable: %v", waitErr)
	}
	waitingFetches := 0
	for _, call := range f.calls(t) {
		if containsSequence(call, []string{"fetch", "--no-tags"}) {
			waitingFetches++
		}
	}
	if waitingFetches != 1 {
		t.Fatalf("a waiting caller started a transfer: got %d fetch invocations", waitingFetches)
	}
	select {
	case err := <-done:
		t.Fatalf("first fetch stopped before its explicit cancellation: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, errMaterialize) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled fetch result: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("entered fetch did not stop after cancellation")
	}

	f2 := newFetchFixture(t, "sleep 0.1")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = f2.fetch(context.Background(), 52, "owner/repo", f2.candidate, f2.base, "")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent fetch %d: %v", i, err)
		}
	}
	var initCount, fetchCount int
	for _, call := range f2.calls(t) {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, " init --bare") && filepath.Base(call[len(call)-1]) == ".fetch-cache" {
			initCount++
		}
		if strings.Contains(joined, " fetch --no-tags") {
			fetchCount++
		}
	}
	if initCount != 1 || fetchCount != 1 {
		t.Fatalf("serialized shared cache operations init=%d fetch=%d calls=%q", initCount, fetchCount, f2.calls(t))
	}
}

func TestFetchBoundsBothOutputStreamsAndReturnsSafeFailures(t *testing.T) {
	large := strings.Repeat("x", fetchOutputLimit+1)
	for _, test := range []struct{ name, script string }{
		{"stdout", fmt.Sprintf("printf '%%s' %q", large)},
		{"stderr", fmt.Sprintf("printf '%%s' %q >&2", large)},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFetchFixture(t, test.script)
			started := time.Now()
			err := f.fetch(context.Background(), 61, "owner/repo", f.candidate, f.base, "operator-secret")
			if !errors.Is(err, errMaterialize) || time.Since(started) > 4*time.Second {
				t.Fatalf("oversized fetch result=%v duration=%s", err, time.Since(started))
			}
			if strings.Contains(err.Error(), f.root) || strings.Contains(err.Error(), "operator-secret") || strings.Contains(err.Error(), strings.Repeat("x", 32)) {
				t.Fatalf("unsafe failure: %v", err)
			}
		})
	}
}

func containsSequence(haystack, needle []string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func hasPrefix(value, prefix []string) bool {
	if len(value) < len(prefix) {
		return false
	}
	for i := range prefix {
		if value[i] != prefix[i] {
			return false
		}
	}
	return true
}
func suffixAfter(value []string, first string) []string {
	for i, item := range value {
		if item == first {
			return value[i:]
		}
	}
	return nil
}
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Inspect only global options, before the generated Git subcommand.
func fetchTestGitDirOptions(t *testing.T, args []string) ([]string, []string) {
	t.Helper()
	var dirs []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-c" || args[i] == "--git-dir":
			if i+1 >= len(args) {
				t.Fatalf("truncated global option: %q", args)
			}
			if args[i] == "--git-dir" {
				dirs = append(dirs, args[i+1])
			}
			i++
		case strings.HasPrefix(args[i], "--git-dir="):
			dirs = append(dirs, strings.TrimPrefix(args[i], "--git-dir="))
		case strings.HasPrefix(args[i], "-"):
			t.Fatalf("unexpected global option in captured command: %q", args)
		default:
			return dirs, args[i:]
		}
	}
	t.Fatalf("missing Git subcommand: %q", args)
	return nil, nil
}

func fetchTestScratchChild(root, path string) bool {
	rel, err := filepath.Rel(filepath.Join(root, "fetch-scratch"), path)
	parent, child, found := strings.Cut(rel, string(filepath.Separator))
	return err == nil && found && strings.HasPrefix(parent, "fetch-") &&
		strings.HasPrefix(child, ".fetch-") && !strings.ContainsRune(child, filepath.Separator)
}

func assertFetchOwnedInit(t *testing.T, args, dirs, command []string, root, cache string) string {
	t.Helper()
	if len(dirs) != 0 || len(command) != 5 ||
		!equalStrings(command[:4], []string{"init", "--bare", "--template=", "--"}) {
		t.Fatalf("init must name a single positional directory and no Git-dir override: %q", args)
	}
	dir := command[4]
	if dir != cache && !fetchTestScratchChild(root, dir) {
		t.Fatalf("init did not target the stable cache or an owned scratch child: %q", args)
	}
	return dir
}

func assertFetchOwnedGitDir(t *testing.T, args []string, root, cache string) string {
	t.Helper()
	dirs, command := fetchTestGitDirOptions(t, args)
	if len(dirs) != 1 {
		t.Fatalf("expected one effective Git directory before the subcommand: %q", args)
	}
	dir := dirs[0]
	if dir == cache {
		if command[0] == "fetch" {
			t.Fatal("network fetch targeted stable cache")
		}
		return dir
	}
	if fetchTestScratchChild(root, dir) {
		return dir
	}
	// Verification uses a sealed sibling, not the fetch repository.
	sealedParent := filepath.Dir(dir)
	rel, err := filepath.Rel(filepath.Join(root, "fetch-scratch"), sealedParent)
	parent, sealed, found := strings.Cut(rel, string(filepath.Separator))
	if err == nil && found && strings.HasPrefix(parent, "fetch-") &&
		strings.HasPrefix(sealed, ".sealed-fetch-") && !strings.ContainsRune(sealed, filepath.Separator) {
		switch command[0] {
		case "index-pack":
			if filepath.Base(dir) == ".no-object-database" {
				return dir
			}
		case "rev-parse", "rev-list":
			if filepath.Base(dir) == "sealed.git" {
				return dir
			}
		}
	}
	t.Fatalf("Git directory is outside the owned scratch layout: %q", args)
	return ""
}
