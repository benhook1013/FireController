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
var errManagedCandidateMissing = unavailable()
var errManagedRemovalNotStarted = unavailable()

// Only read-only deadline exhaustion or a boundary after settled deletions may
// defer maintenance. Corruption, shutdown cancellation and partial unlink stay errors.
var errManagedRetentionDeferred = errors.New("managed retention deferred")

// The newest registered copy is preserved even when it alone exceeds the
// budget. This result is emitted only once all eligible pruning has settled.
var errManagedRetentionSafetyFloor = errors.New("managed retention safety copy exceeds byte budget")

var errManagedRetentionKeeperSetAside = errors.New("managed retention set aside an unusable keeper")

// Exclude only an exact retained receipt, never a matching ID alone.
const eligibleManagedKeeperSQL = ` AND NOT EXISTS(SELECT 1 FROM managed_backup_unusable u
 WHERE u.bundle_id=managed_backup_bundles.id AND u.destination=managed_backup_bundles.destination
 AND u.source_instance_id=managed_backup_bundles.source_instance_id AND u.manifest_sha256=managed_backup_bundles.manifest_sha256)`

type unusableManagedKeeper struct {
	bundle       ownedBundle
	reason       string
	observedRoot os.FileInfo
}

func (u *unusableManagedKeeper) Error() string { return "managed keeper " + u.reason }

type managedRetentionOutcome struct {
	phase                        string
	elapsed                      time.Duration
	keepers, candidates, deleted int
	setAside                     int
	safetyFloorOverBudget        bool
	keeperCheckInconclusive      bool
	result, contextErr           error
}

func (o managedRetentionOutcome) log(ctx context.Context) {
	if o.phase == "" {
		return
	}
	slog.InfoContext(context.WithoutCancel(ctx), "Managed backup retention phase outcome", "phase", o.phase, "duration_ms", o.elapsed.Milliseconds(), "keepers_verified", o.keepers, "candidates_verified", o.candidates, "bundles_deleted", o.deleted, "keepers_set_aside", o.setAside, "failed", o.result != nil && !errors.Is(o.result, errManagedRetentionSafetyFloor), "safety_floor_over_budget", o.safetyFloorOverBudget, "deferred", errors.Is(o.result, errManagedRetentionDeferred), "deadline_exceeded", errors.Is(o.contextErr, context.DeadlineExceeded), "cancelled", errors.Is(o.contextErr, context.Canceled))
}

func (m *Manager) retain(ctx context.Context) error {
	var outcome managedRetentionOutcome
	err := m.retainObserved(ctx, &outcome)
	outcome.log(ctx)
	return err
}

func (m *Manager) retainObserved(ctx context.Context, outcome *managedRetentionOutcome) (result error) {
	started := time.Now()
	defer func() {
		outcome.elapsed, outcome.result, outcome.contextErr = time.Since(started), result, ctx.Err()
	}()
	if err := checkContext(ctx); err != nil {
		outcome.phase = "admission"
		return err
	}
	for range 8 {
		outcome.keeperCheckInconclusive = false
		err := m.retainPass(ctx, outcome)
		outcome.safetyFloorOverBudget = errors.Is(err, errManagedRetentionSafetyFloor)
		var unusable *unusableManagedKeeper
		if !errors.As(err, &unusable) {
			if outcome.setAside > 0 && (err == nil || errors.Is(err, errManagedRetentionSafetyFloor)) {
				return errManagedRetentionKeeperSetAside
			}
			return err
		}
		outcome.keeperCheckInconclusive = false
		if err := m.setAsideKeeper(ctx, unusable); err != nil {
			return err
		}
		outcome.setAside++
	}
	return unavailable()
}

// A missing child is not proof of loss if the configured destination
// is unavailable. Use an intact, independently registered sibling as a
// bounded witness that the selected destination still holds owned backups.
func (m *Manager) managedDestinationWitness(ctx context.Context, missingID, destinations string) (os.FileInfo, error) {
	root := m.config.Destination
	before, err := os.Lstat(root)
	if err != nil || !before.IsDir() || privateDirectory(root, false) != nil {
		return nil, unavailable()
	}
	rows, err := m.store.DB().QueryContext(ctx, `SELECT id,destination,source_instance_id,manifest_sha256,state
		FROM managed_backup_bundles WHERE id<>? AND destination IN (SELECT value FROM json_each(?)) AND source_instance_id=? AND state='retained'`+eligibleManagedKeeperSQL+`
		ORDER BY sequence DESC`, missingID, destinations, m.store.InstanceID())
	if err != nil {
		return nil, unavailable()
	}
	defer rows.Close()
	// Stream until the first genuine witness under the phase deadline;
	// absent roots do not use up the opportunities for verification.
	for rows.Next() {
		var b ownedBundle
		if err := rows.Scan(&b.id, &b.destination, &b.instance, &b.hash, &b.state); err != nil || ctx.Err() != nil {
			return nil, unavailable()
		}
		if !m.sameCapacityDestination(ctx, b.destination, before) {
			return nil, unavailable()
		}
		if _, _, err := m.verifyOwnedBundleAtDestination(ctx, b, false); err != nil {
			continue
		}
		if m.sameCapacityDestination(ctx, b.destination, before) && m.sameCapacityDestination(ctx, root, before) {
			return before, nil
		}
		return nil, unavailable()
	}
	return nil, unavailable()
}

