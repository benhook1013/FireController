package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func manifestHash(m Manifest) (string, error) {
	body, err := canonicalManifest(m)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(body)
	return hex.EncodeToString(hash[:]), nil
}

type ownedBundle struct{ id, destination, instance, hash, state string }

// These private signals distinguish interrupted read-only verification and a
// positively untouched removal from opaque failures. They retain safe errors.
var errManagedVerificationInterrupted = unavailable()
var errManagedRemovalNotStarted = unavailable()

// Only read-only deadline exhaustion or a boundary after settled deletions may
// defer maintenance. Corruption, shutdown cancellation and partial unlink stay errors.
var errManagedRetentionDeferred = errors.New("managed retention deferred")

// The newest registered copy is preserved even when it alone exceeds the
// budget. This result is emitted only once all eligible pruning has settled.
var errManagedRetentionSafetyFloor = errors.New("managed retention safety copy exceeds byte budget")

// errManagedRetentionKeeperDropped reports a completed pass that dropped a
// protected copy proven missing or corrupt. Retention and growth continue; the
// one failed retention status is the operator alert, cleared by the next pass.
var errManagedRetentionKeeperDropped = errors.New("managed retention dropped an unusable keeper")

// managedKeeperUnusable is a protected copy proven missing or corrupt.
type managedKeeperUnusable struct{ id, reason string }

func (e *managedKeeperUnusable) Error() string { return "managed keeper " + e.reason }

// classifyKeeperFailure separates proof of a bad protected copy from a check
// that could not finish. Only a missing root or a definite validation failure
// is proof; cancellation, deadlines and other errors remain unknown.
func classifyKeeperFailure(ctx context.Context, path, id string, err error) error {
	if ctx.Err() != nil || errors.Is(err, errManagedVerificationInterrupted) && !isBackupInvalid(err) {
		return err
	}
	if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
		return &managedKeeperUnusable{id: id, reason: "missing"}
	}
	if isBackupInvalid(err) {
		return &managedKeeperUnusable{id: id, reason: "corrupt"}
	}
	return err
}

func isBackupInvalid(err error) bool {
	var e *core.Error
	return errors.As(err, &e) && e.Code == "backup_invalid"
}

// retain runs retention passes, dropping each protected copy a pass proves
// missing or corrupt so fresh copies can take its place. Bad copies' bytes
// are never deleted here and still count against the byte budget.
func (m *Manager) retain(ctx context.Context) error {
	dropped := false
	for i := 0; i < 8; i++ {
		err := m.retainPass(ctx)
		var bad *managedKeeperUnusable
		if !errors.As(err, &bad) {
			if err == nil && dropped {
				return errManagedRetentionKeeperDropped
			}
			return err
		}
		if err := m.recordUnusableKeeper(ctx, bad); err != nil {
			return err
		}
		slog.WarnContext(context.WithoutCancel(ctx), "Managed backup keeper dropped", "bundle_id", bad.id, "reason", bad.reason)
		dropped = true
	}
	return unavailable()
}

