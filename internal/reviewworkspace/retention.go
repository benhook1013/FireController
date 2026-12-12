package reviewworkspace

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Prune removes only journal-authorized terminal attempt trees, in bounded
// batches. Renaming before deletion makes interrupted cleanup resumable without
// a second persistence model. os.Root confines even nested symlinks to this root.
// Shared Git caches and durable provider captures are outside this directory.
func (m *Manager) Prune(ctx context.Context, disposable func(context.Context, string) (bool, error)) (int, error) {
	if ctx == nil || disposable == nil || m == nil {
		return 0, errConfiguration
	}
	root, err := m.openOwnedCheckoutRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var cursor pruneCursor
	defer cursor.close()
	return pruneCheckouts(ctx, root, &cursor, disposable)
}

// Only the maintenance loop retains traversal state across passes. A caller
// of Prune still owns an independent bounded sweep with no retained handles.
type pruneCursor struct {
	identity os.FileInfo
	scans    [2]pruneScan // retired first, then ordinary checkouts
}

type pruneScan struct {
	dir     *os.File
	page    []os.DirEntry
	atEnd   bool
	pending os.DirEntry // a candidate whose eligibility did not complete on this pass
}

func (s *pruneScan) close() {
	if s.dir != nil {
		_ = s.dir.Close()
	}
	*s = pruneScan{}
}

func (s *pruneScan) next(root *os.Root) (os.DirEntry, error) {
	if s.pending != nil {
		entry := s.pending
		s.pending = nil
		return entry, nil
	}
	for len(s.page) == 0 {
		if s.atEnd {
			if s.dir != nil {
				_ = s.dir.Close()
				s.dir = nil
			}
			return nil, io.EOF
		}
		var err error
		if s.dir == nil {
			s.dir, err = root.Open(".")
			if err != nil {
				return nil, err
			}
		}
		s.page, err = s.dir.ReadDir(64)
		if err != nil && !errors.Is(err, io.EOF) {
			s.close()
			return nil, err
		}
		s.atEnd = errors.Is(err, io.EOF)
	}
	entry := s.page[0]
	s.page = s.page[1:]
	return entry, nil
}

func (c *pruneCursor) close() {
	for i := range c.scans {
		c.scans[i].close()
	}
	c.identity = nil
}

func (m *Manager) openOwnedCheckoutRoot() (*os.Root, error) {
	if m.layout() != nil || m.checkoutRootIdentity == nil {
		return nil, errConfiguration
	}
	root, err := os.OpenRoot(filepath.Join(m.root, "workspaces"))
	if err != nil {
		return nil, err
	}
	if err := verifyPruneRootIdentity(root, m.checkoutRootIdentity); err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return root, nil
}

func verifyPruneRootIdentity(root *os.Root, expected os.FileInfo) error {
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(expected, opened) {
		return errors.Join(errVerification, err)
	}
	return nil
}

func (m *Manager) pruneWithCursor(ctx context.Context, c *pruneCursor, disposable func(context.Context, string) (bool, error)) (int, error) {
	root, err := m.openOwnedCheckoutRoot()
	if err != nil {
		c.close()
		return 0, err
	}
	defer root.Close()
	return pruneCheckouts(ctx, root, c, disposable)
}

func pruneCheckouts(ctx context.Context, root *os.Root, c *pruneCursor, disposable func(context.Context, string) (bool, error)) (int, error) {
	return pruneCheckoutsWithRemoval(ctx, root, c, disposable, removeRetiredTree)
}

// checkoutCleanupError is returned alone only when the completed checkout
// work established custody and found an independent cleanup failure.
type checkoutCleanupError struct{ cause error }

func (e checkoutCleanupError) Error() string { return e.cause.Error() }
func (e checkoutCleanupError) Unwrap() error { return e.cause }

const checkoutPruneScanLimit = 64

func pruneCheckoutsWithRemoval(ctx context.Context, root *os.Root, c *pruneCursor, disposable func(context.Context, string) (bool, error), remove func(context.Context, *os.Root, string, os.FileInfo) error) (int, error) {
	return pruneCheckoutsWithOperations(ctx, root, c, disposable, root.Rename, remove)
}

