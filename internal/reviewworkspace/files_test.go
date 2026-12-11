package reviewworkspace_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/reviewworkspace"
)

func commitChangedFiles(t *testing.T, f *fixture) {
	t.Helper()
	git(t, f.git, f.source, "add", "--all")
	git(t, f.git, f.source, "commit", "-m", "synthetic changed paths")
	f.candidate = git(t, f.git, f.source, "rev-parse", "HEAD")
	git(t, f.git, f.cache, "fetch", "--no-tags", "--", f.source, "refs/heads/candidate:refs/heads/candidate")
}

func TestReviewFileCountRenameThresholdAtOneHundredAndCanonicalPatchUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		want          int64
	}{
		{"exact", "", 100},
		{"similar_changed_content", "ignored.tmp\n#x\n", 100},
		{"below_threshold", "unrelated replacement content\n", 101},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			git(t, f.git, f.source, "switch", "candidate")
			if err := os.Rename(filepath.Join(f.source, ".gitignore"), filepath.Join(f.source, "renamed.ignore")); err != nil {
				t.Fatal(err)
			}
			if tc.content != "" {
				write(t, filepath.Join(f.source, "renamed.ignore"), tc.content, 0600)
			}
			for i := 0; i < 97; i++ {
				write(t, filepath.Join(f.source, fmt.Sprintf("added-%03d", i)), fmt.Sprintf("new content %d\n", i), 0600)
			}
			commitChangedFiles(t, &f)
			w := prepare(t, f, "rename_budget")
			raw, err := f.manager.ChangedFiles(t.Context(), w)
			if err != nil || len(raw) != 101 || !slices.Contains(raw, ".gitignore") || !slices.Contains(raw, "renamed.ignore") {
				t.Fatal("complete raw old/new paths changed", len(raw), err)
			}
			count, err := f.manager.ReviewFileCount(t.Context(), w)
			if err != nil || count != tc.want {
				t.Fatal("review budget count changed", count, err)
			}
			claims := slices.DeleteFunc(slices.Clone(raw), func(path string) bool { return path == ".gitignore" })
			covered, err := f.manager.CoversChangedFiles(t.Context(), w, claims)
			if err != nil || covered != (tc.want == 100) {
				t.Fatal("rename-aware coverage disagrees with materialized threshold", covered, err)
			}
			qualified, err := f.manager.QualifyChangedFileCoverage(t.Context(), w, claims)
			wantCoverage := reviewworkspace.ChangedFileCoveragePartial
			if tc.want == 100 {
				wantCoverage = reviewworkspace.ChangedFileCoverageComplete
			}
			if err != nil || qualified != wantCoverage {
				t.Fatal("rename-aware coverage qualification disagrees with materialized threshold", qualified, err)
			}
			if tc.name == "exact" {
				oldOnly := slices.DeleteFunc(slices.Clone(raw), func(path string) bool { return path == "renamed.ignore" })
				if len(oldOnly) != int(count) {
					t.Fatal("fixture did not preserve the logical claim count")
				}
				if qualified, err := f.manager.QualifyChangedFileCoverage(t.Context(), w, oldOnly); err != nil || qualified != reviewworkspace.ChangedFileCoveragePartial {
					t.Fatal("coverage accepted the old path in place of the rename destination", qualified, err)
				}
			}
			if covered, err := f.manager.CoversChangedFiles(t.Context(), w, raw); err != nil || !covered {
				t.Fatal("complete raw coverage was lost", covered, err)
			}
			// Mutable source refs cannot replace the exact admitted comparison.
			git(t, f.git, f.cache, "update-ref", "refs/heads/main", f.candidate)
			if again, err := f.manager.ReviewFileCount(t.Context(), w); err != nil || again != count {
				t.Fatal("mutable refs changed the review count", again, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, f.git, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--binary", "--full-index", "--no-renames", "--diff-algorithm=myers", "--src-prefix=a/", "--dst-prefix=b/", w.MergeBaseSHA, w.CandidateSHA, "--")
			command.Dir = w.Directory
			command.Env = []string{"PATH=" + os.Getenv("PATH"), "SystemRoot=" + os.Getenv("SystemRoot"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
			patch, err := command.Output()
			hash := sha256.Sum256(patch)
			if err != nil || hex.EncodeToString(hash[:]) != w.PatchSHA256 || f.manager.Verify(t.Context(), w) != nil {
				t.Fatal("review count changed the canonical no-renames patch")
			}
		})
	}
}

func TestReviewFileCountSkipsRenamePassForOnePath(t *testing.T) {
	f := newFixture(t)
	git(t, f.git, f.source, "switch", "candidate")
	f.base = f.candidate
	write(t, filepath.Join(f.source, "source.txt"), "ordinary edit\n", 0600)
	commitChangedFiles(t, &f)
	w := prepare(t, f, "one_review_path")
	marker := filepath.Join(t.TempDir(), "rename-pass")
	m := reviewCountGit(t, f, "printf invoked > "+reviewCountShellQuote(marker))
	if count, err := m.ReviewFileCount(t.Context(), w); err != nil || count != 1 {
		t.Fatal("ordinary one-path comparison count", count, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("one-path comparison ran an unnecessary rename pass", err)
	}
}

func TestComparisonReadsVerifyOnlyAtTheirBoundaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("controlled Git wrapper requires a Unix shell")
	}
	f := newFixture(t)
	w := prepare(t, f, "comparison_read_boundaries")
	dir := t.TempDir()
	log := filepath.Join(dir, "steps")
	wrapper := filepath.Join(dir, "comparison-git")
	script := "#!/bin/sh\nfor arg do\ncase \"$arg\" in\n" +
		"--porcelain=v1) printf 'verify\\n';;\n" +
		"--name-only) printf 'raw\\n';;\n" +
		"--name-status) printf 'rename\\n';;\n" +
		"esac\ndone >> " + reviewCountShellQuote(log) + "\nexec " + reviewCountShellQuote(f.git) + " \"$@\"\n"
	write(t, wrapper, script, 0700)
	m, err := reviewworkspace.New(f.root, wrapper)
	if err != nil {
		t.Fatal(err)
	}
	assertSteps := func(want string) {
		t.Helper()
		steps, err := os.ReadFile(log)
		if err != nil || string(steps) != want {
			t.Fatalf("comparison read steps = %q, %v; want %q", steps, err, want)
		}
	}
	if count, err := m.ReviewFileCount(t.Context(), w); err != nil || count != 2 {
		t.Fatalf("two-path review count = %d, %v", count, err)
	}
	assertSteps("verify\nraw\nrename\nverify\n")
	write(t, log, "", 0600)
	if paths, err := m.ChangedFiles(t.Context(), w); err != nil || len(paths) != 2 {
		t.Fatalf("two-path raw comparison = %v, %v", paths, err)
	}
	assertSteps("verify\nraw\nverify\n")
}

