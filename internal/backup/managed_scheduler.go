package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/benhook1013/FireController/internal/backupphase"
	"github.com/benhook1013/FireController/internal/core"
)

const managedSettlementTimeout = 5 * time.Second

// DefaultMaxBytes bounds retained managed copies, not transient snapshot space.
const DefaultMaxBytes int64 = 5 << 30

type ScheduleConfig struct {
	PhaseLease  string        `json:"-"`
	MaxBytes    int64         `json:"max_bytes,omitempty"`
	Destination string        `json:"destination"`
	Interval    time.Duration `json:"interval"`
	Timeout     time.Duration `json:"timeout"`
	Keep        int           `json:"keep"`
}

// ValidateScheduleConfig is side-effect-free, including for a new installation.
func ValidateScheduleConfig(dataDir string, cfg ScheduleConfig) (ScheduleConfig, error) {
	return normalizeScheduleConfig(dataDir, cfg, true)
}
func normalizeScheduleConfig(dataDir string, cfg ScheduleConfig, inspect bool) (ScheduleConfig, error) {
	if cfg == (ScheduleConfig{}) {
		return cfg, nil
	}
	if cfg.Destination == "" || strings.TrimSpace(cfg.Destination) != cfg.Destination || len(cfg.Destination) > 2048 || strings.IndexFunc(cfg.Destination, unicode.IsControl) >= 0 || cfg.Interval < time.Minute || cfg.Interval > 30*24*time.Hour || cfg.Keep < 1 || cfg.Keep > 1000 || cfg.Timeout < 0 || cfg.Timeout > 24*time.Hour || cfg.MaxBytes < 0 {
		return ScheduleConfig{}, core.Fail("configuration_invalid", "Supply a private backup destination, interval from one minute to thirty days, keep from one to one thousand, a positive timeout no greater than twenty-four hours, and a nonnegative retained-byte budget (zero uses 5 GiB).", 400)
	}
	if cfg.PhaseLease != "" && (len(cfg.PhaseLease) > 2048 || strings.IndexFunc(cfg.PhaseLease, unicode.IsControl) >= 0 || !filepath.IsAbs(cfg.PhaseLease) || filepath.Clean(cfg.PhaseLease) != cfg.PhaseLease || inspect && (within(cfg.PhaseLease, cfg.Destination) || dataDir != "" && within(cfg.PhaseLease, dataDir))) {
		return ScheduleConfig{}, invalid()
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Minute
	}
	destination, err := filepath.Abs(cfg.Destination)
	if err != nil || len(destination) > 2048 {
		return ScheduleConfig{}, invalid()
	}
	// Stored history remains readable independently of this machine's VFS and
	// destination filesystem. Only new active configuration needs this preflight.
	if inspect {
		if err = validateBundleDestination(destination); err != nil {
			return ScheduleConfig{}, err
		}
	}
	cfg.Destination = destination
	if !scheduleStatusFits(cfg) {
		return ScheduleConfig{}, core.Fail("configuration_invalid", "The backup configuration cannot fit the bounded operator status with retained history.", 400)
	}
	if dataDir != "" {
		source, err := filepath.Abs(dataDir)
		if err != nil || within(source, destination) || within(destination, source) {
			return ScheduleConfig{}, invalid()
		}
	}
	if inspect {
		for p := destination; ; p = filepath.Dir(p) {
			info, err := os.Lstat(p)
			if err == nil {
				// The selected destination must remain real/private. Existing
				// higher components may be directory aliases, as in Create.
				if p != destination {
					info, err = os.Stat(p)
					if err != nil {
						return ScheduleConfig{}, invalid()
					}
				}
				if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || p == destination && runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
					return ScheduleConfig{}, invalid()
				}
			} else if !os.IsNotExist(err) {
				return ScheduleConfig{}, invalid()
			}
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	return cfg, nil
}

type Manager struct {
	phaseLease      string
	store           *core.Store
	dataDir         string
	config          ScheduleConfig
	next            time.Time
	running         atomic.Bool
	now             func() time.Time
	wait            func(context.Context, time.Duration) error
	create          func(context.Context, *core.Store, string, string) (createdBundle, error)
	remove          func(context.Context, string, Manifest) error
	publicationHeld bool
}

func scheduleWait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func managedStamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// Attempt timestamps are effective recording facts. A local clock rollback
// must not turn a retained start into an invalid negative-duration status.
func managedFinish(started string, now time.Time) string {
	start, _ := time.Parse(time.RFC3339Nano, started)
	if now.Before(start) {
		return started
	}
	return managedStamp(now)
}
func safeManaged(err error) error {
	var e *core.Error
	if errors.As(err, &e) && managedReason(e.Code) {
		return core.Fail(e.Code, "The managed backup attempt failed; inspect operator backup status and the private destination.", 503)
	}
	return unavailable()
}
func NewManager(store *core.Store, dataDir string, cfg ScheduleConfig) (*Manager, error) {
	if store == nil {
		return nil, unavailable()
	}
	cfg, err := ValidateScheduleConfig(dataDir, cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = CheckDataDirectory(dataDir); err != nil {
		return nil, err
	}
	if err = StartupGuard(ctx, store); err != nil {
		return nil, err
	}
	if cfg.Destination != "" {
		if err = ValidateSource(ctx, dataDir); err != nil {
			return nil, err
		}
	}
	var path string
	if err = store.DB().QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
		return nil, unavailable()
	}
	chosen, e := privateFile(filepath.Join(dataDir, "firecontroller.sqlite"))
	actual, ae := privateFile(path)
	if e != nil || ae != nil || !os.SameFile(chosen, actual) {
		return nil, invalid()
	}
	if err = EnsureManagedSchema(ctx, store); err != nil {
		return nil, err
	}
	phaseLease := cfg.PhaseLease
	cfg.PhaseLease = "" // Runtime custody is not restored authority or a backup-format change.
	m := &Manager{phaseLease: phaseLease, store: store, dataDir: dataDir, config: cfg, now: time.Now, wait: scheduleWait, create: createManaged, remove: removeManagedBundle}
	now := time.Now().UTC()
	err = store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		old, err := loadManaged(ctx, tx)
		if err != nil {
			return err
		}
		recovery, err := readRecoveryStatus(ctx, tx)
		if err != nil {
			return err
		}
		// The singleton may be inherited from a predecessor. Its history stays
		// visible, but its due time cannot schedule this new instance's work.
		currentGeneration := old != nil && (old.SourceInstanceID == store.InstanceID() || old.SourceInstanceID == "" && recovery.State == "ordinary")
		r := managedRecord{Configuration: cfg, SourceInstanceID: store.InstanceID()}
		if old != nil {
			r.Status = old.Status
		}
		s := &r.Status
		if s.State == "running" {
			if s.LastAttempt != nil && s.LastAttempt.State == "running" {
				origin := s.LastAttempt.SourceInstanceID
				if origin == "" {
					origin = old.SourceInstanceID
				}
				s.LastAttempt = &AttemptStatus{StartedAt: s.LastAttempt.StartedAt, FinishedAt: managedFinish(s.LastAttempt.StartedAt, now), State: "interrupted", Reason: "backup_interrupted", SourceInstanceID: origin}
			} else if s.LastAttempt != nil && s.LastAttempt.State == "complete" {
				// Modern running records have a durable scoped pending bit.
				// A warning carried forward at registration belongs to the
				// preceding phase even if its wall time appears later.
				interrupted := !retentionSettledAfter(s.Retention, s.LastAttempt.FinishedAt)
				if currentGeneration && old.Configuration.Destination != "" {
					var pending int
					err := tx.QueryRowContext(ctx, `SELECT pending FROM managed_backup_retention_scopes WHERE source_instance_id=? AND destination=?`,
						store.InstanceID(), old.Configuration.Destination).Scan(&pending)
					if err == nil {
						if pending != 0 && pending != 1 {
							return invalid()
						}
						interrupted = pending == 1
					} else if !errors.Is(err, sql.ErrNoRows) {
						return err
					}
				}
				if interrupted {
					s.Retention = &RetentionStatus{AttemptedAt: managedStamp(now), State: "failed", Reason: "backup_retention_interrupted"}
				}
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE managed_backup_bundles SET state='cleanup_failed' WHERE state='deleting' AND source_instance_id=?`, store.InstanceID()); err != nil {
			return err
		}
		s.Destination, s.Keep = cfg.Destination, cfg.Keep
		s.Interval, s.Timeout, s.NextAttemptAt = "", "", ""
		s.State = "disabled"
		if cfg.Destination != "" {
			s.State, s.Interval, s.Timeout = "scheduled", cfg.Interval.String(), cfg.Timeout.String()
			m.next = now.Add(cfg.Interval)
			if currentGeneration && old.Configuration == cfg && old.Status.NextAttemptAt != "" {
				m.next, _ = time.Parse(time.RFC3339Nano, old.Status.NextAttemptAt)
			} else if currentGeneration && s.LastAttempt != nil && s.LastAttempt.FinishedAt != "" {
				if s.LastAttempt.SourceInstanceID == store.InstanceID() || s.LastAttempt.SourceInstanceID == "" && recovery.State == "ordinary" {
					finish, _ := time.Parse(time.RFC3339Nano, s.LastAttempt.FinishedAt)
					m.next = finish.Add(cfg.Interval)
				}
			}
			s.NextAttemptAt = managedStamp(m.next)
			var held string
			var id, hash string
			heldErr := tx.QueryRowContext(ctx, `SELECT bundle_id,manifest_sha256,CASE WHEN length(CAST(summary_json AS BLOB))<4096 THEN summary_json ELSE NULL END FROM managed_backup_publication_holds WHERE destination=? AND source_instance_id=? ORDER BY bundle_id LIMIT 1`, cfg.Destination, store.InstanceID()).Scan(&id, &hash, &held)
			if heldErr == nil {
				var pending Summary
				if json.Unmarshal([]byte(held), &pending) != nil || pending.ID != id || pending.SourceInstanceID != store.InstanceID() || filepath.Dir(pending.Path) != cfg.Destination || !digest.MatchString(hash) {
					return invalid()
				}
				canonical, marshalErr := json.Marshal(pending)
				if marshalErr != nil || string(canonical) != held {
					return invalid()
				}
				s.UnregisteredBundle = &pending
				m.publicationHeld = true
				s.State, s.NextAttemptAt = "held", ""
			} else if !errors.Is(heldErr, sql.ErrNoRows) {
				return unavailable()
			}
		}
		return storeManaged(ctx, tx, r)
	})
	if err != nil {
		return nil, safeManaged(err)
	}
	return m, nil
}
func (m *Manager) update(ctx context.Context, fn func(*managedRecord, *sql.Tx) error) error {
	return m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		r, err := loadManaged(ctx, tx)
		if err != nil {
			return err
		}
		if r == nil || r.Configuration != m.config {
			return invalid()
		}
		if err = fn(r, tx); err != nil {
			return err
		}
		return storeManaged(ctx, tx, *r)
	})
}

// Run owns one serial worker. Per-attempt failures are reported once, followed
// by the configured interval; cancellation stops only this owned local worker.
func (m *Manager) Run(ctx context.Context, report func(error)) error {
	if m == nil || ctx == nil {
		return invalid()
	}
	if !m.running.CompareAndSwap(false, true) {
		return core.Fail("backup_running", "The managed backup worker is already running.", 409)
	}
	defer m.running.Store(false)
	if m.config.Destination == "" {
		return nil
	}
	if m.publicationHeld {
		<-ctx.Done()
		return nil
	}
	for {
		if err := m.wait(ctx, m.next.Sub(m.now())); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return unavailable()
		}
		if ctx.Err() != nil {
			return nil
		}
		err := m.attempt(ctx)
		m.next = m.now().Add(m.config.Interval)
		settle, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		saved := m.update(settle, func(r *managedRecord, _ *sql.Tx) error {
			r.Status.State = "scheduled"
			r.Status.NextAttemptAt = managedStamp(m.next)
			if m.publicationHeld {
				r.Status.State, r.Status.NextAttemptAt = "held", ""
			}
			return nil
		})
		cancel()
		if err == nil {
			err = saved
		}
		if err != nil && report != nil {
			report(safeManaged(err))
		}
		if ctx.Err() != nil {
			return nil
		}
		if m.publicationHeld {
			<-ctx.Done()
			return nil
		}
	}
}

// Terminal outcome transactions also settle worker state. A crash before Run's
// outer scheduling update therefore cannot reinterpret a saved result as an
// unfinished phase, including when the local clock moves backward.
func (m *Manager) settleAttemptStatus(r *managedRecord) {
	r.Status.State = "scheduled"
	r.Status.NextAttemptAt = managedStamp(m.now().Add(m.config.Interval))
	if m.publicationHeld {
		r.Status.State, r.Status.NextAttemptAt = "held", ""
	}
}

// Older running records can contain a terminal result committed before the
// separate scheduler update. Preserve that result instead of inventing failure.
func retentionSettledAfter(r *RetentionStatus, finished string) bool {
	if r == nil {
		return false
	}
	at, aok := canonicalTime(r.AttemptedAt)
	end, eok := canonicalTime(finished)
	return aok && eok && !at.Before(end)
}

// The singleton is an operator status projection, not a custody record.
// An upgraded destination without a scoped row must settle its retained
// copies once, even if another destination overwrote the old status.
func (m *Manager) pendingRetention(ctx context.Context, db sqlReader) (bool, error) {
	var pending int
	err := db.QueryRowContext(ctx, `SELECT pending FROM managed_backup_retention_scopes WHERE source_instance_id=? AND destination=?`,
		m.store.InstanceID(), m.config.Destination).Scan(&pending)
	if errors.Is(err, sql.ErrNoRows) {
		err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_backup_bundles WHERE destination=? AND source_instance_id=? AND state!='deleted')`,
			m.config.Destination, m.store.InstanceID()).Scan(&pending)
	}
	if err != nil {
		return false, unavailable()
	}
	if pending != 0 && pending != 1 {
		return false, invalid()
	}
	return pending != 0, nil
}

func (m *Manager) storeRetentionScope(ctx context.Context, tx *sql.Tx, pending bool) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO managed_backup_retention_scopes(source_instance_id,destination,pending) VALUES(?,?,?)
  ON CONFLICT(source_instance_id,destination) DO UPDATE SET pending=excluded.pending`, m.store.InstanceID(), m.config.Destination, pending)
	return err
}

func (m *Manager) attempt(parent context.Context) error {
	release, leaseErr := backupphase.Acquire(parent, m.phaseLease)
	if leaseErr != nil {
		return unavailable()
	}
	defer release()
	// An incomplete pass must be resumed before more snapshot
	// growth. The same serial worker owns this bounded phase; no second job
	// or unverified cache is created. Once maintenance completes, normal
	// creation proceeds immediately with its unchanged phase budget.
	readCtx, readDone := context.WithTimeout(parent, managedSettlementTimeout)
	prior, pending, readErr := func() (*managedRecord, bool, error) {
		tx, err := m.store.DB().BeginTx(readCtx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, false, unavailable()
		}
		defer tx.Rollback()
		prior, err := loadManaged(readCtx, tx)
		if err != nil {
			return nil, false, err
		}
		pending, err := m.pendingRetention(readCtx, tx)
		return prior, pending, err
	}()
	readDone()
	if readErr != nil {
		return readErr
	}
	carryKeeperWarning := false
	requireRetainedBudget := false
	if pending {
		// Keep the existing fail-closed rule for legacy data with no recorded creation.
		if prior == nil || prior.Status.LastAttempt == nil {
			return core.Fail("backup_retention_failed", "Managed maintenance requires retained creation history; existing owned bundles are preserved.", 503)
		}
		if outcome, err := m.maintain(parent, resumedRetentionBudget(m.config.Timeout), false); err != nil {
			// A pass that cannot establish keeper validity cannot authorize
			// deletion. A fresh snapshot can still be attempted if the
			// retained bytes are measurable and remain below budget.
			if parent.Err() != nil || !outcome.canConsiderGrowth {
				return err
			}
			check, done := context.WithTimeout(parent, m.config.Timeout)
			exhausted, budgetErr := m.retainedByteBudgetReached(check)
			done()
			if budgetErr != nil || exhausted {
				return err
			}
			carryKeeperWarning = outcome.keeperSetAside
			requireRetainedBudget = true
		}
	}

	ctx, cancel := context.WithTimeout(parent, m.config.Timeout)
	defer cancel()
	start := managedStamp(m.now())
	err := m.update(ctx, func(r *managedRecord, _ *sql.Tx) error {
		r.Status.State = "running"
		r.Status.NextAttemptAt = ""
		r.Status.LastAttempt = &AttemptStatus{StartedAt: start, State: "running", SourceInstanceID: m.store.InstanceID()}
		return nil
	})
	if err != nil {
		return err
	}
	var result createdBundle
	witness, err := m.admitSnapshotGrowth(ctx, requireRetainedBudget)
	if err == nil {
		creationContext := ctx
		if witness != nil {
			creationContext = context.WithValue(ctx, managedDestinationWitnessKey{}, witness)
		}
		result, err = m.create(creationContext, m.store, m.dataDir, m.config.Destination)
	}
	if err == nil {
		// Creation already verified these exact bytes. Settlement must not use
		// an expired snapshot context or rescan a potentially large bundle.
		settle, done := context.WithTimeout(context.Background(), managedSettlementTimeout)
		err = m.registerCreatedWithKeeperWarning(settle, result, start, carryKeeperWarning)
		done()
		if err != nil {
			m.publicationHeld = true
		}
	}
	if err != nil {
		reason := "backup_unavailable"
		state := "failed"
		if m.publicationHeld {
			reason = "backup_registration_failed"
		} else if ctx.Err() != nil {
			reason = "backup_interrupted"
			state = "interrupted"
		} else {
			var e *core.Error
			if errors.As(err, &e) && managedReason(e.Code) {
				reason = e.Code
			}
		}
		settle, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		saveErr := m.update(settle, func(r *managedRecord, tx *sql.Tx) error {
			r.Status.LastAttempt = &AttemptStatus{StartedAt: start, FinishedAt: managedFinish(start, m.now()), State: state, Reason: reason, SourceInstanceID: m.store.InstanceID()}
			m.settleAttemptStatus(r)
			if m.publicationHeld {
				r.Status.UnregisteredBundle = &result.Summary
				body, marshalErr := json.Marshal(result.Summary)
				if marshalErr != nil {
					return invalid()
				}
				if _, holdErr := tx.ExecContext(settle, `INSERT INTO managed_backup_publication_holds(bundle_id,destination,source_instance_id,manifest_sha256,summary_json) VALUES(?,?,?,?,?)`, result.ID, m.config.Destination, m.store.InstanceID(), result.hash, string(body)); holdErr != nil {
					return holdErr
				}
			}
			return nil
		})
		if saveErr != nil {
			return saveErr
		}
		return safeManaged(err)
	}
	_, err = m.maintain(parent, m.config.Timeout, carryKeeperWarning)
	return err
}

// A retry re-verifies the keeper and candidate. Give the combined work a
// bounded longer window; a fresh attempt keeps its configured phase budget.
func resumedRetentionBudget(normal time.Duration) time.Duration {
	return min(2*normal, 24*time.Hour)
}

type maintenanceResult struct {
	canConsiderGrowth bool
	keeperSetAside    bool
}

func (m *Manager) maintain(parent context.Context, budget time.Duration, carryKeeperWarning bool) (maintenanceResult, error) {
	// Persist activity before hashing; retain prior maintenance debt until a
	// complete pass, including across cancellation, restart or a true error.
	startCtx, startDone := context.WithTimeout(context.WithoutCancel(parent), managedSettlementTimeout)
	startErr := m.update(startCtx, func(r *managedRecord, _ *sql.Tx) error {
		r.Status.State, r.Status.NextAttemptAt = "running", ""
		return nil
	})
	startDone()
	if startErr != nil {
		return maintenanceResult{}, startErr
	}
	// Retention has its own bounded phase budget, still owned by this worker's
	// parent cancellation rather than detached from shutdown.
	retentionCtx, cancelRetention := context.WithTimeout(parent, budget)
	var outcome managedRetentionOutcome
	err := m.retainObserved(retentionCtx, &outcome)
	cancelRetention()
	// A stalled diagnostic sink must not prevent the status update below.
	defer outcome.log(retentionCtx)
	if errors.Is(err, errManagedRetentionSafetyFloor) {
		// The capacity warning does not imply unsettled deletion custody.
		// A later successful snapshot can replace the oversize safety copy.
		err = nil
	}
	// A clean pass in the same scheduling attempt does not acknowledge
	// the warning from resumed maintenance. A subsequent pass can clear
	// it, and a real error from this pass takes precedence.
	if err == nil && carryKeeperWarning {
		err = errManagedRetentionKeeperSetAside
	}
	stamp := managedStamp(m.now())
	settle, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	saveErr := m.update(settle, func(r *managedRecord, tx *sql.Tx) error {
		r.Status.Retention = &RetentionStatus{AttemptedAt: stamp, State: "complete"}
		m.settleAttemptStatus(r)
		if err != nil {
			r.Status.Retention.State = "failed"
			r.Status.Retention.Reason = "backup_retention_failed"
			return nil
		}
		return m.storeRetentionScope(settle, tx, false)
	})
	if saveErr != nil {
		return maintenanceResult{}, saveErr
	}
	if err != nil {
		if errors.Is(err, errManagedRetentionKeeperSetAside) {
			return maintenanceResult{canConsiderGrowth: true, keeperSetAside: true}, core.Fail("backup_retention_failed", "A protected backup was set aside without deletion; fresh backups can replace it.", 503)
		}
		settled := maintenanceResult{canConsiderGrowth: outcome.keeperCheckInconclusive && outcome.deleted == 0, keeperSetAside: outcome.setAside > 0}
		if settled.keeperSetAside {
			return settled, core.Fail("backup_retention_failed", "A protected backup was set aside without deletion; managed retention did not complete.", 503)
		}
		return settled, core.Fail("backup_retention_failed", "Managed retention failed; the newest verified backup remains retained.", 503)
	}
	return maintenanceResult{}, nil
}

// A returned transaction error does not prove rollback. Recover only an exact
// committed row plus its atomic success record; otherwise preserve the bundle.
func (m *Manager) registerCreated(ctx context.Context, b createdBundle, started string) error {
	return m.registerCreatedWithKeeperWarning(ctx, b, started, false)
}

func (m *Manager) registerCreatedWithKeeperWarning(ctx context.Context, b createdBundle, started string, carryKeeperWarning bool) error {
	current, err := os.Lstat(b.Path)
	if err != nil || b.owned == nil || !os.SameFile(b.owned, current) || !current.IsDir() || current.Mode()&os.ModeSymlink != 0 || filepath.Dir(b.Path) != m.config.Destination || b.SourceInstanceID != m.store.InstanceID() || b.manifest.ID != b.ID || b.manifest.SourceInstanceID != b.SourceInstanceID || !digest.MatchString(b.hash) {
		return invalid()
	}
	err = m.update(ctx, func(r *managedRecord, tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, `INSERT INTO managed_backup_bundles(id,destination,source_instance_id,manifest_sha256,created_at,state) VALUES(?,?,?,?,?,'retained')`, b.ID, m.config.Destination, b.SourceInstanceID, b.hash, managedStamp(m.now())); e != nil {
			return e
		}
		if err := m.storeRetentionScope(ctx, tx, true); err != nil {
			return err
		}
		r.Status.LastSuccess = &b.Summary
		// A newly registered creation starts its own unsettled pruning phase.
		// Only a keeper warning from this same attempt carries into that
		// phase. Preserve it atomically across a crash after registration.
		if !carryKeeperWarning {
			r.Status.Retention = nil
		}
		r.Status.LastAttempt = &AttemptStatus{StartedAt: started, FinishedAt: managedFinish(started, m.now()), State: "complete", SourceInstanceID: m.store.InstanceID()}
		return nil
	})
	if err == nil {
		return nil
	}
	// Use a fresh bounded read after BackgroundWrite has returned. Neither a
	// missing row nor an unavailable read authorizes deletion or a new copy.
	read, cancel := context.WithTimeout(context.Background(), managedSettlementTimeout)
	defer cancel()
	tx, readErr := m.store.DB().BeginTx(read, &sql.TxOptions{ReadOnly: true})
	if readErr != nil {
		return err
	}
	defer tx.Rollback()
	var destination, instance, hash, state string
	readErr = tx.QueryRowContext(read, `SELECT destination,source_instance_id,manifest_sha256,state FROM managed_backup_bundles WHERE id=?`, b.ID).Scan(&destination, &instance, &hash, &state)
	if readErr != nil || destination != m.config.Destination || instance != b.SourceInstanceID || hash != b.hash || state != "retained" {
		return err
	}
	r, readErr := loadManaged(read, tx)
	if readErr != nil || r == nil || r.Status.LastSuccess == nil || *r.Status.LastSuccess != b.Summary {
		return err
	}
	return nil
}