func pruneCheckoutsWithOperations(ctx context.Context, root *os.Root, c *pruneCursor, disposable func(context.Context, string) (bool, error), rename func(string, string) error, remove func(context.Context, *os.Root, string, os.FileInfo) error) (int, error) {
	identity, err := root.Stat(".")
	if err != nil {
		c.close()
		return 0, err
	}
	if c.identity == nil || !os.SameFile(c.identity, identity) {
		c.close()
		c.identity = identity
	}
	removed, attempted, scanned := 0, 0, 0
	// Keep only the first independent cleanup failure: report the pass as
	// failed without retaining a diagnostic per candidate.
	var cleanupErr error
	withCleanupErr := func(err error) error {
		if cleanupErr == nil {
			return err
		}
		return errors.Join(cleanupErr, err)
	}
	cleanupOnly := func() error {
		if cleanupErr == nil {
			return nil
		}
		return checkoutCleanupError{cause: cleanupErr}
	}
	// Resume a partially removed tree before admitting more cleanup work.
	for i := range c.scans {
		resuming := i == 0
		scan := &c.scans[i]
		for {
			if ctx.Err() != nil {
				return removed, withCleanupErr(ctx.Err())
			}
			// Cap names examined even when none are journal-disposable.
			// Retain the existing cursor and never carry a decision forward.
			if attempted == 16 || scanned == checkoutPruneScanLimit {
				return removed, cleanupOnly()
			}
			retrying := scan.pending != nil
			entry, err := scan.next(root)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return removed, withCleanupErr(err)
			}
			scanned++
			name := entry.Name()
			if strings.HasPrefix(name, ".retired-") != resuming {
				continue
			}
			id := strings.TrimPrefix(name, ".retired-")
			if !validJournalAttemptID(id) || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			if err := ctx.Err(); err != nil {
				if !retrying {
					scan.pending = entry
				}
				return removed, withCleanupErr(err)
			}
			// Selection never carries forward journal authorization.
			allowed, err := disposable(ctx, id)
			if err != nil {
				// Retry once near the front, then let the cursor finish its
				// sweep. A still-present candidate gets a fresh eligibility
				// read on the next sweep without starving later entries.
				stopErr := ctx.Err()
				if !retrying && (stopErr != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
					scan.pending = entry
				}
				if stopErr != nil && !errors.Is(err, stopErr) {
					err = errors.Join(err, stopErr)
				}
				var recordErr interface{ CheckoutEligibilityRecordError() }
				if stopErr == nil && !errors.Is(err, context.Canceled) &&
					!errors.Is(err, context.DeadlineExceeded) && errors.As(err, &recordErr) {
					// Eligibility for this name was not established. Protect it,
					// report the failure, and continue with independent names.
					if cleanupErr == nil {
						cleanupErr = err
					}
					continue
				}
				return removed, withCleanupErr(err)
			}
			if !allowed {
				continue
			}
			before, err := root.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				continue // the bounded name page can span maintenance passes
			}
			if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
				return removed, withCleanupErr(errors.Join(errVerification, err))
			}
			// A positively authorized collision consumes an attempt, just
			// like a tree whose removal can proceed.
			attempted++
			retired := ".retired-" + id
			if name != retired {
				if _, err := root.Lstat(retired); err == nil {
					// A destination collision names one checkout, not a failed
					// root or journal. Leave both paths untouched.
					if cleanupErr == nil {
						cleanupErr = errConflict
					}
					continue
				} else if !errors.Is(err, os.ErrNotExist) {
					return removed, withCleanupErr(err)
				}
				if err := ctx.Err(); err != nil {
					if !retrying {
						scan.pending = entry
					}
					return removed, withCleanupErr(err)
				}
				if err := rename(name, retired); err != nil {
					if stop := ctx.Err(); stop != nil {
						if !retrying {
							scan.pending = entry
						}
						return removed, withCleanupErr(errors.Join(stop, err))
					}
					if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						return removed, withCleanupErr(err)
					}
					current, sourceErr := root.Lstat(name)
					_, retiredErr := root.Lstat(retired)
					if sourceErr != nil || !current.IsDir() || !os.SameFile(before, current) || !errors.Is(retiredErr, os.ErrNotExist) {
						return removed, withCleanupErr(errors.Join(errVerification, err))
					}
					// The failed rename left both names unchanged. Keep the
					// failure visible, but don't starve independent checkouts.
					if cleanupErr == nil {
						cleanupErr = err
					}
					continue
				}
			}
			after, err := root.Lstat(retired)
			if errors.Is(err, os.ErrNotExist) {
				continue // another authorized sweep finished removal
			}
			if err != nil || !os.SameFile(before, after) {
				return removed, withCleanupErr(errors.Join(errVerification, err))
			}
			if err := remove(ctx, root, retired, after); err != nil {
				if stopErr := ctx.Err(); stopErr != nil {
					// Retry the exact retired name once with fresh journal
					// authorization, without rewinding either scan. Use the
					// post-rename entry even if this pass began in ordinary
					// workspaces. A second timeout yields to other entries.
					if !resuming || !retrying {
						c.scans[0].pending = fs.FileInfoToDirEntry(after)
						if !resuming {
							// The retired stream was exhausted before the
							// ordinary rename. Don't reopen it this sweep
							// and rediscover a twice-interrupted candidate.
							c.scans[0].atEnd = true
						}
					}
					if !errors.Is(err, stopErr) {
						err = errors.Join(err, stopErr)
					}
					return removed, withCleanupErr(err)
				}
				if errors.Is(err, errVerification) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return removed, withCleanupErr(err)
				}
				if cleanupErr == nil {
					cleanupErr = err
				}
			} else {
				removed++
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return removed, withCleanupErr(err)
	}
	// A finished sweep gives both phases a fresh view next pass. Until then,
	// an exhausted retired stream stays closed even across ordinary batches.
	c.close()
	return removed, cleanupOnly()
}

