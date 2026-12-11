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
		// A confirmed absence uses no byte budget. Keep its ledger position
		// intact: retention still verifies every keeper and candidate before
		// any unlink, so a missing copy is never proof of a usable backup.
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			if ctx.Err() != nil {
				return 0, false, unavailable()
			}
			keep++
			continue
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
		return 0, errors.Join(unavailable(), ctx.Err())
	}
	var total int64
	count := 1 // Count the root, as well as the bounded descendants.
	pending := []string{path}
	for len(pending) > 0 {
		if ctx.Err() != nil {
			return 0, errors.Join(unavailable(), ctx.Err())
		}
		last := len(pending) - 1
		dir := pending[last]
		pending = pending[:last]
		before, err := os.Lstat(dir)
		if err != nil {
			return 0, capacityReadError(err)
		}
		if !before.IsDir() {
			return 0, invalid()
		}
		handle, err := os.Open(dir)
		if err != nil {
			return 0, capacityReadError(err)
		}
		err = func() error {
			defer handle.Close()
			opened, err := handle.Stat()
			if err != nil {
				return capacityReadError(err)
			}
			if !os.SameFile(before, opened) {
				return invalid()
			}
			// Limit both allocations and the time between cancellation
			// checks; ReadDir(-1) and WalkDir sort the whole directory.
			for {
				if ctx.Err() != nil {
					return errors.Join(unavailable(), ctx.Err())
				}
				entries, readErr := handle.ReadDir(128)
				if ctx.Err() != nil {
					return errors.Join(unavailable(), ctx.Err())
				}
				for _, entry := range entries {
					if ctx.Err() != nil {
						return errors.Join(unavailable(), ctx.Err())
					}
					count++
					if count > limit {
						return invalid()
					}
					if entry.IsDir() {
						pending = append(pending, filepath.Join(dir, entry.Name()))
						continue
					}
					info, err := entry.Info()
					if err != nil {
						return capacityReadError(err)
					}
					// FileInfo for a DirEntry describes the link itself, never its
					// target. Charge the link's bytes for planning, but leave shape
					// and identity rejection to the independent deletion checks.
					measurable := info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0
					if !measurable || info.Size() < 0 || info.Size() > math.MaxInt64-total {
						return invalid()
					}
					total += info.Size()
				}
				if errors.Is(readErr, io.EOF) {
					return nil
				}
				if readErr != nil {
					return capacityReadError(readErr)
				}
			}
		}()
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

// Absence within the owned bundle violates the admitted shape. Failure to
// inspect a present path is an operational outage, not evidence of corruption.
func capacityReadError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return invalid()
	}
	return unavailable()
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
		path := filepath.Join(m.config.Destination, id)
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			if ctx.Err() != nil {
				return false, unavailable()
			}
			continue
		}
		size, err := bundleDiskBytes(ctx, path)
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

// Unresolved deletion custody belongs to the selected destination, not the
// latest singleton maintenance status. Available bytes cannot release it.
func (m *Manager) admitSnapshotGrowth(ctx context.Context) (result error) {
	diagnostics := beginCreateDiagnostics(ctx, "growth_admission")
	defer func() { diagnostics.finish(result) }()
	held, err := m.compareDeletionCustody(ctx, true)
	if err != nil {
		return err
	}
	if !held {
		return nil
	}
	return core.Fail("backup_retention_failed", "Snapshot deferred: unresolved retention custody remains held; existing backups are preserved.", 503)
}

// deletionCustodyHeld reports unsettled deletion custody for this destination,
// including rows recorded under another spelling of the same directory: the
// daemon accepts aliases in higher path components and stores the configured
// spelling, so a reconfigured alias must not reopen a held destination. A
// stored destination that is gone or is a different directory stays
// independent; one that cannot be checked counts as held.
func (m *Manager) deletionCustodyHeld(ctx context.Context) (bool, error) {
	return m.compareDeletionCustody(ctx, false)
}

func (m *Manager) compareDeletionCustody(ctx context.Context, prepareMissing bool) (bool, error) {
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
	if len(stored) == 0 {
		return false, nil
	}
	for _, destination := range stored {
		if destination == m.config.Destination {
			return true, nil
		}
	}
	current, err := os.Stat(m.config.Destination)
	if errors.Is(err, os.ErrNotExist) && prepareMissing {
		// Normal creation supports an absent destination. Before comparing
		// it with older held directories, establish only the private leaf;
		// no snapshot or custody changes have been admitted yet.
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err = validateBundleDestination(m.config.Destination); err != nil {
			return false, err
		}
		if err = privateDirectory(m.config.Destination, true); err != nil {
			return false, err
		}
		current, err = os.Stat(m.config.Destination)
	}
	if err != nil {
		return true, nil
	}
	for _, destination := range stored {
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
