package backup

import (
	"context"
	"github.com/benhook1013/FireController/internal/core"
	"io/fs"
	"math"
	"path/filepath"
)

// Count only this instance's registered copies. Stat sizes select a capacity
// boundary; they never substitute for verified ownership and usable keepers.
func (m *Manager) retentionCount(ctx context.Context) (int, bool, error) {
	keep, oversized, _, err := m.retentionCapacity(ctx)
	return keep, oversized, err
}

func (m *Manager) retentionCapacity(ctx context.Context) (int, bool, bool, error) {
	budget := m.config.MaxBytes
	if budget == 0 {
		budget = DefaultMaxBytes
	}
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' ORDER BY sequence DESC LIMIT ?`, m.config.Destination, m.store.InstanceID(), m.config.Keep)
	if err != nil {
		return 0, false, false, unavailable()
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			rows.Close()
			return 0, false, false, invalid()
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, false, false, unavailable()
	}
	var used int64
	keep := 0
	for _, id := range ids {
		if !backupID.MatchString(id) {
			return 0, false, false, invalid()
		}
		size, err := bundleDiskBytes(ctx, filepath.Join(m.config.Destination, id))
		if err != nil {
			return 0, false, false, err
		}
		if size > budget-used {
			if keep == 0 {
				return 1, true, true, nil
			} // Never delete the latest usable copy.
			break
		}
		used += size
		keep++
	}
	return keep, false, used == budget, nil
}

func bundleDiskBytes(ctx context.Context, path string) (int64, error) {
	var total int64
	count := 0
	err := filepath.WalkDir(path, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return unavailable()
		}
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return invalid()
		}
		count++
		if count > maxArtifacts+10 {
			return invalid()
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > math.MaxInt64-total {
			return invalid()
		}
		total += info.Size()
		return nil
	})
	return total, err
}

// Refuse more staging when unresolved deletion custody already prevents retention
// and the retained-byte safety budget is exhausted. Never clear or retry a
// possibly partial deletion here; existing copies and their ledger remain intact.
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
	keep, oversized, exhausted, err := m.retentionCapacity(ctx)
	if err != nil {
		return err
	}
	var excess int
	if err := m.store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' ORDER BY sequence DESC LIMIT 1 OFFSET ?)`, m.config.Destination, m.store.InstanceID(), keep).Scan(&excess); err != nil {
		return unavailable()
	}
	if oversized || exhausted || excess != 0 {
		return core.Fail("backup_retention_failed", "Snapshot deferred: unresolved retention custody and exhausted backup budget; existing backups are preserved.", 503)
	}
	return nil
}