func TestReviewRenameCoverageUsesBoundedLimitIndependentOfGitConfig(t *testing.T) {
	f := newFixture(t)
	git(t, f.git, f.source, "switch", "candidate")
	for _, name := range []string{"alpha", "beta"} {
		write(t, filepath.Join(f.source, name+".txt"), strings.Repeat("ordinary "+name+" content\n", 12), 0600)
	}
	commitChangedFiles(t, &f)
	f.base = f.candidate
	for _, pair := range [][2]string{{"alpha", "first"}, {"beta", "second"}} {
		old, next := filepath.Join(f.source, pair[0]+".txt"), filepath.Join(f.source, pair[1]+".txt")
		if err := os.Rename(old, next); err != nil {
			t.Fatal(err)
		}
		write(t, next, strings.Repeat("ordinary "+pair[0]+" content\n", 12)+"ordinary edit\n", 0600)
	}
	commitChangedFiles(t, &f)
	w := prepare(t, f, "bounded_rename_config")
	git(t, f.git, w.Directory, "config", "diff.renameLimit", "1")
	if raw, err := f.manager.ChangedFiles(t.Context(), w); err != nil || len(raw) != 4 {
		t.Fatal("two ordinary renames should keep four raw paths", raw, err)
	}
	if count, err := f.manager.ReviewFileCount(t.Context(), w); err != nil || count != 2 {
		t.Fatal("workspace config changed the logical rename count", count, err)
	}
	if covered, err := f.manager.CoversChangedFiles(t.Context(), w, []string{"first.txt", "second.txt"}); err != nil || !covered {
		t.Fatal("workspace config changed destination coverage", covered, err)
	}
}

func reviewCountShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func reviewCountGit(t *testing.T, f fixture, renamePass string) *reviewworkspace.Manager {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("controlled Git wrapper requires a Unix shell")
	}
	wrapper := filepath.Join(t.TempDir(), "count-git")
	script := "#!/bin/sh\nfor arg do\nif [ \"$arg\" = '--find-renames=50%' ]; then\n" + renamePass + "\nfi\ndone\nexec " + reviewCountShellQuote(f.git) + " \"$@\"\n"
	write(t, wrapper, script, 0700)
	m, err := reviewworkspace.New(f.root, wrapper)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestReviewFileCountValidatesBothSidesBeforeCollapsingExactRename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("source name intentionally invalid on Windows")
	}
	f := newFixture(t)
	git(t, f.git, f.source, "switch", "candidate")
	write(t, filepath.Join(f.source, "old\nname"), "exact retained content\n", 0600)
	commitChangedFiles(t, &f)
	base := f.candidate
	if err := os.Rename(filepath.Join(f.source, "old\nname"), filepath.Join(f.source, "portable-name")); err != nil {
		t.Fatal(err)
	}
	commitChangedFiles(t, &f)
	w, err := f.manager.Prepare(t.Context(), 42, "invalid_old_name", f.candidate, base)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "unexpected-exact-pass")
	m := reviewCountGit(t, f, "printf entered > "+reviewCountShellQuote(marker)+"\nexit 0")
	if count, err := m.ReviewFileCount(t.Context(), w); err == nil || count != 0 {
		t.Fatal("an exact rename hid a nonportable original path")
	}
	if covered, err := m.CoversChangedFiles(t.Context(), w, []string{"portable-name"}); err == nil || covered {
		t.Fatal("rename coverage hid a nonportable original path")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("rename collapsing ran before complete old/new path validation")
	}
}

func TestReviewFileCountRejectsMalformedOrForeignOutputAndFinalWorkspaceChanges(t *testing.T) {
	f := newFixture(t)
	cat, catErr := exec.LookPath("cat")
	sleep, sleepErr := exec.LookPath("sleep")
	if catErr != nil || sleepErr != nil {
		t.Skip("Unix comparison fixture needs cat and sleep")
	}
	catPath, sleepPath := reviewCountShellQuote(cat), reviewCountShellQuote(sleep)
	const privatePath = "not-in-raw-list"
	for _, tc := range []struct {
		name, output string
		mutate       bool
	}{
		{"unterminated", "source.txt", false},
		{"missing_all", "", false},
		{"empty_path", "M\x00source.txt\x00M\x00base-only.txt\x00M\x00\x00", false},
		{"nonportable", "M\x00bad\\name\x00", false},
		{"foreign", "M\x00source.txt\x00M\x00base-only.txt\x00M\x00" + privatePath + "\x00", false},
		{"too_many_logical", "source.txt\x00base-only.txt\x00.gitignore\x00", false},
		{"duplicate_status_rows", "M\x00source.txt\x00M\x00base-only.txt\x00M\x00base-only.txt\x00", false},
		{"output_bound", strings.Repeat("a", (8<<20)+6), false},
		{"final_workspace", "M\x00source.txt\x00M\x00base-only.txt\x00", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := prepare(t, f, "count_"+tc.name)
			output := filepath.Join(t.TempDir(), "paths")
			write(t, output, tc.output, 0600)
			script := "exec " + catPath + " " + reviewCountShellQuote(output)
			if tc.mutate {
				control := reviewCountGit(t, f, script)
				if count, err := control.ReviewFileCount(t.Context(), w); err != nil || count != 2 {
					t.Fatalf("unchanged control did not accept the count: %d, %v", count, err)
				}
				if covered, err := control.CoversChangedFiles(t.Context(), w, []string{"source.txt"}); err != nil || covered {
					t.Fatalf("unchanged control did not report partial coverage: %v, %v", covered, err)
				}
				script = "printf changed > source.txt || exit 73\n" + script
			}
			ctx := t.Context()
			if tc.name == "output_bound" {
				script = catPath + " " + reviewCountShellQuote(output) + "\nexec " + sleepPath + " 30"
				waitCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				ctx = waitCtx
			}
			m := reviewCountGit(t, f, script)
			count, err := m.ReviewFileCount(ctx, w)
			if ctx.Err() != nil {
				t.Fatal("workspace read did not return before its test timeout")
			}
			if err == nil || count != 0 || strings.Contains(err.Error(), f.root) || strings.Contains(err.Error(), privatePath) || tc.output != "" && strings.Contains(err.Error(), tc.output) {
				t.Fatal("invalid comparison count accepted or disclosed private details")
			}
			if tc.name == "output_bound" && err.Error() != "review workspace verification failed" {
				t.Fatal("runner reached the wrapper exit instead of refusing oversized output")
			}
			assertFinalVerification := func(w reviewworkspace.Workspace, err error) {
				t.Helper()
				if err.Error() != "review workspace verification failed" {
					t.Fatalf("workspace change did not reach final verification: %v", err)
				}
				data, readErr := os.ReadFile(filepath.Join(w.Directory, "source.txt"))
				if readErr != nil || string(data) != "changed" {
					t.Fatalf("workspace fixture mutation did not succeed: %v", readErr)
				}
			}
			if tc.mutate {
				assertFinalVerification(w, err)
			}
			coverageWorkspace := w
			if tc.mutate {
				coverageWorkspace = prepare(t, f, "coverage_"+tc.name)
			}
			covered, coverageErr := m.CoversChangedFiles(t.Context(), coverageWorkspace, []string{"source.txt"})
			if coverageErr == nil || covered || strings.Contains(coverageErr.Error(), privatePath) {
				t.Fatal("invalid rename scope granted coverage or disclosed private details")
			}
			if tc.mutate {
				assertFinalVerification(coverageWorkspace, coverageErr)
			}
		})
	}
}

