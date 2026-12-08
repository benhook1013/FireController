package backup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewexec"
	"github.com/benhook1013/FireController/internal/strictjson"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type ProviderResumptionRequest struct {
	ExpectedInstanceID     string `json:"expected_instance_id"`
	FencedPredecessorID    string `json:"fenced_predecessor_id"`
	ProviderEffectsSettled bool   `json:"provider_effects_settled"`
	AbandonRetainedWork    bool   `json:"abandon_retained_work"`
	Reason                 string `json:"reason"`
	EvidenceReference      string `json:"evidence_reference"`
}

type ProviderResumptionSummary struct {
	InstanceID       string                         `json:"instance_id"`
	SourceInstanceID string                         `json:"source_instance_id"`
	BundleID         string                         `json:"bundle_id"`
	State            string                         `json:"state"`
	ProvidersHeld    bool                           `json:"providers_held"`
	ReleasedAt       string                         `json:"released_at"`
	Counts           reviewexec.RestoredWorkSummary `json:"counts"`
}

type providerRelease struct {
	Version     int                            `json:"version"`
	Request     ProviderResumptionRequest      `json:"request"`
	BundleID    string                         `json:"bundle_id"`
	ActivatedAt string                         `json:"activated_at"`
	ReleasedAt  string                         `json:"released_at"`
	Counts      reviewexec.RestoredWorkSummary `json:"counts"`
}

func validResumptionRequest(in ProviderResumptionRequest) bool {
	if !instanceID.MatchString(in.ExpectedInstanceID) || !instanceID.MatchString(in.FencedPredecessorID) || in.ExpectedInstanceID == in.FencedPredecessorID || !in.ProviderEffectsSettled || !in.AbandonRetainedWork {
		return false
	}
	for _, value := range []string{in.Reason, in.EvidenceReference} {
		if strings.TrimSpace(value) == "" || len(value) > 256 || !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return false
		}
	}
	return true
}

func readProviderRelease(fields map[string]string, status RecoveryStatus) (providerRelease, error) {
	var release providerRelease
	body := fields["restore:provider_release"]
	if len(body) == 0 || len(body) > maxRecoveryHistoryBytes || strictjson.Decode([]byte(body), &release) != nil {
		return release, invalid()
	}
	canonical, err := json.Marshal(release)
	activation, activationOK := canonicalTime(release.ActivatedAt)
	at, atOK := canonicalTime(release.ReleasedAt)
	if err != nil || string(canonical) != body || release.Version != 1 || !validResumptionRequest(release.Request) || release.Request.ExpectedInstanceID != status.InstanceID || release.Request.FencedPredecessorID != status.SourceInstanceID || release.BundleID != status.BundleID || release.ActivatedAt != status.ActivatedAt || !activationOK || !atOK || at.Before(activation) {
		return release, invalid()
	}
	for _, count := range []int64{release.Counts.QueuedOperations, release.Counts.Attempts, release.Counts.SourceRefreshes, release.Counts.Publications, release.Counts.PausedProjects, release.Counts.Selections} {
		if count < 0 || count > 10000 {
			return release, invalid()
		}
	}
	archived, err := json.Marshal(fields)
	if err != nil || len(archived) > maxRecoveryHistoryBytes {
		return release, invalid()
	}
	return release, nil
}

func resumptionSummary(status RecoveryStatus, release providerRelease) ProviderResumptionSummary {
	return ProviderResumptionSummary{InstanceID: status.InstanceID, SourceInstanceID: status.SourceInstanceID, BundleID: status.BundleID, State: status.State, ReleasedAt: release.ReleasedAt, Counts: release.Counts}
}

// Validation and reconciliation failures before commit use this normalization.
// In particular,
// commit failures retain their uncertain-outcome diagnostic, and successful
// commits must never be reported as interrupted if cancellation arrives later.
func providerResumptionValidationError(ctx context.Context, err error) error {
	if err != nil && (ctx != nil && ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return core.Fail("restore_reconciliation_interrupted", "Restore reconciliation was interrupted; no provider release was recorded. Retry the exact reconciliation command.", 503)
	}
	return err
}

// Classify metadata write failures from the statement's own result. A later
// caller cancellation must not replace an already-returned storage failure.
func providerResumptionWriteError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return providerResumptionValidationError(nil, err)
	}
	return unavailable()
}

// ResumeProviders records local operator attestations and abandons retained
// provider work atomically. It never opens/migrates a Store or invokes providers.
func ResumeProviders(ctx context.Context, dataDir string, in ProviderResumptionRequest) (ProviderResumptionSummary, error) {
	return resumeProviders(ctx, dataDir, in, nil, nil)
}

func resumeProviders(ctx context.Context, dataDir string, in ProviderResumptionRequest, connectionLockObserved, commitSucceeded func()) (ProviderResumptionSummary, error) {
	return resumeProvidersWithAcquisitionContext(ctx, dataDir, in, startProviderResumptionAcquisition, connectionLockObserved, nil, commitSucceeded)
}

func startProviderResumptionAcquisition(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 5*time.Second)
}

