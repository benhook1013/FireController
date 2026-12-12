package backup

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/backuphealth"
	"github.com/benhook1013/FireController/internal/core"
)

type retentionDeadlineSignal struct{ context.Context }

func (s retentionDeadlineSignal) Err() error {
	if errors.Is(context.Cause(s.Context), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return s.Context.Err()
}

func TestRetentionDeadlineAfterSettledDeleteIsDeferred(t *testing.T) {
	_, m := newManagedFixture(t, 3)
	if reports := runManaged(t, m, 3); len(reports) != 0 {
		t.Fatal(reports)
	}
	bundles := retainedIntegrityBundles(t, m)
	if len(bundles) != 3 {
		t.Fatal("expected a keeper and two excess backups", bundles)
	}
	keeper, first, remaining := bundles[0], bundles[1], bundles[2]
	m.config.Keep = 1
	originalRemove := m.remove
	base, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	ctx := retentionDeadlineSignal{base}
	m.remove = func(c context.Context, p string, v Manifest) error {
		if e := removeManagedBundle(c, p, v); e != nil {
			return e
		}
		cancel(context.DeadlineExceeded)
		return nil
	}
	if e := m.retain(ctx); !errors.Is(e, errManagedRetentionDeferred) {
		t.Fatal(e)
	}
	if retentionBundleState(t, m, first) != "deleted" {
		t.Fatal("settled deletion lost")
	}
	if retentionBundleState(t, m, remaining) != "retained" {
		t.Fatal("interrupted pass did not leave an excess backup for retry")
	}
	m.remove = originalRemove
	if e := m.retain(t.Context()); e != nil {
		t.Fatal("fresh revalidation failed", e)
	}
	if retentionBundleState(t, m, remaining) != "deleted" || retentionBundleState(t, m, keeper) != "retained" {
		t.Fatal("retry did not prune the remaining excess backup and preserve the keeper")
	}
}

func deferredFixture(t *testing.T) (*restoreFixture, *Manager) {
	t.Helper()
	f, m := newManagedFixture(t, 3)
	if r := runManaged(t, m, 2); len(r) != 0 {
		t.Fatal(r)
	}
	cfg := m.config
	cfg.Keep = 1
	var e error
	m, e = NewManager(f.store, f.dir, cfg)
	if e != nil {
		t.Fatal(e)
	}
	e = m.update(t.Context(), func(r *managedRecord, tx *sql.Tx) error {
		r.Status.Retention = &RetentionStatus{AttemptedAt: managedStamp(m.now()), State: "failed", Reason: "backup_retention_failed"}
		return m.storeRetentionScope(t.Context(), tx, true)
	})
	if e != nil {
		t.Fatal(e)
	}
	return f, m
}

func TestDeferredMaintenanceCompletesBeforeNewSnapshot(t *testing.T) {
	f, m := deferredFixture(t)
	originalRemove := m.remove
	resumeObserved := false
	m.remove = func(ctx context.Context, path string, manifest Manifest) error {
		if !resumeObserved {
			resumeObserved = true
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) <= m.config.Timeout || time.Until(deadline) > resumedRetentionBudget(m.config.Timeout) {
				t.Fatalf("resumed maintenance lacks its bounded extra time: deadline=%v", deadline)
			}
		}
		return originalRemove(ctx, path, manifest)
	}
	calls := 0
	original := m.create
	m.create = func(c context.Context, s *core.Store, d, p string) (createdBundle, error) {
		calls++
		var n int
		if e := s.DB().QueryRow(`SELECT count(*) FROM managed_backup_bundles WHERE state='retained'`).Scan(&n); e != nil || n != 1 {
			t.Fatalf("new snapshot before maintenance: %d %v", n, e)
		}
		return original(c, s, d, p)
	}
	if e := m.attempt(t.Context()); e != nil {
		t.Fatal(e)
	}
	if calls != 1 || !resumeObserved {
		t.Fatal("expected resumed maintenance before a single creation", calls, resumeObserved)
	}
	status, e := ReadStatus(t.Context(), f.dir)
	if e != nil || status.Retention.State != "complete" || status.LastAttempt.State != "complete" {
		t.Fatal(status, e)
	}
}

