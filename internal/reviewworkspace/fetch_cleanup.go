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
		return m.removeTrackedFetchScratch(ctx, path)
	})
}

const disposedFetchScratchPrefix = "fetch-disposed-v1-"
const disposedFetchCleanupBudget = 250 * time.Millisecond

// A still-running trusted Git group may outlive the cancelled command. Keep
// only in-process observations of groups this manager actually started;
// restart or loss of the observation does not grant disposal.
type fetchScratchCustody struct {
	identity os.FileInfo
	pending  []func() bool
	unknown  bool
}

func newFetchScratchCustody(path string) *fetchScratchCustody {
	// A rooted stat captures handle-derived identity on Windows rather than
	// deferring file-ID resolution until a later SameFile comparison.
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return &fetchScratchCustody{unknown: true}
	}
	defer parent.Close()
	identity, err := parent.Lstat(filepath.Base(path))
	return &fetchScratchCustody{identity: identity, unknown: err != nil || !identity.IsDir()}
}

func (c *fetchScratchCustody) confirmed() bool {
	if c.unknown {
		return false
	}
	// A positive observation proves the original writer is gone. Retain
	// it across retries (Unix can later reuse the numeric group ID).
	for len(c.pending) != 0 {
		if !c.pending[0]() {
			return false
		}
		c.pending[0] = nil
		c.pending = c.pending[1:]
	}
	return true
}

func (m *Manager) rememberFetchScratch(path string, custody *fetchScratchCustody) {
	m.fetchCustodyMu.Lock()
	defer m.fetchCustodyMu.Unlock()
	if m.fetchCustody == nil {
		m.fetchCustody = make(map[string]*fetchScratchCustody)
	}
	if len(m.fetchCustody) >= maxQuarantinedFetches {
		// An offline operator may already have moved a previous slot. Bound
		// the process-local ledger even under inconsistent filesystem state.
		for name := range m.fetchCustody {
			if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
				delete(m.fetchCustody, name)
			}
		}
	}
	if len(m.fetchCustody) < maxQuarantinedFetches {
		m.fetchCustody[path] = custody
	}
}

func (m *Manager) finishFetchScratch(ctx context.Context, path string, custody *fetchScratchCustody) {
	if custody.unknown {
		return
	}
	if !custody.confirmed() {
		m.rememberFetchScratch(path, custody)
		return
	}
	// Record disposal even if cancellation stopped foreground disk cleanup.
	// The next fetch or maintenance pass can safely remove the retired name.
	retired, err := markDisposedFetchScratch(path, custody.identity)
	if err != nil {
		// Keep the positive witness even if the filesystem could not publish
		// the durable marker. Maintenance will retry this exact directory.
		m.rememberFetchScratch(path, custody)
		return
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, disposedFetchCleanupBudget)
	defer cancel()
	_ = removeFetchScratch(cleanupCtx, retired)
}

var errFetchScratchWriterUnconfirmed = errors.New("fetch scratch writer exit unconfirmed")

func (m *Manager) removeTrackedFetchScratch(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.HasPrefix(filepath.Base(path), disposedFetchScratchPrefix) {
		return removeFetchScratch(ctx, path)
	}
	m.fetchCustodyMu.Lock()
	custody := m.fetchCustody[path]
	m.fetchCustodyMu.Unlock()
	if custody == nil || !custody.confirmed() {
		return errFetchScratchWriterUnconfirmed
	}
	retired, err := markDisposedFetchScratch(path, custody.identity)
	if err != nil {
		return err
	}
	m.fetchCustodyMu.Lock()
	delete(m.fetchCustody, path)
	m.fetchCustodyMu.Unlock()
	return removeFetchScratch(ctx, retired)
}

// The retired name is durable proof, separate from recursive cleanup. Check
// the original directory identity again before recording it.
func markDisposedFetchScratch(path string, expected os.FileInfo) (string, error) {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer parent.Close()
	name := filepath.Base(path)
	before, err := parent.Lstat(name)
	if err != nil || expected == nil || !before.IsDir() || !os.SameFile(before, expected) {
		return "", errMaterialize
	}
	disposed := disposedFetchScratchPrefix + strings.TrimPrefix(name, "fetch-")
	if _, err := parent.Lstat(disposed); !errors.Is(err, os.ErrNotExist) {
		return "", errMaterialize
	}
	if err := parent.Rename(name, disposed); err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), disposed), nil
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
	if err := ctx.Err(); err != nil {
		return err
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