func resumeProvidersWithAcquisitionContext(ctx context.Context, dataDir string, in ProviderResumptionRequest, startAcquisition func(context.Context) (context.Context, context.CancelFunc), connectionLockObserved, transactionLockObserved, commitSucceeded func()) (ProviderResumptionSummary, error) {
	return resumeProvidersWithHooks(ctx, dataDir, in, startAcquisition, connectionLockObserved, transactionLockObserved, commitSucceeded, nil)
}

func resumeProvidersWithHooks(ctx context.Context, dataDir string, in ProviderResumptionRequest, startAcquisition func(context.Context) (context.Context, context.CancelFunc), connectionLockObserved, transactionLockObserved, commitSucceeded, beforeCommitDecision func()) (ProviderResumptionSummary, error) {
	var zero ProviderResumptionSummary
	if checkContext(ctx) != nil {
		return zero, providerResumptionValidationError(ctx, unavailable())
	}
	if !validResumptionRequest(in) || CheckDataDirectory(dataDir) != nil || privateDirectory(dataDir, false) != nil {
		return zero, invalid()
	}
	path := filepath.Join(dataDir, "firecontroller.sqlite")
	if info, err := privateFile(path); err != nil || info.Size() <= 0 {
		return zero, invalid()
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return zero, invalid()
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
	u.RawQuery = url.Values{"mode": {"rw"}, "_pragma": {"foreign_keys(1)", "synchronous(FULL)", "busy_timeout(0)"}, "_txlock": {"immediate"}}.Encode()
	// A private driver and a single physical connection keep this command's
	// commit guard separate from all Store connections and registered hooks.
	db := sql.OpenDB(providerResumptionConnector{dsn: u.String(), backend: new(sqlite.Driver)})
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	// Connection setup can also encounter a local lock while applying its
	// PRAGMAs. Share the lock-retry budget between open and BEGIN. The
	// driver's physical connection setup itself may outlast this budget.
	acquire, cancelAcquire := startAcquisition(ctx)
	defer cancelAcquire()
	conn, err := retryProviderResumptionLock(acquire, db.Conn, connectionLockObserved)
	if err != nil {
		return zero, providerResumptionAcquisitionError(acquire, ctx, err)
	}
	defer conn.Close()
	guard := providerResumptionCommitGuard{ctx: ctx, beforeDecision: beforeCommitDecision}
	if err := setProviderResumptionCommitHook(conn, guard.authorize); err != nil {
		return zero, unavailable()
	}
	defer setProviderResumptionCommitHook(conn, nil)
	// Do not let database/sql roll back asynchronously after cancellation:
	// statements use ctx, and the deferred Rollback releases the lock before
	// returning, so callers can retry immediately.
	tx, err := acquireProviderResumptionTx(acquire, ctx, conn.BeginTx, transactionLockObserved)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	cancelAcquire()
	if _, err = validateSchema(ctx, tx, true); err != nil {
		return zero, providerResumptionValidationError(ctx, err)
	}
	if err = activationIntegrity(ctx, tx); err != nil {
		return zero, providerResumptionValidationError(ctx, err)
	}
	status, err := readRecoveryStatus(ctx, tx)
	if err != nil {
		return zero, providerResumptionValidationError(ctx, err)
	}
	if status.State != "coordination_active" || status.InstanceID != in.ExpectedInstanceID || status.SourceInstanceID != in.FencedPredecessorID {
		return zero, activationConflict()
	}
	fields, err := readRestoreFields(ctx, tx)
	if err != nil {
		return zero, providerResumptionValidationError(ctx, err)
	}
	if !status.ProvidersHeld {
		release, err := readProviderRelease(fields, status)
		if err != nil {
			return zero, err
		}
		if in != release.Request {
			return zero, activationConflict()
		}
		return resumptionSummary(status, release), nil
	}
	at := time.Now().UTC()
	activation, _ := canonicalTime(status.ActivatedAt)
	if at.Before(activation) {
		at = activation
	}
	selections, err := reviewexec.AbandonReviewRuns(ctx, tx, at)
	if err != nil {
		err = providerResumptionValidationError(ctx, err)
		var failure *core.Error
		if !errors.As(err, &failure) {
			err = core.Fail("restore_reconciliation_invalid", "Retained provider work is inconsistent; no provider release was authorized.", 409)
		}
		return zero, err
	}
	counts, err := reviewexec.AbandonRestoredProviderWork(ctx, tx, status.InstanceID, at)
	if err != nil {
		return zero, err
	}
	counts.Selections = selections
	release := providerRelease{Version: 1, Request: in, BundleID: status.BundleID, ActivatedAt: status.ActivatedAt, ReleasedAt: at.Format(time.RFC3339Nano), Counts: counts}
	body, err := json.Marshal(release)
	if err != nil {
		return zero, unavailable()
	}
	fields["restore:provider_state"], fields["restore:provider_release"] = "released", string(body)
	archived, err := json.Marshal(fields)
	if err != nil || len(archived) > maxRecoveryHistoryBytes {
		return zero, core.Fail("restore_release_too_large", "The provider release audit exceeds its retained bound; shorten the reason or evidence reference.", 400)
	}
	if _, err = readProviderRelease(fields, status); err != nil {
		return zero, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE metadata SET value='released' WHERE key='restore:provider_state'`); err != nil {
		return zero, providerResumptionWriteError(err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES('restore:provider_release',?)`, string(body)); err != nil {
		return zero, providerResumptionWriteError(err)
	}
	if err = ctx.Err(); err != nil {
		return zero, providerResumptionValidationError(ctx, err)
	}
	if err = tx.Commit(); err != nil {
		if guard.veto != nil {
			return zero, providerResumptionValidationError(ctx, guard.veto)
		}
		return zero, unavailable()
	}
	if commitSucceeded != nil {
		commitSucceeded()
	}
	return resumptionSummary(status, release), nil
}

type providerResumptionConnector struct {
	dsn     string
	backend *sqlite.Driver
}

func (c providerResumptionConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.backend.Open(c.dsn)
}

func (c providerResumptionConnector) Driver() driver.Driver { return c.backend }

type providerResumptionCommitGuard struct {
	ctx            context.Context
	beforeDecision func()
	veto           error
}

// SQLite calls this synchronously at its commit decision. Returning nonzero
// causes SQLite itself to roll back the write, so only this affirmative veto
// may convert a failed commit into the retryable interruption diagnostic.
func (g *providerResumptionCommitGuard) authorize() int32 {
	if g.beforeDecision != nil {
		g.beforeDecision()
	}
	g.veto = providerResumptionBudgetError(g.ctx, g.ctx.Err())
	if g.veto != nil {
		return 1
	}
	return 0
}

func setProviderResumptionCommitHook(conn *sql.Conn, hook sqlite.CommitHookFn) error {
	return conn.Raw(func(raw any) error {
		register, ok := raw.(sqlite.HookRegisterer)
		if !ok {
			return unavailable()
		}
		register.RegisterCommitHook(hook)
		return nil
	})
}

// A detached BEGIN can finish after the acquisition budget. Roll such a
// transaction back synchronously before returning the budget failure.
func acquireProviderResumptionTx(ctx, caller context.Context, begin func(context.Context, *sql.TxOptions) (*sql.Tx, error), lockObserved func()) (*sql.Tx, error) {
	tx, err := retryProviderResumptionLock(ctx, func(ctx context.Context) (*sql.Tx, error) {
		return begin(context.WithoutCancel(ctx), nil)
	}, lockObserved)
	if err != nil {
		return nil, providerResumptionAcquisitionError(ctx, caller, err)
	}
	if err = providerResumptionBudgetError(ctx, ctx.Err()); err != nil {
		// Classify before cleanup: cancellation during rollback did not
		// cause the acquisition budget to reject this transaction.
		failure := providerResumptionAcquisitionError(ctx, caller, err)
		_ = tx.Rollback()
		return nil, failure
	}
	return tx, nil
}

// The timer can publish cancellation after the deadline has already passed.
func providerResumptionBudgetError(ctx context.Context, err error) error {
	if err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// Classify the recorded stop, not later cancellation of the caller.
// A deadline earlier than the caller's belongs to the acquisition budget.
func providerResumptionAcquisitionError(acquire, caller context.Context, stop error) error {
	if errors.Is(stop, context.Canceled) {
		return providerResumptionValidationError(nil, stop)
	}
	if errors.Is(stop, context.DeadlineExceeded) {
		acquisitionDeadline, acquisitionHasDeadline := acquire.Deadline()
		callerDeadline, callerHasDeadline := caller.Deadline()
		if callerHasDeadline && (!acquisitionHasDeadline || !acquisitionDeadline.Before(callerDeadline)) {
			return providerResumptionValidationError(nil, stop)
		}
	}
	return unavailable()
}

// Retry lock acquisition only, before any reconciliation statement. The
// driver's SQLite busy wait cannot honor early cancellation.
func retryProviderResumptionLock[T any](ctx context.Context, attempt func(context.Context) (T, error), lockObserved func()) (T, error) {
	var zero T
	for {
		if err := providerResumptionBudgetError(ctx, ctx.Err()); err != nil {
			return zero, err
		}
		result, err := attempt(ctx)
		if err == nil {
			return result, nil
		}
		var coded *sqlite.Error
		if !errors.As(err, &coded) || coded.Code()&255 != sqlite3.SQLITE_BUSY && coded.Code()&255 != sqlite3.SQLITE_LOCKED {
			if stop := providerResumptionBudgetError(ctx, ctx.Err()); stop != nil {
				return zero, stop
			}
			return zero, err
		}
		if lockObserved != nil {
			lockObserved()
		}
		if stop := ctx.Err(); stop != nil {
			return zero, stop
		}
		retryDelay := 10 * time.Millisecond
		if deadline, ok := ctx.Deadline(); ok {
			left := time.Until(deadline)
			if left <= 0 {
				// Preserve the stop already observed, even if the caller
				// cancels before the deadline timer publishes its error.
				return zero, context.DeadlineExceeded
			}
			retryDelay = min(retryDelay, left)
		}
		delay := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			delay.Stop()
			return zero, ctx.Err()
		case <-delay.C:
		}
	}
}
