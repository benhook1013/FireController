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

// Prune removes only journal-authorized terminal attempt trees, in bounded
// batches. Renaming before deletion makes interrupted cleanup resumable without
// a second persistence model. os.Root confines even nested symlinks to this root.
// Shared Git caches and durable provider captures are outside this directory.
func (m *Manager) Prune(ctx context.Context, disposable func(context.Context, string) (bool, error)) (int, error) {
	if ctx == nil || disposable == nil || m == nil || m.layout() != nil {
		return 0, errConfiguration
	}
	root, err := os.OpenRoot(filepath.Join(m.root, "workspaces"))
	if err != nil {
		return 0, err
	}
	defer root.Close()
	removed := 0
	// Resume a partially removed tree before admitting more cleanup work.
	for _, resuming := range []bool{true, false} {
		dir, err := root.Open(".")
		if err != nil {
			return 0, err
		}
		defer dir.Close()
		for {
			if ctx.Err() != nil {
				return removed, ctx.Err()
			}
			entries, readErr := dir.ReadDir(64)
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, ".retired-") != resuming {
					continue
				}
				id := strings.TrimPrefix(name, ".retired-")
				if !strings.HasPrefix(id, "review_attempt_") || !lowerHex(strings.TrimPrefix(id, "review_attempt_"), 32) || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
					continue
				}
				allowed, err := disposable(ctx, id)
				if err != nil {
					return removed, err
				}
				if !allowed {
					continue
				}
				before, err := root.Lstat(name)
				if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
					return removed, errVerification
				}
				retired := ".retired-" + id
				if name != retired {
					if _, err := root.Lstat(retired); !errors.Is(err, os.ErrNotExist) {
						return removed, errConflict
					}
					if err := root.Rename(name, retired); err != nil {
						return removed, err
					}
				}
				after, err := root.Lstat(retired)
				if err != nil || !os.SameFile(before, after) {
					return removed, errVerification
				}
				if err := removeRetiredTree(ctx, root, retired, after); err != nil {
					return removed, err
				}
				removed++
				if removed == 16 {
					return removed, nil
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return removed, readErr
			}
		}
	}
	return removed, nil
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
		return errVerification
	}
	if err := removeRetiredChildren(ctx, root, "."); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	latest, err := parent.Lstat(path)
	if err != nil || !os.SameFile(retained, latest) {
		return errVerification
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
// callback after a successful prune. It shares the same pass deadline, worker
// exclusion, cadence and shutdown context; it creates no second scheduler.
// The callback owns its separate eligibility/custody rules and must obey ctx.
// A nil callback preserves the ordinary checkout-only behavior.
func (m *Manager) StartPruningWithMaintenance(ctx context.Context, disposable func(context.Context, string) (bool, error), report func(error), maintenance func(context.Context) error) (<-chan error, error) {
	if m == nil || ctx == nil || disposable == nil || !m.pruning.CompareAndSwap(false, true) {
		return nil, errConfiguration
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		defer m.pruning.Store(false)
		var cachesChecked time.Time
		for ctx.Err() == nil {
			pass, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, err := m.Prune(pass, disposable)
			if err == nil && pass.Err() == nil && maintenance != nil {
				err = maintenance(pass)
			}
			cancel()
			// Cache repacks get their own budget and run at most hourly.
			if now := time.Now(); err == nil && ctx.Err() == nil && now.Sub(cachesChecked) >= cacheIdle {
				cachesChecked = now
				span, cancelSpan := context.WithTimeout(ctx, cacheMaintenanceSpan)
				_, err = m.MaintainCaches(span, now)
				cancelSpan()
			}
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
		done <- nil
	}()
	return done, nil
}
