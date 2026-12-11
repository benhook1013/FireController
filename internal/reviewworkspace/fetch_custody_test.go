//go:build unix || windows

package reviewworkspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestBoundedFetchInvocationProvesCleanWriterExit(t *testing.T) {
	if os.Getenv("FC_TEST_FETCH_DISPOSAL_CHILD") == "1" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, self, "-test.run=^TestBoundedFetchInvocationProvesCleanWriterExit$")
	command.Env = append(os.Environ(), "FC_TEST_FETCH_DISPOSAL_CHILD=1")
	command.WaitDelay = time.Second
	if disposed, err := runFetchWithCustody(command); err != nil || !disposed {
		t.Fatalf("ordinary owned writer did not supply disposal evidence: %v (%v)", err, disposed)
	}
}

func TestFetchScratchRetryReclaimsOnlyTheObservedDisposedSlot(t *testing.T) {
	manager := &Manager{root: t.TempDir()}
	quarantine := filepath.Join(manager.root, "fetch-scratch")
	if err := os.Mkdir(quarantine, 0700); err != nil {
		t.Fatal(err)
	}
	path, err := os.MkdirTemp(quarantine, "fetch-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "fixture"), []byte("ordinary scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	disposed := false
	custody := newFetchScratchCustody(path)
	custody.pending = []func() bool{func() bool { return disposed }}
	manager.finishFetchScratch(t.Context(), path, custody)
	if err := manager.pruneRetainedFetchScratch(t.Context()); !errors.Is(err, errMaterialize) {
		t.Fatalf("active custody did not preserve the slot: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("active scratch was removed", err)
	}

	disposed = true
	reopened := &Manager{root: manager.root}
	if err := reopened.pruneRetainedFetchScratch(t.Context()); !errors.Is(err, errMaterialize) {
		t.Fatalf("restarted manager inherited process-local proof: %v", err)
	}
	if err := manager.pruneRetainedFetchScratch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if dirs, err := fetchScratchDirs(quarantine); err != nil || len(dirs) != 0 {
		t.Fatalf("confirmed-disposed slot reserved: %v, %v", dirs, err)
	}
}

func TestFetchScratchRetainsExactWitnessUntilDispositionRenameCanRetry(t *testing.T) {
	manager := &Manager{root: t.TempDir()}
	quarantine := filepath.Join(manager.root, "fetch-scratch")
	if err := os.Mkdir(quarantine, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(quarantine, "fetch-fixture")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	retired := filepath.Join(quarantine, disposedFetchScratchPrefix+"fixture")
	if err := os.WriteFile(retired, []byte("synthetic collision"), 0600); err != nil {
		t.Fatal(err)
	}
	custody := newFetchScratchCustody(path)
	observations := 0
	custody.pending = append(custody.pending, func() bool {
		observations++
		return observations == 1
	})
	manager.finishFetchScratch(t.Context(), path, custody)
	if _, err := os.Stat(path); err != nil {
		t.Fatal("failed retirement removed its source", err)
	}
	if err := os.Remove(retired); err != nil {
		t.Fatal(err)
	}
	if err := manager.pruneRetainedFetchScratch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if dirs, err := fetchScratchDirs(quarantine); err != nil || len(dirs) != 0 {
		t.Fatalf("retried witness did not reclaim slot: %v, %v", dirs, err)
	}
	if observations != 1 {
		t.Fatalf("re-read the observer %d times after known disposal", observations)
	}
}

func TestFreeFetchScratchSlotRefreshesRenamedResidue(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"fetch-rename", "fetch-free"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got, err := freeFetchScratchSlot(t.Context(), root, []string{"fetch-rename", "fetch-free"}, func(path string) error {
		if filepath.Base(path) == "fetch-rename" {
			if err := os.Rename(path, filepath.Join(root, disposedFetchScratchPrefix+"rename")); err != nil {
				t.Fatal(err)
			}
			return errors.New("synthetic transient removal failure")
		}
		return os.Remove(path)
	})
	if err != nil || len(got) != 1 || got[0] != disposedFetchScratchPrefix+"rename" {
		t.Fatal("stale scratch inventory", got, err)
	}
}
