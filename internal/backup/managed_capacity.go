package backup

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// Count only this instance's registered copies. Stat sizes select a capacity
// boundary; they never substitute for verified ownership and usable keepers.
func (m *Manager) retentionCount(ctx context.Context) (int, bool, error) {
	held, err := m.unusableBytes(ctx)
	if err != nil {
		return 0, false, err
	}
	budget := max(m.retainedByteBudget()-held, 0)
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' AND NOT EXISTS(SELECT 1 FROM managed_backup_unusable u WHERE u.bundle_id=managed_backup_bundles.id AND u.destination=managed_backup_bundles.destination AND u.source_instance_id=managed_backup_bundles.source_instance_id AND u.manifest_sha256=managed_backup_bundles.manifest_sha256) ORDER BY sequence DESC LIMIT ?`, m.config.Destination, m.store.InstanceID(), m.config.Keep)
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
		size, err := bundleDiskBytes(ctx, path)
		if err != nil {
			if _, statErr := os.Lstat(path); ctx.Err() == nil && errors.Is(statErr, os.ErrNotExist) {
				return 0, false, &managedKeeperUnusable{id: id, reason: "missing"}
			}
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
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' AND NOT EXISTS(SELECT 1 FROM managed_backup_unusable u WHERE u.bundle_id=managed_backup_bundles.id AND u.destination=managed_backup_bundles.destination AND u.source_instance_id=managed_backup_bundles.source_instance_id AND u.manifest_sha256=managed_backup_bundles.manifest_sha256) ORDER BY sequence DESC`, m.config.Destination, m.store.InstanceID())
	if err != nil {
		return false, unavailable()
	}
	defer rows.Close()
	held, err := m.unusableBytes(ctx)
	if err != nil {
		return false, err
	}
	remaining := m.retainedByteBudget() - held
	if remaining <= 0 {
		return true, nil
	}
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

// Refuse more staging when unresolved deletion custody already prevents retention
// and the retained-byte safety budget is exhausted. Never clear or retry a
// possibly partial deletion here; existing copies and their ledger remain intact.
func (m *Manager) admitSnapshotGrowth(ctx context.Context) (result error) {
	diagnostics := beginCreateDiagnostics(ctx, "growth_admission")
	defer func() { diagnostics.finish(result) }()
	held, err := m.deletionCustodyHeld(ctx)
	if err != nil {
		return err
	}
	if !held {
		return nil
	}
	exhausted, err := m.retainedByteBudgetReached(ctx)
	if err != nil {
		return err
	}
	if exhausted {
		return core.Fail("backup_retention_failed", "Snapshot deferred: unresolved retention custody and exhausted backup budget; existing backups are preserved.", 503)
	}
	return nil
}

// deletionCustodyHeld reports unsettled deletion custody for this destination,
// including rows recorded under another spelling of the same directory: the
// daemon accepts aliases in higher path components and stores the configured
// spelling, so a reconfigured alias must not reopen a held destination. A
// stored destination that is gone or is a different directory stays
// independent, as does a selected destination not created yet; one that
// cannot be checked counts as held.
func (m *Manager) deletionCustodyHeld(ctx context.Context) (bool, error) {
	rows, err := m.store.DB().QueryContext(ctx, `SELECT DISTINCT destination FROM managed_backup_bundles WHERE source_instance_id=? AND state IN ('deleting','cleanup_failed')`, m.store.InstanceID())
	if err != nil {
		return false, unavailable()
	}
	defer rows.Close()
	var stored []string
	for rows.Next() {
		var destination string
		if err = rows.Scan(&destination); err != nil {
			return false, unavailable()
		}
		stored = append(stored, destination)
	}
	if rows.Err() != nil {
		return false, unavailable()
	}
	// An exact stored spelling holds whatever its disk state, so check every
	// spelling before a missing selected destination can end the scan.
	for _, destination := range stored {
		if destination == m.config.Destination {
			return true, nil
		}
	}
	var current os.FileInfo
	for _, destination := range stored {
		if current == nil {
			current, err = os.Stat(m.config.Destination)
			if errors.Is(err, os.ErrNotExist) {
				// A destination not created yet is not an existing held directory.
				return false, nil
			}
			if err != nil {
				return true, nil
			}
		}
		other, err := os.Stat(destination)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || os.SameFile(current, other) {
			return true, nil
		}
	}
	return false, nil
}
