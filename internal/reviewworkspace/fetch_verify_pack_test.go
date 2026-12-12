package reviewworkspace

import (
	"context"
	"crypto/sha1"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type sealedSHA1Fixture struct {
	manager *Manager
	pack    string
	index   string
	size    int64
}

func generatedSealedSHA1Fixture(t *testing.T) sealedSHA1Fixture {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git unavailable")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(filepath.Join(root, "manager"), git)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, git, args...)
		cmd.Dir = root
		cmd.Env = m.env
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("local synthetic pack fixture: %v (%s)", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	source := filepath.Join(root, "synthetic.git")
	run("", "init", "--quiet", "--bare", "--object-format=sha1", "--template=", "--", source)
	oid := run("isolated tiny object for pack verification", "--git-dir="+source, "hash-object", "-w", "--stdin")
	if !lowerHex(oid, 2*sha1.Size) {
		t.Fatal("fixture did not generate a SHA-1 object")
	}
	private := filepath.Join(root, ".publish-synthetic")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	digest := run(oid+"\n", "--git-dir="+source, "-c", "pack.writeReverseIndex=false", "pack-objects", filepath.Join(private, "pack"))
	if !lowerHex(digest, 2*sha1.Size) {
		t.Fatal("fixture did not generate a SHA-1 pack")
	}
	pack := filepath.Join(private, "pack-"+digest+".pack")
	index := filepath.Join(private, "pack-"+digest+".idx")
	ps, err := os.Stat(pack)
	if err != nil {
		t.Fatal(err)
	}
	is, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	// The positively identified pair must verify without consulting even its
	// synthetic source repository. Nothing in this fixture requires a commit.
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	return sealedSHA1Fixture{m, pack, index, ps.Size() + is.Size()}
}

func TestVerifySealedSHA1PackRealPairWithoutRepository(t *testing.T) {
	f := generatedSealedSHA1Fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.manager.verifySealedSHA1Pack(ctx, f.pack, f.index, f.size); err != nil {
		t.Fatalf("verified local pair refused: %v", err)
	}
	rawDotPath := func(path string) string {
		return filepath.Dir(path) + string(os.PathSeparator) + "." + string(os.PathSeparator) + filepath.Base(path)
	}
	for _, pair := range [][2]string{{rawDotPath(f.pack), f.index}, {f.pack, rawDotPath(f.index)}} {
		if err := f.manager.verifySealedSHA1Pack(ctx, pair[0], pair[1], f.size); !errors.Is(err, errInput) {
			t.Fatalf("non-canonical input was not refused before verification: %v", err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(f.pack))
	if err != nil || len(entries) != 2 {
		t.Fatalf("verification created extra files: %v, %v", entries, err)
	}
	if err := f.manager.verifySealedSHA1Pack(ctx, f.pack, f.index, f.size-1); !errors.Is(err, errVerification) {
		t.Fatalf("over-budget pair accepted: %v", err)
	}
	if err := f.manager.verifySealedSHA1Pack(context.Background(), f.pack, f.index, f.size); !errors.Is(err, errInput) {
		t.Fatalf("unbounded verifier invocation accepted: %v", err)
	}
	cancel()
	if err := f.manager.verifySealedSHA1Pack(ctx, f.pack, f.index, f.size); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled invocation accepted: %v", err)
	}
}

func TestVerifySealedSHA1PackRejectsRehashedWrongIndexRecord(t *testing.T) {
	f := generatedSealedSHA1Fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	index, err := os.ReadFile(f.index)
	if err != nil || len(index) != 8+256*4+sha1.Size+4+4+2*sha1.Size {
		t.Fatalf("fixture lacks the expected one-object version-two index: %d, %v", len(index), err)
	}
	// Change a benign fixture index object's CRC and recompute the index
	// envelope digest. The pack, canonical filenames and the pack trailer
	// in the index all remain exact. Git must reject the wrong index record.
	index[8+256*4+sha1.Size] ^= 1
	sum := sha1.Sum(index[:len(index)-sha1.Size])
	copy(index[len(index)-sha1.Size:], sum[:])
	if err := os.Chmod(f.index, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.index, index, 0o600); err != nil {
		t.Fatal(err)
	}
	pack, err := os.ReadFile(f.pack)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyPackEnvelope(ctx, f.pack, f.index, pack[len(pack)-sha1.Size:], f.size); err != nil {
		t.Fatalf("fixture did not reach trusted Git's structural verification: %v", err)
	}
	if err := f.manager.verifySealedSHA1Pack(ctx, f.pack, f.index, f.size); !errors.Is(err, errVerification) {
		t.Fatalf("bad object/index CRC accepted: %v", err)
	}
}

func TestVerifySealedSHA1PackRejectsWrongContentIdentity(t *testing.T) {
	f := generatedSealedSHA1Fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	base := filepath.Join(filepath.Dir(f.pack), "pack-"+strings.Repeat("0", 2*sha1.Size))
	if err := os.Rename(f.pack, base+".pack"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.index, base+".idx"); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.verifySealedSHA1Pack(ctx, base+".pack", base+".idx", f.size); !errors.Is(err, errVerification) {
		t.Fatalf("correct paired bytes published under wrong basename: %v", err)
	}
}

func TestVerifySealedSHA1PackWithExactClosedPublisherSource(t *testing.T) {
	f := generatedSealedSHA1Fixture(t)
	destination := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	verified := false
	err := publishSealedPack(ctx, destination, f.pack, f.index, f.size, func(ctx context.Context, pack, index string) error {
		if pack != f.pack || index != f.index {
			t.Fatal("publisher did not verify the original private sealed pair")
		}
		requireSealedPackAbsent(t, filepath.Join(destination, filepath.Base(pack)))
		requireSealedPackAbsent(t, filepath.Join(destination, filepath.Base(index)))
		verified = true
		return f.manager.verifySealedSHA1Pack(ctx, pack, index, f.size)
	})
	if err != nil || !verified {
		t.Fatalf("publisher did not verify and publish the real private pair: verified=%v, err=%v", verified, err)
	}
	for _, source := range []string{f.pack, f.index} {
		want, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		requireSealedPackBytes(t, filepath.Join(destination, filepath.Base(source)), string(want))
	}
}
