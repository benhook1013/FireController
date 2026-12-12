package reviewworkspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const fixturePackBytes = "synthetic sealed pack"
const fixtureIndexBytes = "synthetic sealed index"

type sealedPackFixture struct {
	dest, pack, index string
}

func newSealedPackFixture(t *testing.T) sealedPackFixture {
	t.Helper()
	source, dest := t.TempDir(), t.TempDir()
	base := "pack-" + strings.Repeat("1", 40)
	pack, index := filepath.Join(source, base+".pack"), filepath.Join(source, base+".idx")
	writeSealedPackFixture(t, pack, fixturePackBytes)
	writeSealedPackFixture(t, index, fixtureIndexBytes)
	return sealedPackFixture{dest, pack, index}
}

// ReadFileIdentity captures the real file ID before releasing the handle.
// Windows path-only Stat metadata can resolve an ID lazily after replacement.
func readFileIdentity(t *testing.T, path string) os.FileInfo {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	identity, statErr := f.Stat()
	if err := errors.Join(statErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	return identity
}

func writeSealedPackFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f sealedPackFixture) final(path string) string {
	return filepath.Join(f.dest, filepath.Base(path))
}

func requireSealedPackBytes(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("file did not contain expected synthetic bytes: %q, %v", got, err)
	}
}

func requireSealedPackAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected visible pack path: %v", err)
	}
}

func fixturePairVerifier(t *testing.T, f sealedPackFixture) func(context.Context, string, string) error {
	t.Helper()
	return func(_ context.Context, pack, index string) error {
		if pack != f.pack || index != f.index || filepath.Dir(pack) == f.dest {
			t.Fatal("verifier did not receive the exact sealed pair outside the cache")
		}
		requireSealedPackBytes(t, pack, fixturePackBytes)
		requireSealedPackBytes(t, index, fixtureIndexBytes)
		return nil
	}
}

func TestPublishSealedPackValidatesPrivateCopiesAndPublishesIndexLast(t *testing.T) {
	f := newSealedPackFixture(t)
	verify := fixturePairVerifier(t, f)
	var links []string
	err := publishSealedPackWithLink(t.Context(), f.dest, f.pack, f.index, 128,
		func(ctx context.Context, pack, index string) error {
			requireSealedPackAbsent(t, f.final(f.pack))
			requireSealedPackAbsent(t, f.final(f.index))
			return verify(ctx, pack, index)
		},
		func(from, to string) error {
			links = append(links, to)
			if from != f.pack && from != f.index {
				t.Fatal("publisher did not link an exact sealed path")
			}
			if to == f.final(f.index) {
				requireSealedPackBytes(t, f.final(f.pack), fixturePackBytes)
				requireSealedPackAbsent(t, f.final(f.index))
			}
			return os.Link(from, to)
		})
	if err != nil || len(links) != 2 || links[0] != f.final(f.pack) || links[1] != f.final(f.index) {
		t.Fatalf("the verified pair was not promoted pack then index: %v, %v", links, err)
	}
	requireSealedPackBytes(t, f.final(f.pack), fixturePackBytes)
	requireSealedPackBytes(t, f.final(f.index), fixtureIndexBytes)
	entries, err := os.ReadDir(f.dest)
	if err != nil || len(entries) != 2 {
		t.Fatalf("private staging did not clean up: %v, %v", entries, err)
	}
}

