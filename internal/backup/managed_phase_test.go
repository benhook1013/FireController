package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/backupphase"
	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestManagedPhaseLeaseBlocksGrowthAndReleases(t *testing.T) {
	f, m := newManagedFixture(t, 1)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The lease needs a private directory; TempDir's mode follows the umask.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "phase.lock")
	if e := os.WriteFile(p, nil, 0600); e != nil {
		t.Fatal(e)
	}
	cfg := m.config
	cfg.PhaseLease = p
	m, err = NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if m.config.PhaseLease != "" || m.phaseLease != p {
		t.Fatal("runtime lease persisted as restore authority")
	}
	phaseCtx, cancelPhase := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancelPhase()
	release, e := backupphase.Acquire(phaseCtx, p)
	if e != nil {
		t.Fatal(e)
	}
	called := false
	original := m.create
	m.create = func(ctx context.Context, s *core.Store, a, b string) (createdBundle, error) {
		called = true
		return original(ctx, s, a, b)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if e = m.attempt(ctx); e == nil || called {
		t.Fatal("lease permitted growth", e, called)
	}
	release()
	if e = m.attempt(phaseCtx); e != nil {
		t.Fatal(e)
	}
	removed := false
	originalRemove := m.remove
	m.remove = func(ctx context.Context, path string, manifest Manifest) error {
		wait, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		if r, e := backupphase.Acquire(wait, p); e == nil {
			r()
			t.Fatal("lease released before retention")
		}
		removed = true
		return originalRemove(ctx, path, manifest)
	}
	if e = m.attempt(phaseCtx); e != nil {
		t.Fatal(e)
	}
	if !removed {
		t.Fatal("retention proof did not remove candidate")
	}
	if !called {
		t.Fatal("worker failed to resume")
	}
	verifyCtx, cancelVerify := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelVerify()
	r, e := backupphase.Acquire(verifyCtx, p)
	if e != nil {
		t.Fatal(e)
	}
	r()
}