func (m *Manager) setAsideKeeper(ctx context.Context, bad *unusableManagedKeeper) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	b := bad.bundle
	if !backupID.MatchString(b.id) || !digest.MatchString(b.hash) ||
		b.destination != m.config.Destination || b.instance != m.store.InstanceID() || b.state != "retained" ||
		(bad.reason != "missing" && bad.reason != "corrupt") {
		return invalid()
	}
	var destination os.FileInfo
	if bad.reason == "missing" {
		destinations, err := m.capacityDestinationKeys(ctx)
		if err != nil {
			return err
		}
		destination, err = m.managedDestinationWitness(ctx, b.id, destinations)
		if err != nil {
			return err
		}
	}
	return m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if destination != nil {
			current, err := os.Lstat(b.destination)
			_, childErr := os.Lstat(filepath.Join(b.destination, b.id))
			if err != nil || !os.SameFile(destination, current) || !errors.Is(childErr, os.ErrNotExist) || ctx.Err() != nil {
				return unavailable()
			}
		}
		if bad.reason == "corrupt" {
			var current *unusableManagedKeeper
			if !errors.As(m.classifyNewestKeeperFailure(ctx, b, unavailable()), &current) ||
				current.reason != "corrupt" || bad.observedRoot == nil ||
				!os.SameFile(bad.observedRoot, current.observedRoot) {
				return unavailable()
			}
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO managed_backup_unusable
		(bundle_id,destination,source_instance_id,manifest_sha256,reason,recorded_at)
		SELECT id,destination,source_instance_id,manifest_sha256,?,? FROM managed_backup_bundles
		WHERE id=? AND destination=? AND source_instance_id=? AND manifest_sha256=? AND state='retained' `+eligibleManagedKeeperSQL,
			bad.reason, managedStamp(m.now()), b.id, b.destination, b.instance, b.hash)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return invalid()
		}
		return nil
	})
}

func (m *Manager) retainPass(ctx context.Context, outcome *managedRetentionOutcome) error {
	phase := "admission"
	keepers, candidates, deleted := 0, 0, 0
	defer func() {
		outcome.phase = phase
		outcome.keepers += keepers
		outcome.candidates += candidates
		outcome.deleted += deleted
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
		if errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errManagedRetentionDeferred
		}
		return err
	}
	var candidate int
	if err := m.store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained'`+eligibleManagedKeeperSQL+` ORDER BY sequence DESC LIMIT 1 OFFSET ?)`, m.config.Destination, m.store.InstanceID(), keep).Scan(&candidate); err != nil {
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
		outcome.keeperCheckInconclusive = true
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
		err := m.store.DB().QueryRowContext(ctx, `SELECT id,destination,source_instance_id,manifest_sha256,state FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained'`+eligibleManagedKeeperSQL+` ORDER BY sequence DESC LIMIT 1 OFFSET ?`, m.config.Destination, m.store.InstanceID(), keep).Scan(&b.id, &b.destination, &b.instance, &b.hash, &b.state)
		if errors.Is(err, sql.ErrNoRows) {
			if oversized {
				return errManagedRetentionSafetyFloor
			}
			return nil
		}
		if err != nil {
			if deleted > 0 && errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return errManagedRetentionDeferred
			}
			return unavailable()
		}
		phase = "candidate_verification"
		manifest, before, err := m.verifyOwnedBundle(ctx, b)
		if err != nil {
			if errors.Is(err, errManagedCandidateMissing) {
				// A missing deletion candidate is not authority to unlink
				// or to infer loss. Reuse the exact registered sibling witness.
				return &unusableManagedKeeper{bundle: b, reason: "missing"}
			}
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
			result, err := tx.ExecContext(ctx, `UPDATE managed_backup_bundles SET state='deleting' WHERE id=? AND destination=? AND source_instance_id=? AND manifest_sha256=? AND state='retained'`+eligibleManagedKeeperSQL, b.id, b.destination, b.instance, b.hash)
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
	err := m.store.DB().QueryRowContext(ctx, `SELECT id,destination,source_instance_id,manifest_sha256,state FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state='retained'`+eligibleManagedKeeperSQL+` ORDER BY sequence DESC LIMIT 1`, m.config.Destination, m.store.InstanceID()).Scan(&b.id, &b.destination, &b.instance, &b.hash, &b.state)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid()
	}
	if err != nil {
		return keeperInventoryReadError(ctx, err)
	}
	// This slice keeps a missing older copy's ledger position so it
	// can replace a sole copy or grow without pruning. Once deletion
	// is contemplated, such a position is not a valid keeper. Check
	// presence only; do not restore-validate or rehash older keepers.
	if keep > 1 {
		rows, err := m.store.DB().QueryContext(ctx, `SELECT id FROM managed_backup_bundles
			WHERE destination=? AND source_instance_id=? AND state='retained'`+eligibleManagedKeeperSQL+`
			ORDER BY sequence DESC LIMIT ? OFFSET 1`, m.config.Destination, m.store.InstanceID(), keep-1)
		if err != nil {
			return keeperInventoryReadError(ctx, err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return keeperInventoryReadError(ctx, err)
			}
			if !backupID.MatchString(id) {
				return invalid()
			}
			info, err := os.Lstat(filepath.Join(m.config.Destination, id))
			if err != nil {
				return capacityReadError(err)
			}
			if !info.IsDir() {
				return invalid()
			}
		}
		if err := rows.Err(); err != nil {
			return keeperInventoryReadError(ctx, err)
		}
	}
	if _, _, err := m.verifyOwnedBundleForRetention(ctx, b, true); err != nil {
		return m.classifyNewestKeeperFailure(ctx, b, err)
	}
	if verified != nil {
		verified()
	}
	return nil
}