func (m *Manager) recordUnusableKeeper(ctx context.Context, bad *managedKeeperUnusable) error {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), managedSettlementTimeout)
	defer cancel()
	return m.store.BackgroundWrite(settle, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO managed_backup_unusable(bundle_id,destination,source_instance_id,manifest_sha256,reason,recorded_at) SELECT id,destination,source_instance_id,manifest_sha256,?,? FROM managed_backup_bundles WHERE id=? AND destination=? AND source_instance_id=? AND state='retained'`, bad.reason, managedStamp(m.now()), bad.id, m.config.Destination, m.store.InstanceID())
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return invalid()
		}
		return nil
	})
}

// unusableBytes is the disk space still held by set-aside copies. A missing
// copy holds none; any other unmeasurable copy is an error, never zero, so
// growth cannot pass the budget on an undercount.
func (m *Manager) unusableBytes(ctx context.Context) (int64, error) {
	rows, err := m.store.DB().QueryContext(ctx, `SELECT u.bundle_id FROM managed_backup_unusable u JOIN managed_backup_bundles b ON b.id=u.bundle_id AND b.destination=u.destination AND b.source_instance_id=u.source_instance_id AND b.manifest_sha256=u.manifest_sha256 AND b.state='retained' WHERE u.destination=? AND u.source_instance_id=?`, m.config.Destination, m.store.InstanceID())
	if err != nil {
		return 0, unavailable()
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil || !backupID.MatchString(id) {
			rows.Close()
			return 0, invalid()
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, unavailable()
	}
	var total int64
	for _, id := range ids {
		path := filepath.Join(m.config.Destination, id)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) && ctx.Err() == nil {
			continue
		} else if err != nil {
			return 0, unavailable()
		}
		size, err := setAsideDiskBytes(ctx, path)
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

// setAsideDiskBytes measures a copy whose layout is no longer trusted: every
// regular file counts, symlinks are not followed, and any unreadable entry
// or an oversized tree is an error rather than zero.
func setAsideDiskBytes(ctx context.Context, path string) (int64, error) {
	var total int64
	entries := 0
	err := filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entries++; entries > maxArtifacts+10 {
			return errors.New("set-aside copy too large to measure")
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		return 0, unavailable()
	}
	return total, nil
}

func (m *Manager) retainPass(ctx context.Context) (result error) {
	started := time.Now()
	phase := "admission"
	keepers, candidates, deleted := 0, 0, 0
	defer func() {
		slog.InfoContext(context.WithoutCancel(ctx), "Managed backup retention phase outcome", "phase", phase, "duration_ms", time.Since(started).Milliseconds(), "keepers_verified", keepers, "candidates_verified", candidates, "bundles_deleted", deleted, "failed", result != nil && !errors.Is(result, errManagedRetentionSafetyFloor), "safety_floor_over_budget", errors.Is(result, errManagedRetentionSafetyFloor), "deferred", errors.Is(result, errManagedRetentionDeferred), "deadline_exceeded", errors.Is(ctx.Err(), context.DeadlineExceeded), "cancelled", errors.Is(ctx.Err(), context.Canceled))
	}()
	if checkContext(ctx) != nil {
		return unavailable()
	}
	// Failed/possibly partial cleanups are not an automatic deletion retry.
	held, err := m.deletionCustodyHeld(ctx)
	if err != nil {
		return err
	}
	if held {
		return invalid()
	}
	// Without an excess owned copy, retention has nothing to delete and makes
	// no claim about the present bytes of the protected bundles.
	phase = "capacity"
	keep, oversized, err := m.retentionCount(ctx)
	if err != nil {
		return err
	}
	var candidate int
	if err := m.store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' AND NOT EXISTS(SELECT 1 FROM managed_backup_unusable u WHERE u.bundle_id=managed_backup_bundles.id AND u.destination=managed_backup_bundles.destination AND u.source_instance_id=managed_backup_bundles.source_instance_id AND u.manifest_sha256=managed_backup_bundles.manifest_sha256) ORDER BY sequence DESC LIMIT 1 OFFSET ?)`, m.config.Destination, m.store.InstanceID(), keep).Scan(&candidate); err != nil {
		return unavailable()
	}
	if candidate == 0 {
		if oversized {
			return errManagedRetentionSafetyFloor
		}
		return nil
	}
	// Verify the retained safety floor once per maintenance pass, before any
	// older copy can be removed. Ledger ownership alone is not a usable backup.
	phase = "keepers"
	if err := m.verifyKeepersObserved(ctx, keep, func() { keepers++ }); err != nil {
		if errors.Is(err, errManagedVerificationInterrupted) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errManagedRetentionDeferred
		}
		return err
	}
	for {
		if checkContext(ctx) != nil {
			if deleted > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return errManagedRetentionDeferred
			}
			return unavailable()
		}
		var b ownedBundle
		err := m.store.DB().QueryRowContext(ctx, `SELECT id,destination,source_instance_id,manifest_sha256,state FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' AND NOT EXISTS(SELECT 1 FROM managed_backup_unusable u WHERE u.bundle_id=managed_backup_bundles.id AND u.destination=managed_backup_bundles.destination AND u.source_instance_id=managed_backup_bundles.source_instance_id AND u.manifest_sha256=managed_backup_bundles.manifest_sha256) ORDER BY sequence DESC LIMIT 1 OFFSET ?`, m.config.Destination, m.store.InstanceID(), keep).Scan(&b.id, &b.destination, &b.instance, &b.hash, &b.state)
		if errors.Is(err, sql.ErrNoRows) {
			if oversized {
				return errManagedRetentionSafetyFloor
			}
			return nil
		}
		if err != nil {
			return unavailable()
		}
		phase = "candidate_verification"
		manifest, before, err := m.verifyOwnedBundle(ctx, b)
		if err != nil {
			if errors.Is(err, errManagedVerificationInterrupted) {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return errManagedRetentionDeferred
				}
				return err
			}
			return m.cleanupFailed(ctx, b.id)
		}
		candidates++
		phase = "admit_deletion"
		path := filepath.Join(b.destination, b.id)
		err = m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, `UPDATE managed_backup_bundles SET state='deleting' WHERE id=? AND destination=? AND source_instance_id=? AND manifest_sha256=? AND state='retained'`, b.id, b.destination, b.instance, b.hash)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil || n != 1 {
				return invalid()
			}
			return nil
		})
		if err != nil {
			return err
		}
		current, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, current) {
			return m.cleanupFailed(ctx, b.id)
		}
		if checkContext(ctx) != nil {
			return m.retainUntouched(b)
		}
		phase = "unlink"
		if err = m.remove(ctx, path, manifest); err != nil {
			if errors.Is(err, errManagedRemovalNotStarted) {
				return m.retainUntouched(b)
			}
			return m.cleanupFailed(ctx, b.id)
		}
		phase = "sync"
		if err = syncDirectory(b.destination); err != nil {
			return m.cleanupFailed(ctx, b.id)
		}
		// The filesystem deletion is complete. Cancellation cannot undo it;
		// settle its ledger fact with an independent, bounded deadline.
		phase = "settlement"
		settle, cancelSettle := context.WithTimeout(context.WithoutCancel(ctx), managedSettlementTimeout)
		err = m.store.BackgroundWrite(settle, func(ctx context.Context, tx *sql.Tx) error {
			result, e := tx.ExecContext(ctx, `UPDATE managed_backup_bundles SET state='deleted' WHERE id=? AND state='deleting'`, b.id)
			if e != nil {
				return e
			}
			n, e := result.RowsAffected()
			if e != nil || n != 1 {
				return invalid()
			}
			return nil
		})
		cancelSettle()
		if err != nil {
			return err
		}
		deleted++
		phase = "next_candidate"
	}
}

