package reviewworkspace

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Retained residue is maintenance, not part of a successful source request.
// Never wait for an active fetch; the cross-process lease is also held by
// Fetch while using any of these paths.
func (m *Manager) pruneRetainedFetchScratch(ctx context.Context) (result error) {
	quarantine := filepath.Join(m.root, "fetch-scratch")
	if err := privateDirectory(quarantine, false); err != nil {
		if _, statErr := os.Lstat(quarantine); errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		return err
	}
	lease, err := lockFetchScratch(ctx, quarantine)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, errFetchScratchLeaseBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, lease.Close()) }()
	dirs, err := fetchScratchDirs(quarantine)
	if err != nil {
		return err
	}
	return cleanFetchScratchDirs(ctx, quarantine, dirs, func(path string) error {
		return removeFetchScratch(ctx, path)
	})
}

const disposedFetchScratchPrefix = "fetch-disposed-v1-"
const disposedFetchCleanupBudget = 250 * time.Millisecond

// Transition only this lease holder's freshly created root. The new name
// records positive disposal independently of recursive cleanup, so a later
// lease holder can finish a partial removal without trusting absence of files.
func releaseDisposedFetchScratch(ctx context.Context, path string) {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return
	}
	defer parent.Close()
	name := filepath.Base(path)
	disposed := disposedFetchScratchPrefix + strings.TrimPrefix(name, "fetch-")
	if _, err := parent.Lstat(disposed); !errors.Is(err, os.ErrNotExist) {
		return
	}
	if err := parent.Rename(name, disposed); err != nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, disposedFetchCleanupBudget)
	defer cancel()
	_ = removeFetchScratch(cleanupCtx, filepath.Join(filepath.Dir(path), disposed))
}

// removeFetchScratch cooperatively removes one owned, uniquely named scratch
// tree. Keep work in the lease holder and leave any unfinished tree for a
// later owner; the lease file is outside this subtree. Individual filesystem
// calls are not necessarily interruptible.
func removeFetchScratch(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	owner, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer owner.Close()
	name := filepath.Base(path)
	if !strings.HasPrefix(name, disposedFetchScratchPrefix) {
		return errMaterialize
	}
	before, err := owner.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !before.IsDir() {
		return errMaterialize
	}
	scratch, err := owner.OpenRoot(name)
	if err != nil {
		return err
	}
	opened, err := scratch.Stat(".")
	if err != nil || !os.SameFile(before, opened) {
		_ = scratch.Close()
		return errMaterialize
	}
	if err := errors.Join(emptyFetchScratchDir(ctx, scratch, 0), scratch.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	after, err := owner.Lstat(name)
	if err != nil || !after.IsDir() || !os.SameFile(before, after) {
		return errMaterialize
	}
	return owner.Remove(name)
}

// Git's owned bare scratch layout needs only a few directory levels. Refuse
// an unexpectedly deep tree without retaining unbounded directory handles.
const fetchScratchCleanupMaxDepth = 32

func removeFetchScratchEntry(ctx context.Context, root *os.Root, name string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		if depth >= fetchScratchCleanupMaxDepth {
			return errMaterialize
		}
		child, err := root.OpenRoot(name)
		if err != nil {
			return err
		}
		opened, err := child.Stat(".")
		if err != nil || !os.SameFile(info, opened) {
			return errors.Join(errMaterialize, err, child.Close())
		}
		if err := errors.Join(emptyFetchScratchDir(ctx, child, depth+1), child.Close()); err != nil {
			return err
		}
		current, err := root.Lstat(name)
		if err != nil || !current.IsDir() || !os.SameFile(info, current) {
			return errMaterialize
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := root.Remove(name); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Read and remove through the same pinned directory root. A replacement at
// its original path must never become the parent of this batch's entry names.
func emptyFetchScratchDir(ctx context.Context, root *os.Root, depth int) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, dir.Close()) }()

	// Retain the cursor so an unremovable first entry cannot keep the
	// remaining entries from being visited. Store at most one entry error.
	var first error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(32)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return errors.Join(first, readErr)
		}
		for _, entry := range entries {
			if err := removeFetchScratchEntry(ctx, root, entry.Name(), depth); err != nil && first == nil {
				first = err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return first
		}
	}
}
