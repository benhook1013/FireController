package reviewworkspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVerifiedFetchScratchPublishesOnlyExactSealedClosure(t *testing.T) {
	executable, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git unavailable for local synthetic graph fixture")
	}
	for _, mode := range []string{"closed", "missing-reachable", "missing-blob", "loose-only", "frozen-only"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			// The platform may spell its test temp directory through an
			// alias (macOS /var -> /private/var). Resolve only the private
			// test-owned directory, not the manager's ownership boundary.
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			m, err := New(filepath.Join(root, "manager"), executable)
			if err != nil {
				t.Fatal(err)
			}
			// Keep every fixture Git subprocess offline, even if dispatch changes.
			m.env = append(m.env, "GIT_ALLOW_PROTOCOL=file")
			local := func(input string, args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(ctx, executable, args...)
				cmd.Dir = root
				cmd.Env = append(append([]string{}, m.env...), "GIT_AUTHOR_NAME=Synthetic", "GIT_AUTHOR_EMAIL=synthetic@example.invalid",
					"GIT_COMMITTER_NAME=Synthetic", "GIT_COMMITTER_EMAIL=synthetic@example.invalid")
				cmd.Stdin = strings.NewReader(input)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("synthetic object construction: %v (%s)", err, out)
				}
				return strings.TrimSpace(string(out))
			}
			source, stable := filepath.Join(root, "source.git"), filepath.Join(root, "stable.git")
			for _, dir := range []string{source, stable} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				local("", "init", "--bare", "--quiet", "--object-format=sha1", "--template=", "--", dir)
			}
			makeCommit := func(content, parent string) string {
				t.Helper()
				blob := local(content, "--git-dir="+source, "hash-object", "-w", "--stdin")
				tree := local("100644 blob "+blob+"\tfixture.txt\n", "--git-dir="+source, "mktree")
				cmd := []string{"--git-dir=" + source, "commit-tree", tree}
				if parent != "" {
					cmd = append(cmd, "-p", parent)
				}
				return local("synthetic fixture\n", cmd...)
			}
			base := makeCommit("frozen base contents\n", "")
			candidate := makeCommit("new candidate contents\n", base)
			if mode == "frozen-only" {
				candidate = base
			}
			frozenObjects := filepath.Join(stable, "objects")
			stablePack := filepath.Join(frozenObjects, "pack")
			oldDigest := local(base+"\n", "--git-dir="+source, "-c", "pack.writeReverseIndex=false", "pack-objects", "--revs", filepath.Join(stablePack, "pack"))
			stableNames := func() []string {
				t.Helper()
				entries, err := os.ReadDir(stablePack)
				if err != nil {
					t.Fatal(err)
				}
				var names []string
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				return names
			}
			stableBefore := stableNames()
			if len(stableBefore) != 2 {
				t.Fatal("fixture did not seed the immutable stable pair", stableBefore, oldDigest)
			}
			incoming := filepath.Join(root, "incoming")
			scratchRoot := filepath.Join(root, "scratch")
			for _, dir := range []string{incoming, scratchRoot} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "closed":
				local("", "--git-dir="+source, "update-ref", "refs/heads/fixture", candidate)
			case "missing-reachable":
				// A valid self-consistent pair holding just the commit;
				// the tree/blob exist only in the mutable source's loose view.
				local(candidate+"\n", "--git-dir="+source, "-c", "pack.writeReverseIndex=false", "pack-objects", filepath.Join(incoming, "pack"))
			case "missing-blob":
				// The tree is in the sealed pair, so only walking reachable
				// blobs distinguishes this source from a complete pair.
				tree := local("", "--git-dir="+source, "rev-parse", candidate+"^{tree}")
				local(candidate+"\n"+tree+"\n", "--git-dir="+source, "-c", "pack.writeReverseIndex=false", "pack-objects", filepath.Join(incoming, "pack"))
			}
			copyFile := func(src, dst string) error {
				b, err := os.ReadFile(src)
				if err != nil {
					return err
				}
				return os.WriteFile(dst, b, 0o600)
			}
			var enteredSealed, attemptedSealed, sawStableCheck, updated bool
			stableCheckAttempts := 0
			var writerPackDir string
			run := func(ctx context.Context, directory, token string, args ...string) (string, scratchFetchCompletion, error) {
				command := args
				for len(command) > 0 {
					if strings.HasPrefix(command[0], "--git-dir=") {
						command = command[1:]
					} else if len(command) > 1 && (command[0] == "--git-dir" || command[0] == "-c") {
						command = command[2:]
					} else {
						break
					}
				}
				if len(command) == 0 {
					t.Fatal("synthetic fixture received no Git subcommand")
				}
				switch command[0] {
				case "fetch":
					want := []string{"--", "https://github.com/synthetic/repository.git", candidate, base}
					if len(command) <= len(want) || !slices.Equal(command[len(command)-len(want):], want) {
						t.Fatal("synthetic fixture received unexpected fetch arguments")
					}
					if mode == "frozen-only" {
						return "", scratchFetchCompleted, nil
					}
					if mode == "closed" {
						writerPackDir = filepath.Join(directory, "objects", "pack")
						// Exercise stock Git's entire packed local fetch, then its
						// verified no-replacement publication on this filesystem.
						localArgs := append([]string{"-c", "protocol.file.allow=always"}, args...)
						localArgs[len(localArgs)-3] = source
						return m.scratchFetchOutput(ctx, directory, "", localArgs...)
					}
					// No remote command is ever launched. Populate the scratch
					// from the generated local fixtures instead.
					entries, err := os.ReadDir(incoming)
					if err != nil {
						return "", scratchFetchUnknown, err
					}
					for _, entry := range entries {
						if err := copyFile(filepath.Join(incoming, entry.Name()), filepath.Join(directory, "objects", "pack", entry.Name())); err != nil {
							return "", scratchFetchUnknown, err
						}
					}
					if mode != "closed" {
						// The initial scratch verification sees valid loose
						// objects, but the independent sealed view must not.
						sourceObjects := filepath.Join(source, "objects")
						fanout, err := os.ReadDir(sourceObjects)
						if err != nil {
							return "", scratchFetchUnknown, err
						}
						for _, dir := range fanout {
							if !dir.IsDir() || len(dir.Name()) != 2 {
								continue
							}
							files, err := os.ReadDir(filepath.Join(sourceObjects, dir.Name()))
							if err != nil {
								return "", scratchFetchUnknown, err
							}
							for _, file := range files {
								dst := filepath.Join(directory, "objects", dir.Name(), file.Name())
								if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
									return "", scratchFetchUnknown, err
								}
								if err := copyFile(filepath.Join(sourceObjects, dir.Name(), file.Name()), dst); err != nil {
									return "", scratchFetchUnknown, err
								}
							}
						}
					}
					return "", scratchFetchCompleted, nil
				case "init", "update-ref", "rev-parse", "rev-list", "index-pack":
					// These commands only operate on the local fixture.
				default:
					t.Fatalf("synthetic fixture received unexpected Git subcommand %q", command[0])
				}
				if token != "" {
					t.Fatal("local verification received a token")
				}
				if filepath.Base(directory) == "sealed.git" {
					enteredSealed = true
					if !reflect.DeepEqual(stableNames(), stableBefore) {
						t.Fatal("stable objects changed before sealed preflight completed")
					}
					if command[0] == "rev-list" {
						attemptedSealed = true
					}
				}
				stableCheck := directory == stable && command[0] == "rev-list"
				if stableCheck {
					stableCheckAttempts++
				}
				out, completion, err := m.scratchFetchOutput(ctx, directory, "", args...)
				if stableCheck {
					want := []string{"--git-dir=" + stable, "rev-list", "--objects", "--missing=error", "--quiet", candidate, base}
					if !reflect.DeepEqual(args, want) {
						t.Fatalf("stable verification did not check the exact comparison: %q", args)
					}
					sawStableCheck = err == nil && completion == scratchFetchCompleted
				}
				return out, completion, err
			}
			pins := func(_ context.Context, head, parent string) error {
				if head != candidate || parent != base || !attemptedSealed || !sawStableCheck || stableCheckAttempts != 1 {
					t.Fatal("stable pins lacked both preflight and stable exact closure")
				}
				updated = true
				return nil
			}
			plan := scratchFetchPlan{scratchRoot: scratchRoot, frozenObjects: frozenObjects, packDir: stablePack,
				repository: "synthetic/repository", candidateSHA: candidate, baseSHA: base, priorCandidate: base, priorBase: base, maxPackBytes: 1 << 20}
			err = provisionVerifiedFetchScratch(ctx, plan, "", run, pins)
			if mode == "closed" {
				if err != nil || !updated || len(stableNames()) != 4 {
					t.Fatalf("verified pair was not promoted: updated=%t stable=%v err=%v", updated, stableNames(), err)
				}
				// Compare file identity without modifying either fixture.
				for _, name := range stableNames() {
					if slices.Contains(stableBefore, name) {
						continue
					}
					writerInfo := statOpenFetchTestFile(t, filepath.Join(writerPackDir, name))
					publishedInfo := statOpenFetchTestFile(t, filepath.Join(stablePack, name))
					if os.SameFile(writerInfo, publishedInfo) {
						t.Fatal("published pack pair reused a mutable writer file")
					}
				}
			} else if mode == "frozen-only" {
				if err != nil || !updated || !reflect.DeepEqual(stableNames(), stableBefore) {
					t.Fatalf("verified frozen closure did not succeed unchanged: updated=%t stable=%v err=%v", updated, stableNames(), err)
				}
			} else {
				if err == nil || updated || stableCheckAttempts != 0 || !reflect.DeepEqual(stableNames(), stableBefore) {
					t.Fatalf("incomplete sealed proof changed stable state: updated=%t stable=%v err=%v", updated, stableNames(), err)
				}
				if mode == "loose-only" && !enteredSealed {
					t.Fatal("missing pack never reached the independent sealed view")
				}
				if (mode == "missing-reachable" || mode == "missing-blob") && !attemptedSealed {
					t.Fatal("incomplete pack never reached the sealed reachable-object proof")
				}
				if errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("fixture failed due to deadline instead of missing closure")
				}
			}
		})
	}
}

func statOpenFetchTestFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	return info
}
