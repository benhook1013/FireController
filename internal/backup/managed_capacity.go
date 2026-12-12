package backup

import (
	"context"
	"encoding/json"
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
	held, err := m.setAsideBytes(ctx, budget)
	if err != nil {
		return 0, false, err
	}
	budget -= held
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id,destination,source_instance_id,manifest_sha256,state FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained'`+eligibleManagedKeeperSQL+` ORDER BY sequence DESC LIMIT ?`, m.config.Destination, m.store.InstanceID(), m.config.Keep)
	if err != nil {
		return 0, false, unavailable()
	}
	var copies []ownedBundle
	for rows.Next() {
		var b ownedBundle
		if rows.Scan(&b.id, &b.destination, &b.instance, &b.hash, &b.state) != nil {
			rows.Close()
			return 0, false, invalid()
		}
		copies = append(copies, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, false, unavailable()
	}
	var used int64
	keep := 0
	for _, b := range copies {
		if !backupID.MatchString(b.id) {
			return 0, false, invalid()
		}
		path := filepath.Join(m.config.Destination, b.id)
		// Only confirmed absence can leave the protected set here.
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			if ctx.Err() != nil {
				return 0, false, unavailable()
			}
			return 0, false, &unusableManagedKeeper{bundle: b, reason: "missing"}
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

// capacityDestinationKeys takes a fresh physical view for accounting only.
// A receipt keeps its original path and deletion never follows an alias.
func (m *Manager) capacityDestinationKeys(ctx context.Context) (string, error) {
	root := m.config.Destination
	keys := []string{root}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) && ctx.Err() == nil {
		// Nothing else can name the current, not-yet-created directory.
		encoded, _ := json.Marshal(keys)
		return string(encoded), nil
	}
	if err != nil || !info.IsDir() || ctx.Err() != nil {
		return "", unavailable()
	}
	rows, err := m.store.DB().QueryContext(ctx, `SELECT DISTINCT destination
        FROM managed_backup_bundles WHERE source_instance_id=? AND state='retained' AND destination<>?`,
		m.store.InstanceID(), root)
	if err != nil {
		return "", unavailable()
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if rows.Scan(&path) != nil || ctx.Err() != nil {
			return "", unavailable()
		}
		other, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", unavailable()
		}
		if os.SameFile(info, other) {
			keys = append(keys, path)
		}
	}
	after, err := os.Lstat(root)
	if rows.Err() != nil || err != nil || !os.SameFile(info, after) || ctx.Err() != nil {
		return "", unavailable()
	}
	encoded, _ := json.Marshal(keys)
	return string(encoded), nil
}

// sameCapacityDestination verifies directory identity for read-only alias use.
func (m *Manager) sameCapacityDestination(ctx context.Context, path string, root os.FileInfo) bool {
	stat := os.Stat
	if path == m.config.Destination {
		stat = os.Lstat
	}
	current, err := stat(path)
	return err == nil && current.IsDir() && os.SameFile(root, current) && ctx.Err() == nil
}

// A bounded byte total charges set-aside copies without trusting their
// contents. An unreadable directory is not attributed zero bytes.
func (m *Manager) setAsideBytes(ctx context.Context, budget int64) (int64, error) {
	destinations, err := m.capacityDestinationKeys(ctx)
	if err != nil {
		return 0, err
	}
	// Bundle IDs are globally unique in the ledger. A physical directory's
	// child with this ID can appear under multiple parent spellings, but its
	// exact receipt contributes only one row to this query.
	rows, err := m.store.DB().QueryContext(ctx, `SELECT u.bundle_id,u.destination
	FROM managed_backup_unusable u JOIN managed_backup_bundles b ON b.id=u.bundle_id
	 AND b.destination=u.destination AND b.source_instance_id=u.source_instance_id
	 AND b.manifest_sha256=u.manifest_sha256 AND b.state='retained'
	WHERE u.destination IN (SELECT value FROM json_each(?)) AND u.source_instance_id=?`, destinations, m.store.InstanceID())
	if err != nil {
		return 0, unavailable()
	}
	defer rows.Close()
	remaining := budget
	var root os.FileInfo
	for rows.Next() {
		var id, destination string
		if rows.Scan(&id, &destination) != nil || !backupID.MatchString(id) {
			return 0, invalid()
		}
		if root == nil {
			root, err = os.Lstat(m.config.Destination)
			if err != nil || !root.IsDir() {
				return 0, unavailable()
			}
		}
		if !m.sameCapacityDestination(ctx, destination, root) {
			return 0, unavailable()
		}
		path := filepath.Join(destination, id)
		_, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if !m.sameCapacityDestination(ctx, destination, root) {
				return 0, unavailable()
			}
			continue
		}
		if err != nil {
			return 0, unavailable()
		}
		size, err := bundleDiskBytes(ctx, path)
		if err != nil {
			return 0, err
		}
		if !m.sameCapacityDestination(ctx, destination, root) || !m.sameCapacityDestination(ctx, m.config.Destination, root) {
			return 0, unavailable()
		}
		if size >= remaining {
			return budget, nil
		}
		remaining -= size
	}
	if rows.Err() != nil || ctx.Err() != nil || root != nil && !m.sameCapacityDestination(ctx, m.config.Destination, root) {
		return 0, unavailable()
	}
	return budget - remaining, nil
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
	destinations, err := m.capacityDestinationKeys(ctx)
	if err != nil {
		return false, err
	}
	return m.retainedByteBudgetForDestinations(ctx, destinations)
}