// Some inspection paths intentionally map incomplete reads to backup_invalid.
// A corrupt exclusion needs a successful bounded read proving that the
// registered manifest changed; unavailable or ambiguous evidence stays held.
func (m *Manager) classifyNewestKeeperFailure(ctx context.Context, b ownedBundle, original error) error {
	if ctx.Err() != nil || !backupID.MatchString(b.id) || !digest.MatchString(b.hash) ||
		b.destination != m.config.Destination || b.instance != m.store.InstanceID() || b.state != "retained" {
		return original
	}
	path := filepath.Join(b.destination, b.id)
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && ctx.Err() == nil {
		return &unusableManagedKeeper{bundle: b, reason: "missing"}
	}
	if err != nil || !before.IsDir() || privateDirectory(path, false) != nil {
		return original
	}
	body, err := readBounded(ctx, filepath.Join(path, "manifest.json"), maxManifestBytes)
	if err != nil || ctx.Err() != nil {
		return original
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || ctx.Err() != nil {
		return original
	}
	hash := sha256.Sum256(body)
	if hex.EncodeToString(hash[:]) != b.hash {
		return &unusableManagedKeeper{bundle: b, reason: "corrupt", observedRoot: after}
	}
	return original
}

func keeperInventoryReadError(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errManagedVerificationInterrupted
	}
	return unavailable()
}

func (m *Manager) verifyOwnedBundle(ctx context.Context, b ownedBundle) (Manifest, os.FileInfo, error) {
	return m.verifyOwnedBundleForRetention(ctx, b, false)
}

func (m *Manager) verifyOwnedBundleForRetention(ctx context.Context, b ownedBundle, validateRestore bool) (Manifest, os.FileInfo, error) {
	if b.destination != m.config.Destination {
		return Manifest{}, nil, invalid()
	}
	return m.verifyOwnedBundleAtDestination(ctx, b, validateRestore)
}

// verifyOwnedBundleAtDestination verifies an exact registered receipt without
// granting authority to set it aside or remove it. An alias witness must
// independently verify directory identity before and after this read.
func (m *Manager) verifyOwnedBundleAtDestination(ctx context.Context, b ownedBundle, validateRestore bool) (Manifest, os.FileInfo, error) {
	var zero Manifest
	if !backupID.MatchString(b.id) || !digest.MatchString(b.hash) || b.instance != m.store.InstanceID() || b.state != "retained" {
		return zero, nil, invalid()
	}
	path := filepath.Join(b.destination, b.id)
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && !validateRestore {
		// Nothing has been unlinked yet. Keep the candidate registered so
		// a later pass can verify it from scratch when storage returns.
		return zero, nil, errManagedCandidateMissing
	}
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return zero, nil, invalid()
	}
	// The newest protected keeper and each deletion candidate must match the registered
	// bytes and layout. Revalidate current restore semantics for the newest
	// keeper, the safety copy that retention never prunes.
	inspect := inspectBundleIntegrity
	if validateRestore {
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
	if errors.Is(err, os.ErrNotExist) && !validateRestore {
		return zero, nil, errManagedCandidateMissing
	}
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