func removeRetiredTree(ctx context.Context, parent *os.Root, path string, retained os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := parent.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(retained, opened) {
		return errors.Join(errVerification, err)
	}
	if err := removeRetiredChildren(ctx, root, "."); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	latest, err := parent.Lstat(path)
	if err != nil || !os.SameFile(retained, latest) {
		return errors.Join(errVerification, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return parent.Remove(path)
}

// Reopen a bounded page after removing its entries; close each stream before
// descending. All paths stay relative to the pinned retired checkout so the
// number of open descriptors does not grow with its directory depth.
func removeRetiredChildren(ctx context.Context, root *os.Root, path string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir, err := root.Open(path)
		if err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(128)
		closeErr := dir.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			child := filepath.Join(path, entry.Name())
			info, err := root.Lstat(child)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if info.IsDir() {
				if err := removeRetiredChildren(ctx, root, child); err != nil {
					return err
				}
			}
			// Unlink a symlink entry itself, never its target.
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := root.Remove(child); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
	}
}

// StartPruning owns one maintenance loop independent of review result polling.
func (m *Manager) StartPruning(ctx context.Context, disposable func(context.Context, string) (bool, error), report func(error)) (<-chan error, error) {
	return m.StartPruningWithMaintenance(ctx, disposable, report, nil)
}

// StartPruningWithMaintenance optionally runs a cooperating local maintenance
// callback after a prune without custody errors. It shares the same pass deadline, worker
// exclusion, cadence and shutdown context; it creates no second scheduler.
// The callback owns its separate eligibility/custody rules and must obey ctx.
// A nil callback disables only the optional callback. Built-in scratch cleanup
// still runs after a successful checkout pass under the same deadline.
func (m *Manager) StartPruningWithMaintenance(ctx context.Context, disposable func(context.Context, string) (bool, error), report func(error), maintenance func(context.Context) error) (<-chan error, error) {
	if m == nil || ctx == nil || disposable == nil || !m.pruning.CompareAndSwap(false, true) {
		return nil, errConfiguration
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		var cursor pruneCursor
		completed := false
		defer func() {
			cursor.close()
			m.pruning.Store(false)
			if completed {
				done <- nil
			}
		}()
		for ctx.Err() == nil {
			pass, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, checkoutErr := m.pruneWithCursor(pass, &cursor, disposable)
			err := completePruneMaintenance(pass, checkoutErr, maintenance, m.pruneRetainedFetchScratch)
			cancel()
			if err != nil && ctx.Err() == nil && report != nil {
				report(err)
			}
			timer := time.NewTimer(time.Minute)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		completed = true
	}()
	return done, nil
}

func completePruneMaintenance(ctx context.Context, checkoutErr error, maintenance, scratch func(context.Context) error) error {
	_, cleanupOnly := checkoutErr.(checkoutCleanupError)
	if checkoutErr != nil && !cleanupOnly {
		return checkoutErr
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(checkoutErr, err)
	}
	var maintenanceErr error
	if maintenance != nil {
		maintenanceErr = maintenance(ctx)
	}
	scratchErr := ctx.Err()
	if scratchErr == nil {
		scratchErr = scratch(ctx)
	}
	return errors.Join(checkoutErr, maintenanceErr, scratchErr)
}