func (m *Manager) retainedByteBudgetForDestinations(ctx context.Context, destinations string) (bool, error) {
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM managed_backup_bundles WHERE destination IN (SELECT value FROM json_each(?)) AND source_instance_id=? AND state='retained' ORDER BY sequence DESC`, destinations, m.store.InstanceID())
	if err != nil {
		return false, unavailable()
	}
	defer rows.Close()
	remaining := m.retainedByteBudget()
	var absent []string
	var rootBefore os.FileInfo
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil || !backupID.MatchString(id) {
			return false, invalid()
		}
		if rootBefore == nil {
			info, err := os.Lstat(m.config.Destination)
			if err != nil || !info.IsDir() {
				return false, unavailable()
			}
			rootBefore = info
		}
		path := filepath.Join(m.config.Destination, id)
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			if ctx.Err() != nil {
				return false, unavailable()
			}
			absent = append(absent, id)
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
	if err := rows.Close(); err != nil {
		return false, unavailable()
	}
	if len(absent) > 0 {
		witness, err := m.managedDestinationWitness(ctx, absent[0], destinations)
		if err != nil || !os.SameFile(rootBefore, witness) {
			return false, unavailable()
		}
		// Sibling verification can outlast a copy being returned. An
		// unknown or changed path must not be counted as zero.
		for _, id := range absent {
			_, err := os.Lstat(filepath.Join(m.config.Destination, id))
			if !errors.Is(err, os.ErrNotExist) || ctx.Err() != nil {
				return false, unavailable()
			}
		}
	}
	if rootBefore != nil {
		after, err := os.Lstat(m.config.Destination)
		if err != nil || !os.SameFile(rootBefore, after) {
			return false, unavailable()
		}
	}
	return false, nil
}

func (m *Manager) firstMissingRetainedRoot(ctx context.Context, destinations string) (string, error) {
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM managed_backup_bundles
		WHERE destination IN (SELECT value FROM json_each(?)) AND source_instance_id=? AND state='retained'
		ORDER BY sequence DESC`, destinations, m.store.InstanceID())
	if err != nil {
		return "", unavailable()
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil || !backupID.MatchString(id) || ctx.Err() != nil {
			return "", unavailable()
		}
		info, err := os.Lstat(filepath.Join(m.config.Destination, id))
		if errors.Is(err, os.ErrNotExist) {
			return id, nil
		}
		if err != nil || !info.IsDir() {
			return "", unavailable()
		}
	}
	if rows.Err() != nil || ctx.Err() != nil {
		return "", unavailable()
	}
	return "", nil
}

// Unresolved deletion custody belongs to the selected destination, not the
// latest singleton maintenance status. Available bytes cannot release it.
func (m *Manager) admitSnapshotGrowth(ctx context.Context, requireRetainedBudget bool) (witness os.FileInfo, result error) {
	diagnostics := beginCreateDiagnostics(ctx, "growth_admission")
	defer func() { diagnostics.finish(result) }()
	held, err := m.compareDeletionCustody(ctx, true)
	if err != nil {
		return nil, err
	}
	if held {
		return nil, core.Fail("backup_retention_failed", "Snapshot deferred: unresolved retention custody remains held; existing backups are preserved.", 503)
	}
	// The reservation budget cannot be bypassed by a clean pass that
	// follows an earlier exclusion; the excluded copies are still retained.
	// An inconclusive resumed pass also needs a fresh check here, even
	// if no keeper was set aside or a missing copy has since returned.
	destinations, err := m.capacityDestinationKeys(ctx)
	if err != nil {
		return nil, err
	}
	var setAside bool
	err = m.store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1
	FROM managed_backup_unusable u JOIN managed_backup_bundles b ON b.id=u.bundle_id
	 AND b.destination=u.destination AND b.source_instance_id=u.source_instance_id
	 AND b.manifest_sha256=u.manifest_sha256 AND b.state='retained'
	WHERE u.destination IN (SELECT value FROM json_each(?)) AND u.source_instance_id=?)`, destinations, m.store.InstanceID()).Scan(&setAside)
	if err != nil {
		return nil, unavailable()
	}
	if !setAside && !requireRetainedBudget {
		// Check receipt paths, not the byte threshold: ordinary retention
		// can still replace a verified oversized keeper.
		missing, err := m.firstMissingRetainedRoot(ctx, destinations)
		if err != nil || missing == "" {
			return nil, err
		}
		return m.managedDestinationWitness(ctx, missing, destinations)
	}
	reached, err := m.retainedByteBudgetForDestinations(ctx, destinations)
	if err != nil {
		return nil, err
	}
	if reached {
		return nil, core.Fail("backup_retention_failed", "Snapshot deferred: the retained backup byte budget is exhausted; existing backups are preserved.", 503)
	}
	return nil, nil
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
