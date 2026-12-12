package offsite

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benhook1013/FireController/internal/backupphase"
)

func batchTestLeasePath(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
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
	if e := privateDir(b.StateDir, true); e != nil {
		t.Fatal(e)
	}
	work, e := prepareWork(canonicalBatchWorkspaceOwner(b, cs))
	if e != nil {
		t.Fatal(e)
	}
	sentinel := filepath.Join(work, "interrupted-preparation")
	const sentinelContents = "phase owner must not reclaim this yet"
	if e = os.WriteFile(sentinel, []byte(sentinelContents), 0600); e != nil {
		t.Fatal(e)
	}
	release, e := backupphase.Acquire(t.Context(), b.PhaseLease)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(release)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, e = pushBatch(ctx, b, cs, ts)
	wantCode(t, e, "offsite_cancelled")
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != sentinelContents {
		t.Fatalf("phase-blocked batch changed owned staging: %q, %v", got, err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := pushBatch(ctx, b, cs, ts)
			done <- err
		}()
		// While the lease is held, the only durable wait for this batch
		// is the contended Acquire retry timer. No wall-clock guess.
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("batch returned before lease release: %v", err)
		default:
		}
		if got, err := os.ReadFile(sentinel); err != nil || string(got) != sentinelContents {
			t.Fatalf("waiting batch changed owned staging: %q, %v", got, err)
		}
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("batch did not reclaim interrupted staging after phase release: %v", err)
	}
	r, e := backupphase.TryAcquire(t.Context(), b.PhaseLease)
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
