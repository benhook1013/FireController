package offsite

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Opt-in bounded representative capture-volume test; not a production node
// benchmark. du measures allocated workspace bytes, excluding immutable source.
func TestBatchRepresentativeStagingPeak(t *testing.T) {
	if os.Getenv("FC_TEST_BATCH_PEAK") != "1" || runtime.GOOS == "windows" {
		t.Skip("opt-in disk workload")
	}
	f := newFixture(t)
	f.c.MaxBundleBytes = 2 << 30
	captures := filepath.Join(f.dir, "review-captures")
	if err := os.Mkdir(captures, 0700); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(17))
	data := make([]byte, 148212)
	for i := 0; i < 7926; i++ {
		rng.Read(data[:23000])
		if err := os.WriteFile(filepath.Join(captures, fmt.Sprintf("review_attempt_%032x.json", i+1)), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	summary := f.bundle(t)
	root := t.TempDir()
	work := filepath.Join(root, "shared")
	os.Mkdir(work, 0700)
	var peak, samples atomic.Int64
	stop := make(chan struct{})
	done := make(chan struct{})
	sample := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "du", "-sk", root)
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("du sample: %w", ctx.Err())
			}
			if transientDUSample(err, stderr.String(), root) {
				return nil
			}
			return fmt.Errorf("du -sk: %w (%s)", err, stderr.String())
		}
		fields := strings.Fields(string(out))
		if len(fields) == 0 {
			return fmt.Errorf("du -sk returned no output")
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || n < 0 || n > (1<<63-1)/1024 {
			return fmt.Errorf("du -sk did not return a valid KiB count: %q", fields[0])
		}
		n *= 1024
		samples.Add(1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		return nil
	}
	failures := make(chan error, 1)
	sampleBackground := func() {
		if err := sample(); err != nil {
			select {
			case failures <- err:
			default:
			}
		}
	}
	go func() {
		defer close(done)
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				sampleBackground()
				return
			case <-tick.C:
				sampleBackground()
			}
		}
	}()
	join := sync.OnceFunc(func() {
		close(stop)
		<-done
		select {
		case err := <-failures:
			t.Error(err)
		default:
		}
	})
	defer join()
	p := &batchPreparation{work: work}
	archive := filepath.Join(root, "pending.tar.gz")
	r, e := p.linkArchive(t.Context(), summary, archive, f.c)
	if e != nil {
		t.Fatal(e)
	}
	remote := memory()
	body, e := os.ReadFile(archive)
	if e != nil {
		t.Fatal(e)
	}
	provider := filepath.Join(root, "provider")
	os.Mkdir(provider, 0700)
	s := &session{c: f.c, work: provider, transport: remote, batch: p}
	remote.files[s.object(r, "archive.tar.gz")] = body
	for i := 0; i < 3; i++ {
		if e = s.verifyRemote(t.Context(), r); e != nil {
			t.Fatal(e)
		}
	}
	if err := sample(); err != nil {
		t.Fatal(err)
	}
	join()
	if samples.Load() == 0 {
		t.Fatal("no successful staging sample")
	}
	t.Logf("captures=7926 payload=%d archive=%d sampled_allocated_staging_peak=%d interval=25ms; transient peak may be missed", int64(len(data))*7926, r.ArchiveBytes, peak.Load())
}

// GNU and BSD du can emit an ENOENT per vanished child while scanning a live
// workspace. Never consume a partial total or overlook concurrent tool errors.
func transientDUSample(err error, stderr, root string) bool {
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || strings.TrimSpace(stderr) == "" {
		return false
	}
	for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
		if !strings.HasPrefix(line, "du: ") || !strings.HasSuffix(line, ": No such file or directory") {
			return false
		}
		name := strings.TrimSuffix(strings.TrimPrefix(line, "du: "), ": No such file or directory")
		name = strings.TrimPrefix(name, "cannot access ")
		name = strings.Trim(name, "'\"")
		// Successful prior samples do not excuse losing the entire operand.
		if filepath.Clean(name) == filepath.Clean(root) {
			return false
		}
	}
	return true
}

func TestBatchPeakDropsOnlyVanishedEntrySamples(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix du fixture")
	}
	exitOne := exec.Command("sh", "-c", "exit 1").Run()
	exitTwo := exec.Command("sh", "-c", "exit 2").Run()
	gnu := "du: cannot access 'fixture/inspect': No such file or directory\n"
	bsd := "du: fixture/archive: No such file or directory\n"
	if !transientDUSample(exitOne, gnu+bsd, "fixture") {
		t.Fatal("normal cleanup interrupted the sample")
	}
	for _, stderr := range []string{"", "du: invalid option\n", "du: cannot access 'fixture': No such file or directory\n", "du: fixture: No such file or directory\n", gnu + "du: fixture: Permission denied\n"} {
		if transientDUSample(exitOne, stderr, "fixture") {
			t.Fatalf("unrelated tool failure discarded: %q", stderr)
		}
	}
	if transientDUSample(exitTwo, gnu, "fixture") || transientDUSample(os.ErrNotExist, gnu, "fixture") {
		t.Fatal("unrelated tool failure discarded")
	}
}
