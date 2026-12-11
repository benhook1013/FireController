package backupphase

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func leaseRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func leaseFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(leaseRoot(t), "phase.lock")
	if e := os.WriteFile(p, nil, 0600); e != nil {
		t.Fatal(e)
	}
	return p
}
func TestLeaseCancellationAndRelease(t *testing.T) {
	p := leaseFile(t)
	release, e := Acquire(t.Context(), p)
	if e != nil {
		t.Fatal(e)
	}
	release = sync.OnceFunc(release)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if r, e := Acquire(ctx, p); e == nil {
		r()
		t.Fatal("overlapping owner")
	} else if !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	release()
	reacquireCtx, stopReacquire := context.WithTimeout(t.Context(), time.Second)
	defer stopReacquire()
	r, e := Acquire(reacquireCtx, p)
	if e != nil {
		t.Fatal(e)
	}
	r()
	if _, e := os.Stat(p); e != nil {
		t.Fatal("release removed shared inode", e)
	}
}
func TestLeaseRefusesUnprovisionedAndSymlink(t *testing.T) {
	p := leaseFile(t)
	for _, bad := range []string{"relative", p + "missing", filepath.Dir(p)} {
		if r, e := Acquire(t.Context(), bad); e == nil {
			r()
			t.Fatal(bad)
		}
	}
	link := p + "link"
	if os.Symlink(p, link) == nil {
		if r, e := Acquire(t.Context(), link); e == nil {
			r()
			t.Fatal("symlink")
		}
	}
}
func TestLeaseProcessDeath(t *testing.T) {
	if p := os.Getenv("FC_PHASE_TEST_CHILD"); p != "" {
		r, e := Acquire(context.Background(), p)
		if e != nil {
			os.Exit(2)
		}
		defer r()
		os.Stdout.Write([]byte("ready\n"))
		time.Sleep(time.Minute)
		return
	}
	p := leaseFile(t)
	startup, cancelStartup := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelStartup()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLeaseProcessDeath$")
	cmd.Env = append(os.Environ(), "FC_PHASE_TEST_CHILD="+p)
	out, e := cmd.StdoutPipe()
	if e != nil {
		t.Fatal(e)
	}
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	type readiness struct {
		text string
		err  error
	}
	ready := make(chan readiness, 1)
	go func() {
		buf := make([]byte, 6)
		_, err := io.ReadFull(out, buf)
		ready <- readiness{string(buf), err}
	}()
	select {
	case result := <-ready:
		if result.err != nil || result.text != "ready\n" {
			t.Fatalf("lease owner readiness response %q: %v", result.text, result.err)
		}
	case <-startup.Done():
		t.Fatalf("lease owner readiness: %v", startup.Err())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if r, e := Acquire(ctx, p); e == nil {
		r()
		t.Fatal("child did not own lock")
	} else if !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	if e = cmd.Process.Kill(); e != nil {
		t.Fatal(e)
	}
	cmd.Wait()
	ctx2, cancel2 := context.WithTimeout(t.Context(), time.Second)
	defer cancel2()
	r, e := Acquire(ctx2, p)
	if e != nil {
		t.Fatal("crash did not release", e)
	}
	r()
}

func TestLeaseRefusesReplaceableParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix directory custody")
	}
	dir := filepath.Join(leaseRoot(t), "unsafe")
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	p := filepath.Join(dir, "phase.lock")
	if e := os.WriteFile(p, nil, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Chmod(dir, 0777); e != nil {
		t.Fatal(e)
	}
	if r, e := Acquire(t.Context(), p); e == nil {
		r()
		t.Fatal("replaceable inode admitted")
	}
}

func TestLeaseParentOwnerTrust(t *testing.T) {
	if !trustedUID(0, 1300) || !trustedUID(1300, 1300) || trustedUID(1301, 1300) || trustedUID(1300, 0) {
		t.Fatal("directory custody must trust only root and the service effective UID")
	}
}

func TestValidatePathMatchesLeaseConfigurationSyntax(t *testing.T) {
	dir := leaseRoot(t)
	valid := filepath.Join(dir, "not-yet-provisioned")
	if err := ValidatePath(""); err != nil {
		t.Fatal("optional lease", err)
	}
	if err := ValidatePath(valid); err != nil {
		t.Fatal("lexical validation must not require a file", err)
	}
	for _, bad := range []string{"relative", valid + string(filepath.Separator), valid + "\n"} {
		if err := ValidatePath(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid lease path: %q: %v", bad, err)
		}
	}
}