func TestPublishSealedPackInvalidInputsNeverLink(t *testing.T) {
	for _, kind := range []string{"missing-index", "wrong-index-name", "budget", "verifier-refused"} {
		t.Run(kind, func(t *testing.T) {
			f := newSealedPackFixture(t)
			if kind == "missing-index" {
				if err := os.Remove(f.index); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "wrong-index-name" {
				wrong := filepath.Join(filepath.Dir(f.index), "pack-"+strings.Repeat("2", 40)+".idx")
				if err := os.Rename(f.index, wrong); err != nil {
					t.Fatal(err)
				}
				f.index = wrong
			}
			budget := int64(128)
			if kind == "budget" {
				budget = int64(len(fixturePackBytes))
			}
			if err := publishSealedPackWithLink(t.Context(), f.dest, f.pack, f.index, budget,
				func(context.Context, string, string) error {
					if kind == "verifier-refused" {
						return errVerification
					}
					return nil
				},
				func(string, string) error { t.Fatal("invalid input reached publication"); return nil }); err == nil {
				t.Fatal("invalid input accepted")
			}
			entries, err := os.ReadDir(f.dest)
			if err != nil || len(entries) != 0 {
				t.Fatalf("invalid input changed destination: %v, %v", entries, err)
			}
		})
	}
}

func TestPublishSealedPackNeverOverwritesOrAcceptsDivergentExistingBytes(t *testing.T) {
	for _, kind := range []string{"pack-diverged", "index-diverged", "orphan-index", "identical"} {
		t.Run(kind, func(t *testing.T) {
			f := newSealedPackFixture(t)
			pack, index := fixturePackBytes, fixtureIndexBytes
			if kind == "pack-diverged" {
				pack = strings.Repeat("x", len(pack))
			}
			if kind == "index-diverged" {
				index = strings.Repeat("x", len(index))
			}
			if kind != "orphan-index" {
				writeSealedPackFixture(t, f.final(f.pack), pack)
			}
			writeSealedPackFixture(t, f.final(f.index), index)
			pin := readFileIdentity(t, f.final(f.index))
			err := publishSealedPackWithLink(t.Context(), f.dest, f.pack, f.index, 128, fixturePairVerifier(t, f),
				func(string, string) error { t.Fatal("existing destination must not be replaced"); return nil })
			if (err == nil) != (kind == "identical") {
				t.Fatalf("unexpected publication result: %v", err)
			}
			requireSealedPackBytes(t, f.final(f.index), index)
			current, err := os.Lstat(f.final(f.index))
			if err != nil || !os.SameFile(pin, current) {
				t.Fatal("existing reader path was replaced")
			}
			if kind == "orphan-index" {
				requireSealedPackAbsent(t, f.final(f.pack))
			} else {
				requireSealedPackBytes(t, f.final(f.pack), pack)
			}
		})
	}
}

func TestPublishSealedPackCancellationAndUnsupportedLinkDoNotExposeIndex(t *testing.T) {
	for _, kind := range []string{"cancel-at-verification", "cancel-after-pack", "cancel-during-link-error", "link-unsupported", "index-link-unsupported"} {
		t.Run(kind, func(t *testing.T) {
			f := newSealedPackFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			links := 0
			err := publishSealedPackWithLink(ctx, f.dest, f.pack, f.index, 128,
				func(ctx context.Context, pack, idx string) error {
					if kind == "cancel-at-verification" {
						cancel()
					}
					return fixturePairVerifier(t, f)(ctx, pack, idx)
				},
				func(from, to string) error {
					links++
					if kind == "cancel-during-link-error" {
						cancel()
						return errors.New("synthetic failed link after cancellation")
					}
					if kind == "link-unsupported" || (kind == "index-link-unsupported" && links == 2) {
						return errors.New("synthetic unsupported hard link")
					}
					err := os.Link(from, to)
					if kind == "cancel-after-pack" {
						cancel()
					}
					return err
				})
			if kind == "cancel-during-link-error" && !errors.Is(err, errMaterialize) {
				t.Fatalf("failed link lost materialization error: %v", err)
			}
			if kind == "cancel-at-verification" || kind == "cancel-after-pack" || kind == "cancel-during-link-error" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("publication did not preserve caller cancellation: %v", err)
				}
			} else if err == nil {
				t.Fatal("unsupported publication accepted")
			}
			requireSealedPackAbsent(t, f.final(f.index))
			requireSealedPackAbsent(t, f.final(f.pack))
			if kind == "cancel-after-pack" {
				// A later, independently verified retry can publish cleanly.
				if err := publishSealedPack(t.Context(), f.dest, f.pack, f.index, 128, fixturePairVerifier(t, f)); err != nil {
					t.Fatal(err)
				}
				requireSealedPackBytes(t, f.final(f.index), fixtureIndexBytes)
			}
		})
	}
}