func TestReviewFileCountEmptyAndCancelledReads(t *testing.T) {
	f := newFixture(t)
	w, err := f.manager.Prepare(t.Context(), 42, "empty_count", f.candidate, f.candidate)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := f.manager.ReviewFileCount(t.Context(), w); err != nil || count != 0 {
		t.Fatal("empty comparison did not return an explicit zero count", count, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if count, err := f.manager.ReviewFileCount(ctx, w); err == nil || count != 0 {
		t.Fatal("cancelled comparison accepted")
	}
	if _, err := f.manager.ReviewFileCount(nil, w); err == nil {
		t.Fatal("nil context accepted")
	}
	var missing *reviewworkspace.Manager
	if _, err := missing.ReviewFileCount(t.Context(), w); err == nil {
		t.Fatal("nil manager accepted")
	}
	if runtime.GOOS == "windows" {
		return
	}
	// The empty comparison above skips rename detection. Use two changed
	// paths so cancellation is exercised inside the actual Git rename pass.
	git(t, f.git, f.source, "switch", "candidate")
	f.base = f.candidate
	write(t, filepath.Join(f.source, "rename-source.txt"), "new path\n", 0600)
	write(t, filepath.Join(f.source, "source.txt"), "ordinary edit\n", 0600)
	commitChangedFiles(t, &f)
	w = prepare(t, f, "cancel_rename_count")
	marker := filepath.Join(t.TempDir(), "entered")
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("cancellation fixture requires sleep")
	}
	m := reviewCountGit(t, f, "printf entered > "+reviewCountShellQuote(marker)+" || exit 73\nexec "+reviewCountShellQuote(sleep)+" 10")
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := m.ReviewFileCount(ctx, w); done <- err }()
	// Give setup its own watchdog; measure cancellation only after the
	// wrapper has reached the rename pass.
	startup := time.NewTimer(8 * time.Second)
	defer startup.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("rename-count pass returned before starting: %v", err)
		case <-startup.C:
			t.Fatal("rename-count pass did not start")
		case <-poll.C:
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), f.root) {
			t.Fatal("rename-count pass did not cancel safely")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled rename-count pass did not join")
	}
}

