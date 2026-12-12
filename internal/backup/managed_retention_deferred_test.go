package backup

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/backuphealth"
	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestRetentionDeadlineAfterSettledDeleteIsDeferred(t *testing.T) {
	m, b, _ := retentionCancellationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m.remove = func(c context.Context, p string, v Manifest) error {
		if e := removeManagedBundle(c, p, v); e != nil {
			return e
		}
		<-ctx.Done()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatal(ctx.Err())
		}
		return nil
	}
	if e := m.retain(ctx); !errors.Is(e, errManagedRetentionDeferred) {
		t.Fatal(e)
	}
	if retentionBundleState(t, m, b) != "deleted" {
		t.Fatal("settled deletion lost")
	}
	if e := m.retain(t.Context()); e != nil {
		t.Fatal("fresh revalidation failed", e)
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
	e = m.update(t.Context(), func(r *managedRecord, _ *sql.Tx) error {
		r.Status.Retention = &RetentionStatus{AttemptedAt: managedStamp(m.now()), State: "failed", Reason: "backup_retention_failed"}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	return f, m
}

func TestDeferredMaintenanceCompletesBeforeNewSnapshot(t *testing.T) {
	f, m := deferredFixture(t)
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
	if calls != 1 {
		t.Fatal(calls)
	}
	status, e := ReadStatus(t.Context(), f.dir)
	if e != nil || status.Retention.State != "complete" || status.LastAttempt.State != "complete" {
		t.Fatal(status, e)
	}
}

// A corrupt keeper is set aside, never deleted, and fresh copies replace it.
// This replaces 56ff5d49's rule that a failed keeper stopped all growth.
func TestCorruptKeeperIsReplacedByFreshBackups(t *testing.T) {
	f, m := deferredFixture(t)
	bundles := retainedIntegrityBundles(t, m)
	corrupt := filepath.Join(bundles[0].destination, bundles[0].id, "manifest.json")
	if e := os.WriteFile(corrupt, []byte("corrupt keeper"), 0600); e != nil {
		t.Fatal(e)
	}
	created := 0
	original := m.create
	m.create = func(ctx context.Context, s *core.Store, dir, dest string) (createdBundle, error) {
		created++
		return original(ctx, s, dir, dest)
	}
	_ = m.attempt(t.Context())
	if created != 1 {
		t.Fatal("corrupt keeper stopped a fresh backup", created)
	}
	if body, e := os.ReadFile(corrupt); e != nil || string(body) != "corrupt keeper" {
		t.Fatal("set-aside copy was changed or deleted", e)
	}
	var reason string
	if e := f.store.DB().QueryRow(`SELECT reason FROM managed_backup_unusable WHERE bundle_id=?`, bundles[0].id).Scan(&reason); e != nil || reason != "corrupt" {
		t.Fatal("corrupt keeper not recorded", reason, e)
	}
	if status, e := ReadStatus(t.Context(), f.dir); e != nil || status.Retention == nil || status.Retention.State != "failed" {
		t.Fatal("set-aside warning cleared within the same attempt", status, e)
	}
	if e := m.attempt(t.Context()); e != nil {
		t.Fatal("retention did not recover after the replacement", e)
	}
	status, e := ReadStatus(t.Context(), f.dir)
	if e != nil || status.Retention.State != "complete" {
		t.Fatal("alert did not clear", status, e)
	}
}

// Unfinished maintenance lets growth continue only under the byte budget,
// counting set-aside copies; at the budget it stops with the alert.
func TestFailedMaintenanceStopsGrowthAtBudget(t *testing.T) {
	_, m := deferredFixture(t)
	bundles := retainedIntegrityBundles(t, m)
	if e := os.WriteFile(filepath.Join(bundles[0].destination, bundles[0].id, "manifest.json"), []byte("corrupt keeper"), 0600); e != nil {
		t.Fatal(e)
	}
	m.config.MaxBytes = 1
	m.create = func(context.Context, *core.Store, string, string) (createdBundle, error) {
		t.Fatal("grew past the byte budget")
		return createdBundle{}, nil
	}
	if e := m.attempt(t.Context()); e == nil {
		t.Fatal("budget stop not reported")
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
			if e := m.update(t.Context(), func(r *managedRecord, _ *sql.Tx) error {
				r.Status.LastAttempt = nil
				r.Status.Retention = &RetentionStatus{AttemptedAt: managedStamp(m.now()), State: "failed", Reason: "backup_retention_failed"}
				return nil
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
}