func TestPublishSealedPackCancellationAfterIndexLinkPreservesExactPair(t *testing.T) {
	f := generatedSealedSHA1Fixture(t)
	dest := t.TempDir()
	verify := func(ctx context.Context, pack, index string) error {
		return f.manager.verifySealedSHA1Pack(ctx, pack, index, f.size)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	indexDestination := filepath.Join(dest, filepath.Base(f.index))
	err := publishSealedPackWithLink(ctx, dest, f.pack, f.index, f.size, verify,
		func(from, to string) error {
			if err := os.Link(from, to); err != nil {
				return err
			}
			if to == indexDestination {
				cancel()
			}
			return nil
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("successful index link did not preserve caller cancellation: %v", err)
	}
	for _, source := range []string{f.pack, f.index} {
		want, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		requireSealedPackBytes(t, filepath.Join(dest, filepath.Base(source)), string(want))
	}
	retryCtx, stopRetry := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopRetry()
	if err := publishSealedPack(retryCtx, dest, f.pack, f.index, f.size, verify); err != nil {
		t.Fatalf("fresh exact retry refused the retained pack and index: %v", err)
	}
}

func TestUndiscoverablePackBudgetPreservesRetainedNames(t *testing.T) {
	f := newSealedPackFixture(t)
	for i := 0; i < undiscoverablePackLimit; i++ {
		name := "pack-" + strings.Repeat(string(rune('1'+i)), 40) + ".pack"
		if err := checkUndiscoverablePackBudget(t.Context(), f.dest); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(f.pack, filepath.Join(f.dest, name)); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadDir(f.dest)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkUndiscoverablePackBudget(t.Context(), f.dest); !errors.Is(err, errMaterialize) ||
		!errors.Is(err, errRetainedUnindexedPackLimit) ||
		!strings.Contains(err.Error(), "repository has 4 retained unindexed pack files") {
		t.Fatalf("retained unindexed pack ceiling not enforced: %v", err)
	}
	// Exercise the actual publisher as well as its standalone count.
	// The incoming fixture pair needs a distinct, as-yet-absent name.
	stem := filepath.Join(filepath.Dir(f.pack), "pack-"+strings.Repeat("f", 40))
	pack, index := stem+".pack", stem+".idx"
	writeSealedPackFixture(t, pack, fixturePackBytes)
	writeSealedPackFixture(t, index, fixtureIndexBytes)
	verifyCalls, linkCalls := 0, 0
	err = publishSealedPackWithLink(t.Context(), f.dest, pack, index, 1<<20, func(_ context.Context, gotPack, gotIndex string) error {
		verifyCalls++
		if gotPack != pack || gotIndex != index {
			t.Fatal("publisher did not verify the incoming pair")
		}
		return nil
	}, func(string, string) error {
		linkCalls++
		return nil
	})
	if !errors.Is(err, errRetainedUnindexedPackLimit) || verifyCalls != 0 || linkCalls != 0 {
		t.Fatalf("fresh publication crossed retained-pack ceiling: verify=%d link=%d err=%v", verifyCalls, linkCalls, err)
	}
	entries, err := os.ReadDir(f.dest)
	if err != nil || len(entries) != len(before) || len(entries) != undiscoverablePackLimit {
		t.Fatalf("older retained names were changed: %v %v", entries, err)
	}
	for i, entry := range entries {
		if entry.Name() != before[i].Name() {
			t.Fatalf("older retained name changed from %q to %q", before[i].Name(), entry.Name())
		}
	}
}

func TestExistingExactStockPackCanGainIndexAtRetainedLimit(t *testing.T) {
	executable, err := exec.LookPath("git")
	if err != nil {
		t.Skip("stock Git unavailable")
	}
	owner, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(filepath.Join(owner, "manager"), executable)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	source, sealed, stable := filepath.Join(owner, "source"), filepath.Join(owner, "sealed"), filepath.Join(owner, "stable")
	for _, dir := range []string{source, sealed, stable} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(input string, argv ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, executable, argv...)
		cmd.Dir, cmd.Env, cmd.Stdin = owner, m.env, strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("stock Git fixture: %v (%s)", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("", "init", "--bare", "--object-format=sha1", "--quiet", "--template=", "--", source)
	var exactPack, exactIndex string
	for i := range undiscoverablePackLimit {
		blob := git(fmt.Sprintln("ordinary retained content", i), "--git-dir="+source, "hash-object", "-w", "--stdin")
		name := "pack-" + git(blob+"\n", "--git-dir="+source, "-c", "pack.writeReverseIndex=false", "pack-objects", filepath.Join(sealed, "pack"))
		exactPack, exactIndex = filepath.Join(sealed, name+".pack"), filepath.Join(sealed, name+".idx")
		// Existing inert artifacts have ordinary, independently produced bytes.
		contents, err := os.ReadFile(exactPack)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stable, name+".pack"), contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	publication, stopPublication := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopPublication()
	ctx = publication
	packDestination := filepath.Join(stable, filepath.Base(exactPack))
	before := readFileIdentity(t, packDestination)
	const budget = 1 << 20
	verify := func(ctx context.Context, pack, index string) error {
		read := func(ctx context.Context, dir, token string, args ...string) (string, error) {
			return m.fetchOutput(ctx, dir, token, args...)
		}
		return verifySealedSHA1PackWithOutput(ctx, pack, index, budget, read)
	}
	expectedDestIndex := filepath.Join(stable, filepath.Base(exactIndex))
	injected := func(from, to string) error {
		if from != exactIndex || to != expectedDestIndex {
			t.Fatalf("unexpected publication: %q -> %q", from, to)
		}
		return &os.LinkError{Op: "link", Old: from, New: to, Err: syscall.ENOSPC}
	}
	if err := publishSealedPackWithLink(ctx, stable, exactPack, exactIndex, budget, verify, injected); !errors.Is(err, errFetchPublishDiskFull) || !errors.Is(err, errMaterialize) {
		t.Fatalf("publication did not preserve bounded pressure classification: %v", err)
	}
	if after, err := os.Stat(packDestination); err != nil || !os.SameFile(before, after) {
		t.Fatalf("failed index publication modified retained pack: %v", err)
	}
	requireSealedPackAbsent(t, expectedDestIndex)
	if err := publishSealedPack(ctx, stable, exactPack, exactIndex, budget, verify); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(packDestination)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("index publication replaced the retained pack: %v", err)
	}
	entries, err := os.ReadDir(stable)
	if err != nil || len(entries) != undiscoverablePackLimit+1 {
		t.Fatalf("repair did not add only the exact index: %v %v", entries, err)
	}
	expectedIndex, err := os.ReadFile(exactIndex)
	if err != nil {
		t.Fatal(err)
	}
	repairedIndex := filepath.Base(exactIndex)
	actualIndex, err := os.ReadFile(filepath.Join(stable, repairedIndex))
	if err != nil || !bytes.Equal(actualIndex, expectedIndex) {
		t.Fatalf("repair did not publish the matching index: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".idx") && entry.Name() != repairedIndex {
			t.Fatalf("repair indexed an unrelated retained pack: %s", entry.Name())
		}
	}
	if err := checkUndiscoverablePackBudget(ctx, stable); err != nil {
		t.Fatalf("repair did not free one retained slot: %v", err)
	}
}