func TestChangedFilesExactComparisonSortedAndPinned(t *testing.T) {
	f := newFixture(t)
	git(t, f.git, f.source, "switch", "candidate")
	if err := os.Remove(filepath.Join(f.source, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(f.source, "source.txt"), filepath.Join(f.source, "renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(f.source, "nested space"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"z.txt", "--leading-option", "nested space/naïve 日本語.txt", "quote\"name.txt"} {
		write(t, filepath.Join(f.source, filepath.FromSlash(path)), "synthetic\n", 0600)
	}
	commitChangedFiles(t, &f)
	w := prepare(t, f, "changed_paths")
	w, err := f.manager.BindRepository(context.Background(), w, "synthetic/changed-files")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".gitignore", "base-only.txt", "source.txt", "renamed.txt", "z.txt", "--leading-option", "nested space/naïve 日本語.txt", "quote\"name.txt"}
	sort.Strings(want)
	got, err := f.manager.ChangedFiles(context.Background(), w)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("complete source comparison: %q, %v; wanted %q", got, err, want)
	}
	// A source rename appears as a delete and add. The comparison starts at the
	// merge base, so base-only.txt remains present even though it is also on base.
	write(t, filepath.Join(f.source, "later.txt"), "later branch contents\n", 0600)
	commitChangedFiles(t, &f)
	git(t, f.git, f.cache, "update-ref", "refs/heads/main", f.candidate)
	again, err := f.manager.ChangedFiles(context.Background(), w)
	if err != nil || !reflect.DeepEqual(again, want) {
		t.Fatal("mutable branch refs changed the admitted path set")
	}
	if err := f.manager.Verify(context.Background(), w); err != nil {
		t.Fatal("path read changed the workspace")
	}
}

func TestChangedFilesEmptyIsSuccessfulAndCancellationIsSafe(t *testing.T) {
	f := newFixture(t)
	w, err := f.manager.Prepare(context.Background(), 42, "empty_paths", f.candidate, f.candidate)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := f.manager.ChangedFiles(context.Background(), w)
	if err != nil || paths == nil || len(paths) != 0 {
		t.Fatalf("empty comparison must be an explicit empty result: %v %v", paths, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	paths, err = f.manager.ChangedFiles(ctx, w)
	if err == nil || paths != nil || time.Since(started) > time.Second || strings.Contains(err.Error(), f.root) {
		t.Fatal("cancelled read did not fail promptly and safely")
	}
	if _, err := f.manager.ChangedFiles(nil, w); err == nil {
		t.Fatal("nil context accepted")
	}
	var missing *reviewworkspace.Manager
	if _, err := missing.ChangedFiles(context.Background(), w); err == nil {
		t.Fatal("missing manager accepted")
	}
}

func TestChangedFilesRejectsTamperedWorkspace(t *testing.T) {
	f := newFixture(t)
	for name, change := range map[string]func(*reviewworkspace.Workspace){
		"tracked": func(w *reviewworkspace.Workspace) {
			write(t, filepath.Join(w.Directory, "source.txt"), "changed", 0600)
		},
		"untracked":  func(w *reviewworkspace.Workspace) { write(t, filepath.Join(w.Directory, "extra.txt"), "extra", 0600) },
		"candidate":  func(w *reviewworkspace.Workspace) { w.CandidateSHA = f.base },
		"merge_base": func(w *reviewworkspace.Workspace) { w.MergeBaseSHA = f.base },
		"patch":      func(w *reviewworkspace.Workspace) { w.PatchSHA256 = strings.Repeat("a", 64) },
		"repository": func(w *reviewworkspace.Workspace) { w.RepositoryCanonical = "other/repository" },
		"comparison": func(w *reviewworkspace.Workspace) {
			git(t, f.git, w.Directory, "update-ref", w.ComparisonRef, f.candidate)
		},
		"directory": func(w *reviewworkspace.Workspace) { w.Directory = f.source },
	} {
		t.Run(name, func(t *testing.T) {
			w := prepare(t, f, "paths_"+name)
			change(&w)
			paths, err := f.manager.ChangedFiles(context.Background(), w)
			if err == nil || paths != nil || strings.Contains(err.Error(), f.root) {
				t.Fatal("tampered identity accepted or exposed private paths")
			}
		})
	}
}

func TestChangedFilesRejectsNonportableSourceNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("names intentionally invalid on Windows")
	}
	for _, name := range []string{"bad\nname", "bad\tname", "bad\\name", "C:drive-relative", "invalid-\xff"} {
		t.Run(fmt.Sprintf("%x", name), func(t *testing.T) {
			f := newFixture(t)
			git(t, f.git, f.source, "switch", "candidate")
			write(t, filepath.Join(f.source, name), "synthetic\n", 0600)
			commitChangedFiles(t, &f)
			w := prepare(t, f, "nonportable")
			paths, err := f.manager.ChangedFiles(context.Background(), w)
			if err == nil || paths != nil || strings.Contains(err.Error(), name) || strings.Contains(err.Error(), f.root) {
				t.Fatal("nonportable path was accepted, truncated or disclosed")
			}
		})
	}
}