func TestInconclusiveKeeperGrowthRespectsRetainedBudget(t *testing.T) {
	for _, atBudget := range []bool{false, true} {
		t.Run(map[bool]string{false: "under budget", true: "at budget"}[atBudget], func(t *testing.T) {
			f, m := deferredFixture(t)
			bundles := retainedIntegrityBundles(t, m)
			// The exact historical copy is registered, but this process
			// cannot prove its restore semantics.
			registerLegacyKeeperForRetention(t, m, bundles[0])
			if atBudget {
				var sum int64
				for _, b := range bundles {
					size, err := bundleDiskBytes(t.Context(), filepath.Join(b.destination, b.id))
					if err != nil {
						t.Fatal(err)
					}
					sum += size
				}
				cfg := m.config
				cfg.MaxBytes = sum
				var err error
				m, err = NewManager(f.store, f.dir, cfg)
				if err != nil {
					t.Fatal(err)
				}
			}
			creates := 0
			m.create = func(context.Context, *core.Store, string, string) (createdBundle, error) {
				creates++
				return createdBundle{}, unavailable()
			}
			m.remove = func(context.Context, string, Manifest) error {
				t.Fatal("inconclusive keeper check admitted a deletion")
				return nil
			}
			if err := m.attempt(t.Context()); err == nil {
				t.Fatal("failed attempt was masked")
			}
			want := 1
			if atBudget {
				want = 0
			}
			if creates != want {
				t.Fatalf("creation attempts: got %d, want %d", creates, want)
			}
			var exclusions int
			if err := f.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM managed_backup_unusable").Scan(&exclusions); err != nil || exclusions != 0 {
				t.Fatalf("inconclusive verification recorded %d exclusions: %v", exclusions, err)
			}
			status, err := ReadStatus(t.Context(), f.dir)
			if err != nil || status.Retention == nil || status.Retention.State != "failed" || status.Retention.Reason != "backup_retention_failed" {
				t.Fatal(status, err)
			}
		})
	}
}

func TestDeferredMaintenanceCancellationDebtSurvivesRestart(t *testing.T) {
	f, m := deferredFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	originalRemove := m.remove
	m.remove = func(c context.Context, p string, v Manifest) error {
		status, e := ReadStatus(t.Context(), f.dir)
		if e != nil || status.State != "running" || status.NextAttemptAt != "" {
			t.Fatal("maintenance not visibly active", status, e)
		}
		if e := originalRemove(c, p, v); e != nil {
			return e
		}
		cancel()
		return nil
	}
	m.create = func(context.Context, *core.Store, string, string) (createdBundle, error) {
		t.Fatal("growth during cancelled maintenance")
		return createdBundle{}, nil
	}
	if e := m.attempt(ctx); e == nil {
		t.Fatal("cancellation hidden")
	}
	before, e := ReadStatus(t.Context(), f.dir)
	if e != nil || before.Retention.State != "failed" {
		t.Fatal("debt lost", before, e)
	}
	restarted, e := NewManager(f.store, f.dir, m.config)
	if e != nil {
		t.Fatal(e)
	}
	after, e := ReadStatus(t.Context(), f.dir)
	if e != nil || after.Retention.State != "failed" {
		t.Fatal("restart lost debt", after, e)
	}
	if e := restarted.attempt(t.Context()); e != nil {
		t.Fatal("healthy retry could not resume creation", e)
	}
	final, e := ReadStatus(t.Context(), f.dir)
	if e != nil || final.Retention.State != "complete" || final.LastSuccess.ID == before.LastSuccess.ID {
		t.Fatal("maintenance did not settle before healthy growth", final, e)
	}
}

func TestIncompleteMaintenanceLegacyWithoutCreationHistory(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "owned"}[owned], func(t *testing.T) {
			f, m := newManagedFixture(t, 2)
			if owned {
				if r := runManaged(t, m, 1); len(r) != 0 {
					t.Fatal(r)
				}
			}
			if e := m.update(t.Context(), func(r *managedRecord, tx *sql.Tx) error {
				r.Status.LastAttempt = nil
				r.Status.Retention = &RetentionStatus{AttemptedAt: managedStamp(m.now()), State: "failed", Reason: "backup_retention_failed"}
				_, err := tx.ExecContext(t.Context(), "DELETE FROM managed_backup_retention_scopes WHERE source_instance_id=? AND destination=?", m.store.InstanceID(), m.config.Destination)
				return err
			}); e != nil {
				t.Fatal(e)
			}
			if owned {
				m.create = func(context.Context, *core.Store, string, string) (createdBundle, error) {
					t.Fatal("invented creation history bypassed custody")
					return createdBundle{}, nil
				}
			}
			e := m.attempt(t.Context())
			if (e != nil) != owned {
				t.Fatal("legacy outcome", owned, e)
			}
			status, e := ReadStatus(t.Context(), f.dir)
			if e != nil || status.State == "running" {
				t.Fatal(status, e)
			}
			if owned && status.LastAttempt != nil {
				t.Fatal("invented history")
			}
			if !owned && (status.LastAttempt == nil || status.LastAttempt.State != "complete") {
				t.Fatal("healthy empty legacy record blocked", status)
			}
		})
	}
}