// verifyKeepersObserved checks the safety floor: the newest retained copy must
// pass current restore validation before any older copy can be removed. Older
// keepers are not rehashed: they protect nothing about this deletion, their
// bytes were verified when created, and hashing every keeper each pass grows
// with the byte budget until the pass outlives its phase budget and blocks
// every later snapshot (11 Dec 2026: 496 s of 600 s with six keepers).
func (m *Manager) verifyKeepersObserved(ctx context.Context, keep int, verified func()) error {
	if keep < 1 {
		return invalid()
	}
	var b ownedBundle
	err := m.store.DB().QueryRowContext(ctx, `SELECT id,destination,source_instance_id,manifest_sha256,state FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained' AND NOT EXISTS(SELECT 1 FROM managed_backup_unusable u WHERE u.bundle_id=managed_backup_bundles.id AND u.destination=managed_backup_bundles.destination AND u.source_instance_id=managed_backup_bundles.source_instance_id AND u.manifest_sha256=managed_backup_bundles.manifest_sha256) ORDER BY sequence DESC LIMIT 1`, m.config.Destination, m.store.InstanceID()).Scan(&b.id, &b.destination, &b.instance, &b.hash, &b.state)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid()
	}
	if err != nil {
		return unavailable()
	}
	if _, _, err := m.verifyOwnedBundleForRetention(ctx, b, true); err != nil {
		return classifyKeeperFailure(ctx, filepath.Join(b.destination, b.id), b.id, err)
	}
	if verified != nil {
		verified()
	}
	return nil
}
func (m *Manager) verifyOwnedBundle(ctx context.Context, b ownedBundle) (Manifest, os.FileInfo, error) {
	return m.verifyOwnedBundleForRetention(ctx, b, false)
}

