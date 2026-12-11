package reviewworkspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type realFetchFixture struct {
	manager                         *Manager
	source, cache, log, git, python string
	base, candidate                 string
}

func workspaceFixtureShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func fetchFixtureGit(t *testing.T, directory string, args ...string) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("real Git unavailable")
	}
	command := exec.Command(git, append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
	command.Dir = directory
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"}
	body, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("private fixture Git failed: %v %s", err, body)
	}
	return strings.TrimSpace(string(body))
}

func realFetch(t *testing.T, rejectNetwork bool, provisionLocal bool) realFetchFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("controlled local Git requires Unix")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git unavailable")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python unavailable")
	}
	dir := canonicalFetchTempDir(t)
	source := filepath.Join(dir, "source")
	fetchFixtureGit(t, dir, "init", "--quiet", "--template=", source)
	path := filepath.Join(source, "source.txt")
	if err := os.WriteFile(path, []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fetchFixtureGit(t, source, "add", "source.txt")
	fetchFixtureGit(t, source, "commit", "--quiet", "-m", "base")
	base := fetchFixtureGit(t, source, "rev-parse", "HEAD")
	if err := os.WriteFile(path, []byte("candidate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fetchFixtureGit(t, source, "commit", "--quiet", "-am", "candidate")
	candidate := fetchFixtureGit(t, source, "rev-parse", "HEAD")
	root, log := filepath.Join(dir, "owned"), filepath.Join(dir, "calls.jsonl")
	wrapper := filepath.Join(dir, "controlled-git")
	script := fmt.Sprintf(`import json,os,subprocess,sys
a=sys.argv[1:]
record={'args':a}
if 'fetch' in a:
 gitdir=next(x for x in a if x.startswith('--git-dir='))
 record['prior_refs']=subprocess.check_output([%q,gitdir,'for-each-ref','--format=%%(refname):%%(objectname)'],text=True).splitlines()
with open(%q,'a') as out:out.write(json.dumps(record)+'\n')
if 'fetch' in a:
 if %s:sys.exit(93)
 i=a.index('fetch')
 j=a.index('--',i+1)
 if a[i+1:i+4]!=['--no-tags','--no-recurse-submodules','--no-write-fetch-head']:sys.exit(94)
 if any(not opt.startswith('--negotiation-tip=') for opt in a[i+4:j]):sys.exit(94)
 if a[j+1]!='https://github.com/owner/repo.git':sys.exit(94)
 a[j+1]=%q
 a=['-c','protocol.file.allow=always']+a
os.execv(%q,[%q]+a)
`, git, log, map[bool]string{true: "True", false: "False"}[rejectNetwork], source, git, git)
	pythonScript := filepath.Join(dir, "controlled-git.py")
	if err := os.WriteFile(pythonScript, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	launcher := "#!/bin/sh\nexec " + workspaceFixtureShellQuote(python) + " " + workspaceFixtureShellQuote(pythonScript) + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	manager, err := New(root, wrapper)
	if err != nil {
		t.Fatal(err)
	}
	cache, _ := manager.CachePath(77)
	fetchFixtureGit(t, dir, "init", "--quiet", "--bare", "--template=", cache)
	if err := os.Chmod(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	fetchFixtureGit(t, dir, "--git-dir="+cache, "config", "fetch.unpackLimit", "1")
	if provisionLocal {
		if err := os.CopyFS(filepath.Join(cache, "objects"), os.DirFS(filepath.Join(source, ".git", "objects"))); err != nil {
			t.Fatal(err)
		}
	}
	return realFetchFixture{manager: manager, source: source, cache: cache, log: log, git: git, python: python, base: base, candidate: candidate}
}

func (f realFetchFixture) fetchCalls(t *testing.T) []struct {
	Args      []string `json:"args"`
	PriorRefs []string `json:"prior_refs"`
} {
	t.Helper()
	body, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatal(err)
	}
	var calls []struct {
		Args      []string `json:"args"`
		PriorRefs []string `json:"prior_refs"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var record struct {
			Args      []string `json:"args"`
			PriorRefs []string `json:"prior_refs"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if suffixAfter(record.Args, "fetch") != nil {
			calls = append(calls, record)
		}
	}
	return calls
}

func TestFetchCachedCompleteClosureSkipsNetworkAndPinsExactObjects(t *testing.T) {
	f := realFetch(t, true, true)
	quarantine := filepath.Join(f.manager.root, "fetch-scratch")
	for i := range maxQuarantinedFetches {
		if err := os.MkdirAll(filepath.Join(quarantine, fmt.Sprintf("fetch-retained-%d", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := f.manager.Fetch(context.Background(), 77, "owner/repo", f.candidate, f.base, "private-fixture-token"); err != nil {
		t.Fatal(err)
	}
	if len(f.fetchCalls(t)) != 0 {
		t.Fatal("complete cache attempted network")
	}
	dirs, err := fetchScratchDirs(quarantine)
	if err != nil || len(dirs) != maxQuarantinedFetches {
		t.Fatalf("warm closure did not bypass scratch allocation/cleanup: %v %v", dirs, err)
	}

	for ref, sha := range map[string]string{"candidate": f.candidate, "base": f.base} {
		if got := fetchFixtureGit(t, f.source, "--git-dir="+f.cache, "rev-parse", "refs/firecontroller/cache/"+ref); got != sha {
			t.Fatal("private pin differs from selected source")
		}
	}
	config, err := os.ReadFile(filepath.Join(f.cache, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), "private-fixture-token") || strings.Contains(string(config), "Authorization") || strings.Contains(string(config), "github.com") {
		t.Fatal("credentials or remote were persisted")
	}
}

func TestFetchReclaimsDisposedCopiesBeforeCheckoutAndKeepsUnprovenResidue(t *testing.T) {
	f := realFetch(t, false, false)
	quarantine := filepath.Join(f.manager.root, "fetch-scratch")
	legacy := filepath.Join(quarantine, "fetch-retained")
	retired := filepath.Join(quarantine, disposedFetchScratchPrefix+"fixture")
	for _, path := range []string{legacy, retired} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.manager.Fetch(t.Context(), 77, "owner/repo", f.candidate, f.base, ""); err != nil {
		t.Fatal(err)
	}
	dirs, err := fetchScratchDirs(quarantine)
	if err != nil || len(dirs) > 3 || !slices.Contains(dirs, filepath.Base(legacy)) || !slices.Contains(dirs, filepath.Base(retired)) {
		t.Fatalf("fetch changed unrelated scratch or retained too many entries: %v, %v", dirs, err)
	}
	for _, name := range dirs {
		if name != filepath.Base(legacy) && !strings.HasPrefix(name, disposedFetchScratchPrefix) {
			t.Fatalf("successful fetch left unproved new scratch: %q", name)
		}
	}
	lease, err := lockFetchScratch(t.Context(), quarantine)
	if err != nil {
		t.Fatal(err)
	}
	err = f.manager.pruneRetainedFetchScratch(t.Context())
	if closeErr := lease.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	for _, path := range []string{legacy, retired} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("busy maintenance touched scratch", err)
		}
	}
	if err := f.manager.pruneRetainedFetchScratch(t.Context()); !errors.Is(err, errMaterialize) {
		t.Fatalf("unproven residue was not counted: %v", err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("unproven writer slot was removed: %v", err)
	}
	if dirs, err := fetchScratchDirs(quarantine); err != nil || len(dirs) != 1 || dirs[0] != filepath.Base(legacy) {
		t.Fatalf("maintenance did not remove all disposed residue: %v, %v", dirs, err)
	}
}

func TestColdFetchDoesNotReuseUnprovenScratchSlots(t *testing.T) {
	f := realFetch(t, false, false)
	quarantine := filepath.Join(f.manager.root, "fetch-scratch")
	for i := range maxQuarantinedFetches {
		if err := os.MkdirAll(filepath.Join(quarantine, fmt.Sprintf("fetch-retained-%d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.manager.Fetch(t.Context(), 77, "owner/repo", f.candidate, f.base, ""); !errors.Is(err, errMaterialize) || !strings.Contains(err.Error(), "quarantine slots are occupied") {
		t.Fatalf("unproven writes did not hold the cold-fetch slots: %v", err)
	}
	if calls := f.fetchCalls(t); len(calls) != 0 {
		t.Fatal("fetch started without a proved slot")
	}
	if dirs, err := fetchScratchDirs(quarantine); err != nil || len(dirs) != maxQuarantinedFetches {
		t.Fatalf("slot retention changed: %v, %v", dirs, err)
	}
}

// expiresAfterLeaseAdmission gives the open/try-lock path a deterministic
// deadline boundary without sleeping or depending on filesystem latency.
type expiresAfterLeaseAdmission struct {
	context.Context
	admitted bool
}

func (c *expiresAfterLeaseAdmission) Err() error {
	if c.admitted {
		return context.DeadlineExceeded
	}
	c.admitted = true
	return nil
}

func TestBusyFetchScratchLeasePreservesDeadlineClassification(t *testing.T) {
	quarantine := canonicalFetchTempDir(t)
	owner, err := lockFetchScratch(t.Context(), quarantine)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx := &expiresAfterLeaseAdmission{Context: t.Context()}
	if lease, err := lockFetchScratch(ctx, quarantine); lease != nil ||
		!errors.Is(err, errMaterialize) || !errors.Is(err, errFetchScratchLeaseBusy) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lease did not retain both deadline and contention: %v, %v", lease, err)
	}
}

func canonicalFetchTempDir(t *testing.T) string {
	t.Helper()
	// The manager rejects a symlinked root; a platform temp alias is not
	// part of the private fixture's intended ownership boundary.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPruneRetainedFetchScratchPreservesBusyDeadline(t *testing.T) {
	manager := &Manager{root: canonicalFetchTempDir(t)}
	quarantine := filepath.Join(manager.root, "fetch-scratch")
	if err := os.Mkdir(quarantine, 0o700); err != nil {
		t.Fatal(err)
	}
	owner, err := lockFetchScratch(t.Context(), quarantine)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx := &expiresAfterLeaseAdmission{Context: t.Context()}
	if err := manager.pruneRetainedFetchScratch(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cleanup lost the lease admission deadline: %v", err)
	}
}

// waitFetchScratch consults Done after the first lock attempt reports busy.
type observesFetchScratchWait struct {
	context.Context
	waiting chan struct{}
}

func (c observesFetchScratchWait) Done() <-chan struct{} {
	select {
	case <-c.waiting:
	default:
		close(c.waiting)
	}
	return c.Context.Done()
}

func TestFetchScratchWaitRetriesInFlight(t *testing.T) {
	quarantine := canonicalFetchTempDir(t)
	owner, err := lockFetchScratch(t.Context(), quarantine)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if owner != nil {
			_ = owner.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	waiting := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		lease, err := waitFetchScratch(observesFetchScratchWait{Context: ctx, waiting: waiting}, quarantine)
		if lease != nil {
			err = errors.Join(err, lease.Close())
		}
		result <- err
	}()
	select {
	case <-waiting:
	case err := <-result:
		t.Fatalf("lease wait exited without contending: %v", err)
	case <-ctx.Done():
		t.Fatal("lease wait did not observe contention")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	owner = nil
	if err := <-result; err != nil {
		t.Fatalf("in-flight wait did not take the released lease: %v", err)
	}
}

func TestFetchCachedClosureDoesNotWaitForSharedWriterLease(t *testing.T) {
	f := realFetch(t, true, true)
	quarantine := filepath.Join(f.manager.root, "fetch-scratch")
	if err := os.MkdirAll(quarantine, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockFetchScratch(t.Context(), quarantine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.manager.Fetch(ctx, 77, "owner/repo", f.candidate, f.base, "private-fixture-token"); err != nil {
		t.Fatalf("exact warm closure did not proceed while writer held its lease: %v", err)
	}
	if len(f.fetchCalls(t)) != 0 {
		t.Fatal("warm cache read attempted a network fetch")
	}
	for _, ref := range []string{"candidate", "base"} {
		path := filepath.Join(f.cache, "refs", "firecontroller", "cache", ref)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("warm cache read wrote advisory pin %s while writer held its lease: %v", ref, err)
		}
	}
}

func TestFetchVerifiedObjectsRemainUsableWithUnknownNegotiationLock(t *testing.T) {
	f := realFetch(t, true, true)
	const ref = "refs/firecontroller/cache/candidate"
	lock := filepath.Join(f.cache, filepath.FromSlash(ref)+".lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	const contents = "fixture lock owned elsewhere\n"
	if err := os.WriteFile(lock, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(lock)
	if err != nil {
		t.Fatal(err)
	}
	checkUntouched := func() {
		t.Helper()
		body, err := os.ReadFile(lock)
		after, statErr := os.Lstat(lock)
		if err != nil || statErr != nil || !os.SameFile(before, after) || string(body) != contents {
			t.Fatal("unknown cache lock changed")
		}
	}

	// Exercise a fresh manager against the same cache, as after restart.
	m, err := New(f.manager.root, f.manager.git)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Fetch(t.Context(), 77, "owner/repo", f.candidate, f.base, ""); err != nil {
		t.Fatal(err)
	}
	w, err := m.Prepare(t.Context(), 77, "warm_exact", f.candidate, f.base)
	if err != nil || w.CandidateSHA != f.candidate || w.BaseSHA != f.base {
		t.Fatal("exact checkout unavailable", err)
	}
	if coverage, err := m.QualifyChangedFileCoverage(t.Context(), w, []string{"source.txt"}); err != nil || coverage != ChangedFileCoverageComplete {
		t.Fatal("exact comparison coverage unavailable", coverage, err)
	}
	checkUntouched()
	if len(f.fetchCalls(t)) != 0 {
		t.Fatal("verified objects attempted another fetch")
	}

	// The private lock cannot override a failed exact object check.
	blob := fetchFixtureGit(t, f.source, "rev-parse", "HEAD:source.txt")
	if err := os.Remove(filepath.Join(f.cache, "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	if err := m.Fetch(t.Context(), 77, "owner/repo", f.candidate, f.base, ""); !errors.Is(err, errMaterialize) {
		t.Fatalf("incomplete exact closure accepted: %v", err)
	}
	checkUntouched()
}

func TestQuietClosureDetectsMissingReachableBlobAndFetchFailsClosed(t *testing.T) {
	f := realFetch(t, true, true)
	if !f.manager.completeFetchObjects(context.Background(), f.cache, "--git-dir="+f.cache, f.candidate, f.base) {
		t.Fatal("complete fixture was unavailable")
	}
	blob := fetchFixtureGit(t, f.source, "rev-parse", "HEAD:source.txt")
	if err := os.Remove(filepath.Join(f.cache, "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	if got := fetchFixtureGit(t, f.source, "--git-dir="+f.cache, "rev-parse", f.candidate+"^{commit}"); got != f.candidate {
		t.Fatal("fixture lost commit rather than blob")
	}
	// Both commits and trees are still valid. The exact closure helper
	// must propagate the object traversal error after those checks succeed.
	for _, pin := range []string{f.candidate, f.base} {
		if got := fetchFixtureGit(t, f.source, "--git-dir="+f.cache, "cat-file", "-t", pin+"^{tree}"); got != "tree" {
			t.Fatal("fixture lost a tree rather than a blob")
		}
	}
	walked := false
	if err := checkFetchObjectClosure(func(args ...string) (string, error) {
		walked = walked || args[1] == "rev-list"
		return f.manager.fetchOutput(t.Context(), f.cache, "", args...)
	}, f.cache, f.candidate, f.base); !walked || !errors.Is(err, errMaterialize) {
		t.Fatalf("exact closure did not reject missing reachability after resolving both pins: %t %v", walked, err)
	}
	if f.manager.completeFetchObjects(context.Background(), f.cache, "--git-dir="+f.cache, f.candidate, f.base) {
		t.Fatal("quiet traversal missed absent blob")
	}
	if err := f.manager.Fetch(context.Background(), 77, "owner/repo", f.candidate, f.base, ""); !errors.Is(err, errMaterialize) {
		t.Fatalf("missing blob accepted: %v", err)
	}
	if len(f.fetchCalls(t)) != 1 {
		t.Fatal("incomplete cache did not attempt bounded source fetch")
	}
	if got := fetchFixtureGit(t, f.source, "--git-dir="+f.cache, "for-each-ref", "--format=%(refname)"); got != "" {
		t.Fatal("unverified objects gained cache pins")
	}
}

func TestFetchNewTipNegotiatesExistingPrivatePinsWithoutDuplicatingHistory(t *testing.T) {
	f := realFetch(t, false, false)
	if err := f.manager.Fetch(context.Background(), 77, "owner/repo", f.candidate, f.base, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.source, "source.txt"), []byte("new tip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fetchFixtureGit(t, f.source, "commit", "--quiet", "-am", "new tip")
	next := fetchFixtureGit(t, f.source, "rev-parse", "HEAD")
	if err := f.manager.Fetch(context.Background(), 77, "owner/repo", next, f.base, ""); err != nil {
		t.Fatal(err)
	}
	calls := f.fetchCalls(t)
	if len(calls) != 2 {
		t.Fatalf("want one cold and one incremental fetch, got %d", len(calls))
	}
	for _, want := range []string{"refs/firecontroller/cache/candidate:" + f.candidate, "refs/firecontroller/cache/base:" + f.base} {
		if !strings.Contains(strings.Join(calls[1].PriorRefs, "\n"), want) {
			t.Fatal("new fetch had no retained exact negotiation pin")
		}
	}
	for _, tip := range []string{f.candidate, f.base} {
		if !slices.Contains(calls[1].Args, "--negotiation-tip="+tip) {
			t.Fatal("incremental fetch did not limit negotiation to proven tips")
		}
	}
	if len(calls[0].PriorRefs) != 0 || slices.ContainsFunc(calls[0].Args, func(arg string) bool {
		return strings.HasPrefix(arg, "--negotiation-tip=")
	}) {
		t.Fatal("ordinary cold fetch selected retained history")
	}

	counts := fetchFixtureGit(t, f.source, "--git-dir="+f.cache, "count-objects", "-v")
	for _, line := range strings.Split(counts, "\n") {
		if strings.HasPrefix(line, "in-pack: ") {
			n, _ := strconv.Atoi(strings.TrimPrefix(line, "in-pack: "))
			if n != 9 {
				t.Fatalf("three one-file commits should retain nine distinct packed objects, got %d", n)
			}
		}
	}
	if err := f.manager.Fetch(context.Background(), 77, "owner/repo", next, f.base, ""); err != nil {
		t.Fatal(err)
	}
	if len(f.fetchCalls(t)) != 2 {
		t.Fatal("same verified tip fetched again")
	}
}

func TestFetchCanceledDuringCachedClosureDoesNotAllocateScratch(t *testing.T) {
	f := realFetch(t, true, true)
	wrapper := filepath.Join(t.TempDir(), "git")
	marker := filepath.Join(filepath.Dir(wrapper), "entered")
	script := "#!/bin/sh\nfor arg do\n if [ \"$arg\" = rev-list ]; then\n  : > " + workspaceFixtureShellQuote(marker) +
		"\n  exec " + workspaceFixtureShellQuote(f.python) + " -c 'import time; time.sleep(10)'\n fi\ndone\nexec " + workspaceFixtureShellQuote(f.manager.git) + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.manager.git = wrapper
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- f.manager.Fetch(ctx, 77, "owner/repo", f.candidate, f.base, "") }()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_, entered := os.Stat(marker)
	cancel()
	if err := <-result; entered != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("did not cancel in cached object closure: %v, %v", entered, err)
	}
	dirs, err := fetchScratchDirs(filepath.Join(f.manager.root, "fetch-scratch"))
	if err != nil || len(dirs) != 0 {
		t.Fatalf("cancellation before a writer allocated a quarantine slot: %v %v", dirs, err)
	}
}

func TestFetchScratchQuarantineRetriesAndBoundsRetention(t *testing.T) {
	root := t.TempDir()
	for i := range maxQuarantinedFetches {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("fetch-%d", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tries := 0
	stillOpen := func(string) error {
		tries++
		return errors.New("fixture handle still open")
	}
	if err := cleanFetchScratchFixture(t, root, stillOpen); !errors.Is(err, errMaterialize) ||
		tries != maxQuarantinedFetches || !strings.Contains(err.Error(), "quarantine slots are occupied") {
		t.Fatalf("no capacity after %d cleanup attempts: %v", tries, err)
	}
	if err := cleanFetchScratchFixture(t, root, func(path string) error {
		if filepath.Base(path) == "fetch-0" {
			return errors.New("private fixture path")
		}
		return os.RemoveAll(path)
	}); !errors.Is(err, errMaterialize) || !strings.Contains(err.Error(), "1 fetch scratch") || strings.Contains(err.Error(), "private fixture") {
		t.Fatalf("partial cleanup did not report a safe diagnostic: %v", err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != "fetch-0" {
		t.Fatalf("partial cleanup did not attempt every slot: %v %v", entries, err)
	}
	if err := cleanFetchScratchFixture(t, root, os.RemoveAll); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("released scratch dirs retained: %v %v", entries, err)
	}
}

func cleanFetchScratchFixture(t *testing.T, quarantine string, remove func(string) error) error {
	t.Helper()
	dirs, err := fetchScratchDirs(quarantine)
	if err != nil {
		return err
	}
	return cleanFetchScratchDirs(t.Context(), quarantine, dirs, remove)
}

func TestFetchScratchMakesOneSlotBeforeProvisioning(t *testing.T) {
	dirs := []string{"fetch-first", "fetch-unavailable", "fetch-third", "fetch-fourth"}
	root := t.TempDir()
	for _, name := range dirs {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tries := 0
	remaining, err := freeFetchScratchSlot(t.Context(), root, dirs, func(path string) error {
		tries++
		if filepath.Base(path) != dirs[0] {
			t.Fatal("pre-fetch cleanup continued after opening a slot")
		}
		return os.Remove(path)
	})
	want := slices.Clone(dirs[1:])
	slices.Sort(want)
	slices.Sort(remaining)
	if err != nil || tries != 1 || !slices.Equal(remaining, want) {
		t.Fatalf("slot reopening: remaining=%v tries=%d err=%v", remaining, tries, err)
	}
}

func TestFetchLinkProbeRecoversReservedDestination(t *testing.T) {
	source, destination := canonicalFetchTempDir(t), canonicalFetchTempDir(t)
	reserved := filepath.Join(destination, ".firecontroller-link-probe")
	if err := os.Mkdir(reserved, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reserved, "probe"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := qualifyFetchLinksWithCreate(source, destination, func(dir, pattern string) (*os.File, error) {
		if _, err := os.Lstat(reserved); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("known residue still occupied the reserved probe name before new allocation", err)
		}
		return os.CreateTemp(dir, pattern)
	}); err != nil {
		t.Fatal("interrupted probe did not recover", err)
	}
	if _, err := os.Lstat(reserved); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reserved probe still present: %v", err)
	}
}

func TestFetchLinkProbeReportsDiskFullWithoutPrivatePath(t *testing.T) {
	source, destination := canonicalFetchTempDir(t), canonicalFetchTempDir(t)
	err := qualifyFetchLinksWithCreate(source, destination, func(dir, pattern string) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: syscall.ENOSPC}
	})
	if !errors.Is(err, errMaterialize) || !errors.Is(err, errFetchProbeDiskFull) ||
		errors.Is(err, errConfiguration) || strings.Contains(err.Error(), source) {
		t.Fatalf("probe lost disk-full classification or leaked its private path: %v", err)
	}
}

func TestFetchCachePackPathRejectsDirectoryAliases(t *testing.T) {
	for _, component := range []string{"objects", "pack"} {
		t.Run(component, func(t *testing.T) {
			cache := canonicalFetchTempDir(t)
			if err := os.MkdirAll(filepath.Join(cache, "objects", "pack"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := validateFetchCachePackPath(cache); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(cache, "objects")
			if component == "pack" {
				path = filepath.Join(path, "pack")
			}
			renamed := path + "-fixture"
			if err := os.Rename(path, renamed); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(renamed, path); err != nil {
				t.Skip("local symlink fixture unavailable")
			}
			if err := validateFetchCachePackPath(cache); !errors.Is(err, errConfiguration) {
				t.Fatal("alias was not rejected", err)
			}
		})
	}
}

func TestSealedFetchSetupDistinguishesDiskFullAndCancellation(t *testing.T) {
	private := &os.PathError{Op: "create", Path: "/private-fixture", Err: syscall.ENOSPC}
	if err := sealedFetchSetupError(t.Context(), private); !errors.Is(err, errFetchSealDiskFull) || strings.Contains(err.Error(), private.Path) {
		t.Fatal("disk-full classification did not remain private")
	}
	if err := sealedFetchSetupError(t.Context(), os.ErrPermission); !errors.Is(err, errMaterialize) {
		t.Fatal("unrelated setup failure changed classification")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sealedFetchSetupError(ctx, private); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation did not take priority over disk full")
	}
}