func TestIncompleteMaintenanceDestinationChangePreservesOldFiles(t *testing.T) {
	f, m := deferredFixture(t)
	oldDestination := m.config.Destination
	before := restoreTree(t, oldDestination)
	cfg := m.config
	cfg.Destination = filepath.Join(t.TempDir(), "new-backups")
	changed, e := NewManager(f.store, f.dir, cfg)
	if e != nil {
		t.Fatal(e)
	}
	if e = changed.attempt(t.Context()); e != nil {
		t.Fatal(e)
	}
	if !reflect.DeepEqual(before, restoreTree(t, oldDestination)) {
		t.Fatal("changed destination pruned prior scope")
	}
	var n int
	if e = f.store.DB().QueryRow(`SELECT count(*) FROM managed_backup_bundles WHERE destination=? AND state='retained'`, cfg.Destination).Scan(&n); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	// Returning through a new manager must resume A before creation,
	// even though B's maintenance was newer and completed.
	returning, e := NewManager(f.store, f.dir, m.config)
	if e != nil {
		t.Fatal(e)
	}
	originalCreate := returning.create
	checked := false
	returning.create = func(ctx context.Context, store *core.Store, source, destination string) (createdBundle, error) {
		checked = true
		if err := store.DB().QueryRowContext(ctx, `SELECT count(*) FROM managed_backup_bundles WHERE destination=? AND state='retained'`, oldDestination).Scan(&n); err != nil || n != 1 {
			t.Fatalf("return created before settling A debt: retained=%d err=%v", n, err)
		}
		return originalCreate(ctx, store, source, destination)
	}
	if err := returning.attempt(t.Context()); err != nil || !checked {
		t.Fatal("could not resume original destination", err, checked)
	}
	if err := f.store.DB().QueryRow(`SELECT pending FROM managed_backup_retention_scopes WHERE source_instance_id=? AND destination=?`, m.store.InstanceID(), cfg.Destination).Scan(&n); err != nil || n != 0 {
		t.Fatal("settling A changed B's state", n, err)
	}

}

func TestManagedResumesNilMaintenanceAfterSchedulerSettlesStartFailure(t *testing.T) {
	f, m := newManagedFixture(t, 1)
	cfg := m.config
	cfg.Interval = time.Hour
	m, err := NewManager(f.store, f.dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if reports := runManaged(t, m, 1); len(reports) != 0 {
		t.Fatal(reports)
	}
	// Abort the maintenance-start update only, not the preceding successful
	// registration or Run's ensuing scheduled-status settlement.
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TEMP TRIGGER fixture_refuse_retention_start BEFORE UPDATE ON main.managed_backup_state
		WHEN json_extract(NEW.body_json,'$.status.state')='running'
		AND json_extract(OLD.body_json,'$.status.last_attempt.state')='complete'
		AND json_extract(NEW.body_json,'$.status.last_attempt.state')='complete'
		AND json_type(NEW.body_json,'$.status.retention')='null'
		BEGIN SELECT RAISE(ABORT,'fixture failed maintenance start'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	m.next = time.Now().UTC()
	if reports := runManaged(t, m, 1); len(reports) != 1 {
		t.Fatal("expected exactly the interrupted start", reports)
	}
	status, err := ReadStatus(t.Context(), f.dir)
	if err != nil || status.State != "scheduled" || status.Retention != nil ||
		status.LastAttempt == nil || status.LastAttempt.State != "complete" {
		t.Fatal("fixture did not settle with pending maintenance", status, err)
	}
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP TRIGGER temp.fixture_refuse_retention_start`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	finished, ok := canonicalTime(status.LastSuccess.SnapshotFinishedAt)
	if !ok {
		t.Fatal("invalid fixture snapshot time", status.LastSuccess)
	}
	m.next = finished.Add(m.config.Interval)
	remove := m.remove
	observedResume := false
	m.remove = func(ctx context.Context, path string, manifest Manifest) error {
		if !observedResume {
			observedResume = true
			tx, err := f.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			record, err := ReadHealthRecord(ctx, tx)
			tx.Rollback()
			if err != nil {
				t.Fatal(err)
			}
			row := backuphealth.Local(record, f.store.InstanceID(), m.now())
			if row.State != "healthy" || row.LastAttemptAt != status.LastAttempt.FinishedAt || row.LastSuccessAt != status.LastSuccess.SnapshotFinishedAt {
				t.Fatal("resumed maintenance obscured the last completed snapshot", row)
			}
		}
		return remove(ctx, path, manifest)
	}
	create := m.create
	m.create = func(c context.Context, s *core.Store, d, p string) (createdBundle, error) {
		if got := len(retainedIntegrityBundles(t, m)); got != 1 || !observedResume {
			t.Fatal("created before pending maintenance was observed and completed", got, observedResume)
		}
		return create(c, s, d, p)
	}
	if reports := runManaged(t, m, 1); len(reports) != 0 {
		t.Fatal(reports)
	}
	if !observedResume {
		t.Fatal("scheduler skipped pending maintenance")
	}
	postRetry, err := ReadStatus(t.Context(), f.dir)
	if err != nil || postRetry.LastSuccess == nil || postRetry.LastSuccess.ID == status.LastSuccess.ID {
		t.Fatal("scheduler did not persist a new snapshot after maintenance", postRetry, err)
	}
}

func TestResumedRetentionBudgetCannotExceedDailyBound(t *testing.T) {
	if got := resumedRetentionBudget(23 * time.Hour); got != 24*time.Hour {
		t.Fatal(got)
	}
}
