package backup

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"

	"github.com/benhook1013/FireController/internal/core"
)

// Count only this instance's registered copies. Stat sizes select a capacity
// boundary; they never substitute for verified ownership and usable keepers.
func (m *Manager) retentionCount(ctx context.Context) (int, bool, error) {
	budget := m.retainedByteBudget()
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' ORDER BY sequence DESC LIMIT ?`, m.config.Destination, m.store.InstanceID(), m.config.Keep)
	if err != nil {
		return 0, false, unavailable()
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			rows.Close()
			return 0, false, invalid()
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, false, unavailable()
	}
	var used int64
	keep := 0
	for _, id := range ids {
		if !backupID.MatchString(id) {
			return 0, false, invalid()
		}
		path := filepath.Join(m.config.Destination, id)
		// A missing sole registered copy cannot be pruned. Permit creation
		// of its replacement without removing the old ledger custody or
		// translating other read failures into absence.
		if len(ids) == 1 {
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				var others bool
				if err := m.store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' AND id<>?)`, m.config.Destination, m.store.InstanceID(), id).Scan(&others); err != nil {
					return 0, false, unavailable()
				}
				if !others {
					return 1, false, nil
				}
			}
		}
		size, err := bundleDiskBytes(ctx, path)
		if err != nil {
			return 0, false, err
		}
		if size > budget-used {
			if keep == 0 {
				return 1, true, nil
			} // Never delete the latest usable copy.
			break
		}
		used += size
		keep++
	}
	return keep, false, nil
}

func (m *Manager) retainedByteBudget() int64 {
	if m.config.MaxBytes == 0 {
		return DefaultMaxBytes
	}
	return m.config.MaxBytes
}

func bundleDiskBytes(ctx context.Context, path string) (int64, error) {
	return boundedBundleDiskBytes(ctx, path, maxArtifacts+10)
}

func boundedBundleDiskBytes(ctx context.Context, path string, limit int) (int64, error) {
	if ctx.Err() != nil {
		return 0, unavailable()
	}
	var total int64
	count := 1 // Count the root, as well as the bounded descendants.
	pending := []string{path}
	for len(pending) > 0 {
		if ctx.Err() != nil {
			return 0, unavailable()
		}
		last := len(pending) - 1
		dir := pending[last]
		pending = pending[:last]
		before, err := os.Lstat(dir)
		if err != nil || !before.IsDir() {
			return 0, invalid()
		}
		handle, err := os.Open(dir)
		if err != nil {
			return 0, invalid()
		}
		err = func() error {
			defer handle.Close()
			opened, err := handle.Stat()
			if err != nil || !os.SameFile(before, opened) {
				return invalid()
			}
			// Limit both allocations and the time between cancellation
			// checks; ReadDir(-1) and WalkDir sort the whole directory.
			for {
				if ctx.Err() != nil {
					return unavailable()
				}
				entries, readErr := handle.ReadDir(128)
				if ctx.Err() != nil {
					return unavailable()
				}
				for _, entry := range entries {
					if ctx.Err() != nil {
						return unavailable()
					}
					count++
					if count > limit || entry.Type()&fs.ModeSymlink != 0 {
						return invalid()
					}
					if entry.IsDir() {
						pending = append(pending, filepath.Join(dir, entry.Name()))
						continue
					}
					info, err := entry.Info()
					if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > math.MaxInt64-total {
						return invalid()
					}
					total += info.Size()
				}
				if errors.Is(readErr, io.EOF) {
					return nil
				}
				if readErr != nil {
					return invalid()
				}
			}
		}()
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

// Count all retained copies (not just the newest Keep) until their cumulative
// bytes meet the budget. Count overflow alone does not exhaust the byte budget.
func (m *Manager) retainedByteBudgetReached(ctx context.Context) (bool, error) {
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' ORDER BY sequence DESC`, m.config.Destination, m.store.InstanceID())
	if err != nil {
		return false, unavailable()
	}
	defer rows.Close()
	remaining := m.retainedByteBudget()
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil || !backupID.MatchString(id) {
			return false, invalid()
		}
		size, err := bundleDiskBytes(ctx, filepath.Join(m.config.Destination, id))
		if err != nil {
			return false, err
		}
		if size >= remaining {
			return true, nil
		}
		remaining -= size
	}
	if rows.Err() != nil {
		return false, unavailable()
	}
	return false, nil
}

// This is a supplemental byte-budget check, not permission to grow while
// prior maintenance is unsettled. attempt must settle prior maintenance
// before reaching this check; the byte budget does not release deletion
// custody or permit a possibly partial unlink to be retried.
func (m *Manager) admitSnapshotGrowth(ctx context.Context) (result error) {
	diagnostics := beginCreateDiagnostics(ctx, "growth_admission")
	defer func() { diagnostics.finish(result) }()
	var held int
	if err := m.store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state IN ('deleting','cleanup_failed'))`, m.config.Destination, m.store.InstanceID()).Scan(&held); err != nil {
		return unavailable()
	}
	if held == 0 {
		return nil
	}
	exhausted, err := m.retainedByteBudgetReached(ctx)
	if err != nil {
		return err
	}
	if exhausted {
		return core.Fail("backup_retention_failed", "Snapshot deferred: unresolved retention custody remains held; existing backups are preserved.", 503)
	}
	return nil
}
