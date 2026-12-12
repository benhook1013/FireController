package offsite

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/backupphase"
)

func batchTestLeasePath(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The lease needs a private directory; TempDir's mode follows the umask.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "phase.lock")
}

func TestBatchPhaseLeaseBlocksStagingAndResumes(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	b.PhaseLease = batchTestLeasePath(t)
	if e := os.WriteFile(b.PhaseLease, nil, 0600); e != nil {
		t.Fatal(e)
	}
	release, e := backupphase.Acquire(t.Context(), b.PhaseLease)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, e = pushBatch(ctx, b, cs, ts); e == nil {
		t.Fatal("batch overlapped")
	}
	if _, e = os.Stat(filepath.Join(b.StateDir, "work")); !os.IsNotExist(e) {
		t.Fatal("created staging before lease", e)
	}
	release()
	if _, e = pushBatch(t.Context(), b, cs, ts); e != nil {
		t.Fatal(e)
	}
	r, e := backupphase.Acquire(t.Context(), b.PhaseLease)
	if e != nil {
		t.Fatal(e)
	}
	r()
}
func TestBatchPhaseLeaseSurvivesSourceLoss(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	b.PhaseLease = batchTestLeasePath(t)
	if e := os.WriteFile(b.PhaseLease, nil, 0600); e != nil {
		t.Fatal(e)
	}
	for _, tr := range ts {
		tr.(*memoryTransport).corruptDownload = true
	}
	if _, e := pushBatch(t.Context(), b, cs, ts); e == nil {
		t.Fatal("expected pending")
	}
	if e := os.RemoveAll(cs[0].SourceRoot); e != nil {
		t.Fatal(e)
	}
	for _, tr := range ts {
		tr.(*memoryTransport).corruptDownload = false
	}
	got, e := pushBatch(t.Context(), b, cs, ts)
	if e != nil || len(got.Destinations) != 3 {
		t.Fatal(got, e)
	}
}

func TestBatchPhaseLeasePreservesBusyRefusal(t *testing.T) {
	_, b, cs, ts := batchFixture(t)
	b.PhaseLease = batchTestLeasePath(t)
	if e := os.WriteFile(b.PhaseLease, nil, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.MkdirAll(b.StateDir, 0700); e != nil {
		t.Fatal(e)
	}
	f, e := os.OpenFile(filepath.Join(b.StateDir, "batch.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	if e = lock(f); e != nil {
		t.Fatal(e)
	}
	release, e := backupphase.Acquire(t.Context(), b.PhaseLease)
	if e != nil {
		t.Fatal(e)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, e = pushBatch(ctx, b, cs, ts)
	wantCode(t, e, "offsite_busy")
	if ctx.Err() != nil {
		t.Fatal("duplicate waited for shared phase", ctx.Err())
	}
}