func TestChangedFilesCountBoundReturnsNoPartialList(t *testing.T) {
	f := newFixture(t)
	git(t, f.git, f.source, "switch", "candidate")
	if err := os.Mkdir(filepath.Join(f.source, "many"), 0700); err != nil {
		t.Fatal(err)
	}
	// Two existing changes plus these 9,999 paths exceed the 10,000-entry bound.
	// This uses real Git trees and one bounded fixture, rather than fake output.
	for i := 0; i < 9999; i++ {
		write(t, filepath.Join(f.source, "many", fmt.Sprintf("file-%05d", i)), "", 0600)
	}
	commitChangedFiles(t, &f)
	w := prepare(t, f, "too_many_paths")
	paths, err := f.manager.ChangedFiles(context.Background(), w)
	if err == nil || paths != nil || strings.Contains(err.Error(), f.root) {
		t.Fatal("oversized source comparison returned a partial or successful list")
	}
	if err := f.manager.Verify(context.Background(), w); err != nil {
		t.Fatal("bounded read mutated the workspace")
	}
}

func TestCoversChangedFilesStrictClaimsAndCompleteRawFastPath(t *testing.T) {
	f := newFixture(t)
	w := prepare(t, f, "coverage_claims")
	raw, err := f.manager.ChangedFiles(t.Context(), w)
	if err != nil || len(raw) != 2 {
		t.Fatal(raw, err)
	}
	t.Run("raw fast path", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "unexpected-rename-read")
		m := reviewCountGit(t, f, "printf entered > "+reviewCountShellQuote(marker)+"\nexit 1")
		for _, claims := range [][]string{raw, {raw[1], raw[0]}} {
			if covered, err := m.CoversChangedFiles(t.Context(), w, claims); err != nil || !covered {
				t.Fatal("full raw coverage added a rename read", covered, err)
			}
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("full raw set invoked rename detection")
		}
	})
	for _, tc := range []struct {
		claims []string
		want   reviewworkspace.ChangedFileCoverage
	}{
		{claims: raw, want: reviewworkspace.ChangedFileCoverageComplete},
		{claims: []string{raw[1]}, want: reviewworkspace.ChangedFileCoveragePartial},
		{claims: []string{raw[0], raw[0]}, want: reviewworkspace.ChangedFileCoverageInvalid},
		{claims: []string{"foreign.txt", raw[1]}, want: reviewworkspace.ChangedFileCoverageInvalid},
		{claims: []string{}, want: reviewworkspace.ChangedFileCoverageInvalid},
	} {
		if got, err := f.manager.QualifyChangedFileCoverage(t.Context(), w, tc.claims); err != nil || got != tc.want {
			t.Fatalf("unexpected comparison coverage qualification for %q: got=%d want=%d err=%v", tc.claims, got, tc.want, err)
		}
	}
	for _, claims := range [][]string{nil, {}, {raw[0], raw[0]}, {"foreign.txt", raw[1]}, {"../invalid"}, {raw[0]}, {raw[1]}} {
		if covered, err := f.manager.CoversChangedFiles(t.Context(), w, claims); err != nil || covered {
			t.Fatal("unproved coverage accepted", claims, covered, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if covered, err := f.manager.CoversChangedFiles(ctx, w, raw); err == nil || covered {
		t.Fatal("cancelled coverage accepted")
	}
	if status, err := f.manager.QualifyChangedFileCoverage(ctx, w, raw); !reviewworkspace.IsOperationalError(err) || !errors.Is(err, context.Canceled) || status != reviewworkspace.ChangedFileCoverageUnavailable {
		t.Fatal("cancelled comparison did not report unavailable proof", status, err)
	}
	if covered, err := f.manager.CoversChangedFiles(nil, w, raw); err == nil || covered {
		t.Fatal("nil coverage context accepted")
	}
	var absent *reviewworkspace.Manager
	if covered, err := absent.CoversChangedFiles(t.Context(), w, raw); err == nil || covered {
		t.Fatal("nil manager accepted")
	}
	empty, err := f.manager.Prepare(t.Context(), 42, "empty_coverage", f.candidate, f.candidate)
	if err != nil {
		t.Fatal(err)
	}
	if covered, err := f.manager.CoversChangedFiles(t.Context(), empty, nil); err != nil || covered {
		t.Fatal("empty comparison became completed coverage", covered, err)
	}
}

func TestChangedFileCoveragePreservesSanitizedLocalReadFailure(t *testing.T) {
	f := newFixture(t)
	w := prepare(t, f, "unavailable_read")
	if runtime.GOOS == "windows" {
		t.Skip("controlled Git wrapper requires a Unix shell")
	}
	wrapper := filepath.Join(t.TempDir(), "failing-git")
	const diagnostic = "private-fixture-diagnostic"
	write(t, wrapper, "#!/bin/sh\nraw=false\npaths=false\nfor arg do\ncase \"$arg\" in --no-renames) raw=true;; --name-only) paths=true;; esac\ndone\nif $raw && $paths; then\necho "+diagnostic+" >&2\nexit 73\nfi\nexec "+reviewCountShellQuote(f.git)+" \"$@\"\n", 0700)
	m, err := reviewworkspace.New(f.root, wrapper)
	if err != nil {
		t.Fatal(err)
	}
	coverage, err := m.QualifyChangedFileCoverage(t.Context(), w, []string{"candidate.txt"})
	var exit *exec.ExitError
	if coverage != reviewworkspace.ChangedFileCoverageUnavailable || !reviewworkspace.IsOperationalError(err) || !errors.As(err, &exit) || exit.ExitCode() != 73 {
		t.Fatalf("underlying operational failure lost: coverage=%d err=%v", coverage, err)
	}
	if strings.Contains(err.Error(), diagnostic) || strings.Contains(err.Error(), wrapper) || len(exit.Stderr) != 0 {
		t.Fatal("private Git command details exposed")
	}
}

func TestChangedGitlinkIsPartOfOrdinaryReviewComparison(t *testing.T) {
	f := newFixture(t)
	git(t, f.git, f.source, "switch", "candidate")
	const module = "modules/fixture"
	commit := func() {
		git(t, f.git, f.source, "commit", "-m", "ordinary gitlink change")
		f.candidate = git(t, f.git, f.source, "rev-parse", "HEAD")
		git(t, f.git, f.cache, "fetch", "--no-tags", "--", f.source, "refs/heads/candidate:refs/heads/candidate")
	}
	git(t, f.git, f.source, "update-index", "--add", "--cacheinfo", "160000,"+f.ancestor+","+module)
	commit()
	base := f.candidate
	git(t, f.git, f.source, "update-index", "--add", "--cacheinfo", "160000,"+base+","+module)
	write(t, filepath.Join(f.source, "source.txt"), "ordinary accompanying edit\n", 0600)
	git(t, f.git, f.source, "add", "--", "source.txt")
	commit()
	w, err := f.manager.Prepare(t.Context(), 42, "gitlink_comparison", f.candidate, base)
	if err != nil {
		t.Fatal(err)
	}
	git(t, f.git, w.Directory, "config", "diff.ignoreSubmodules", "all")
	git(t, f.git, w.Directory, "config", "diff.submodule", "log")
	if err := f.manager.Verify(t.Context(), w); err != nil {
		t.Fatalf("verify canonical comparison after local config changes: %v", err)
	}
	if count, err := f.manager.ReviewFileCount(t.Context(), w); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	if coverage, err := f.manager.QualifyChangedFileCoverage(t.Context(), w, []string{"source.txt"}); err != nil || coverage != reviewworkspace.ChangedFileCoveragePartial {
		t.Fatal(coverage, err)
	}
	if covered, err := f.manager.CoversChangedFiles(t.Context(), w, []string{"source.txt", module}); err != nil || !covered {
		t.Fatal(covered, err)
	}
}