func (m *Manager) verifyOwnedBundleForRetention(ctx context.Context, b ownedBundle, keeper bool) (Manifest, os.FileInfo, error) {
	var zero Manifest
	if !backupID.MatchString(b.id) || !digest.MatchString(b.hash) || b.destination != m.config.Destination || b.instance != m.store.InstanceID() || b.state != "retained" {
		return zero, nil, invalid()
	}
	path := filepath.Join(b.destination, b.id)
	before, err := os.Lstat(path)
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return zero, nil, invalid()
	}
	// Physical integrity and retained ownership suffice to identify a deletion
	// candidate. A protected keeper must also pass current restore validation:
	// a historical registry entry does not bind the validator's semantics.
	inspect := inspectBundleIntegrity
	if keeper {
		inspect = inspectManifest
	}
	manifest, err := inspect(ctx, path)
	if err != nil {
		// Inspection cannot unlink. Cancellation can obscure a validation
		// failure inside hashing; defer that judgment, never deletion checks.
		// The next attempt must inspect the entire bundle again.
		if ctx.Err() != nil {
			return zero, nil, errManagedVerificationInterrupted
		}
		return zero, nil, err
	}
	hash, err := manifestHash(manifest)
	if err != nil || manifest.ID != b.id || manifest.SourceInstanceID != b.instance || hash != b.hash {
		return zero, nil, invalid()
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		return zero, nil, invalid()
	}
	return manifest, before, nil
}

// Revert only this exact admitted candidate, when no unlink has
// started. A failed settlement leaves deleting for startup's strict hold.
func (m *Manager) retainUntouched(b ownedBundle) error {
	ctx, cancel := context.WithTimeout(context.Background(), managedSettlementTimeout)
	defer cancel()
	if err := m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE managed_backup_bundles SET state='retained' WHERE id=? AND destination=? AND source_instance_id=? AND manifest_sha256=? AND state='deleting'`, b.id, b.destination, b.instance, b.hash)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return invalid()
		}
		return nil
	}); err != nil {
		return err
	}
	return unavailable()
}

func (m *Manager) cleanupFailed(_ context.Context, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), managedSettlementTimeout)
	defer cancel()
	if err := m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE managed_backup_bundles SET state='cleanup_failed' WHERE id=? AND state IN ('retained','deleting')`, id)
		return err
	}); err != nil {
		return err
	}
	return invalid()
}

// Delete only the verified inventory, not a recursive tree that might now hold
// unrelated additions. Every completed unlink leaves an inspectably incomplete
// bundle if cancellation or a later unlink fails.
func removeManagedBundle(ctx context.Context, path string, manifest Manifest) error {
	if checkContext(ctx) != nil {
		// No os.Remove has been attempted. Never return this signal after
		// the first unlink, even when a later error is cancellation.
		return errManagedRemovalNotStarted
	}
	if err := os.Remove(filepath.Join(path, "manifest.sha256")); err != nil {
		return unavailable()
	}
	for _, artifact := range manifest.Artifacts {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		if err := os.Remove(filepath.Join(path, filepath.FromSlash(artifact.Path))); err != nil {
			return unavailable()
		}
	}
	for _, dir := range []string{"review-captures", "hosted-review-captures", "cli-exhaustion-captures"} {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		if err := os.Remove(filepath.Join(path, dir)); err != nil && !os.IsNotExist(err) {
			return unavailable()
		}
	}
	for _, file := range []string{"firecontroller.sqlite", "manifest.json"} {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		if err := os.Remove(filepath.Join(path, file)); err != nil {
			return unavailable()
		}
	}
	if checkContext(ctx) != nil {
		return unavailable()
	}
	if err := os.Remove(path); err != nil {
		return unavailable()
	}
	return nil
}
