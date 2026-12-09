package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/publicsite"
)

const nativeSource = "native-executor"

// NativePublication is trusted in-process evidence, not an import request.
// Pull contains only the selected PR's metadata; existing history is retained.
// Run appends new captured evidence and never replaces an existing source run.
type NativePublication struct {
	Pull    PullInput
	Attempt *Attempt
	Run     *RunInput
	// ExternalHostedSourceID is an exact provider alias proven by the trusted
	// native capture owner, never a caller-authored import identity.
	ExternalHostedSourceID string
}

// PublishNative advances the immutable browser projection inside the caller's
// journal transaction. It retains prior versions without relabeling their origin
// or IDs and adds only this native update. It performs no external work or
// administrator import, and never exposes raw captures through queue reads.
func PublishNative(ctx context.Context, tx *sql.Tx, scope core.Scope, p NativePublication) (Receipt, error) {
	return publishNative(ctx, tx, scope, p, nil)
}

func publishNative(ctx context.Context, tx *sql.Tx, scope core.Scope, p NativePublication, recovering *RunInput) (Receipt, error) {
	if len(p.Pull.Runs) != 0 || len(p.Pull.Attempts) != 0 || p.Attempt == nil && p.Run == nil {
		return Receipt{}, validationError("Publish one selected native attempt or run without replacing history.")
	}
	if p.ExternalHostedSourceID != "" && (p.Run == nil || !validNativeHostedAlias(*p.Run, p.ExternalHostedSourceID)) {
		return Receipt{}, validationError("Hosted reconciliation requires complete attributable native evidence and its exact provider identity.")
	}
	var repositoryID int64
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, scope.ProjectID).Scan(&repositoryID); err != nil {
		return Receipt{}, err
	}
	var previousID, previousObserved string
	var revision int64
	err := tx.QueryRowContext(ctx, `SELECT w.revision,w.snapshot_id,s.observed_at FROM review_workspace w JOIN review_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id WHERE w.project_id=?`, scope.ProjectID).Scan(&revision, &previousID, &previousObserved)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, err
	}
	if revision == int64(^uint64(0)>>1) {
		return Receipt{}, core.Fail("revision_exhausted", "The review workspace revision cannot advance further.", 409)
	}
	// CLI recovery has already matched the exact retained projection and
	// may carry forward its original observation time after a clock step.
	retainedTime := recovering != nil ||
		p.Run == nil && p.Attempt != nil && matchesRetainedHostedRecovery(ctx, scope.ProjectID, *p.Attempt)
	observed := previousObserved
	if observed == "" && !retainedTime {
		observed = time.Now().UTC().Format(time.RFC3339Nano)
	}
	// The overall observation time stays conservative when only one PR is
	// refreshed. Recording a new attempt does not refresh every other PR.
	pull := p.Pull
	// Native capture can know the exact head repository/ref before it
	// learns the delivery branch. This is incomplete display information,
	// not a reason to discard the capture or retain stale topology.
	partialBranches := pull.Branches != nil && pull.Branches.DeliveryRef == "" &&
		pull.Branches.HeadRepositoryID > 0 && validText(pull.Branches.HeadRef, 255, true)
	if partialBranches {
		pull.Branches = nil
	}
	if p.Run != nil {
		pull.Runs = []RunInput{*p.Run}
	}
	if p.Attempt != nil {
		a := *p.Attempt
		a.SourceRunID = ""
		pull.Attempts = []Attempt{a}
	}
	request := ObservationRequest{ExpectedRevision: &revision, RepositoryID: repositoryID, Source: nativeSource, ObservedAt: observed, Queue: []PullInput{pull}}
	if err = validateObservationWithRetainedTime(&request, retainedTime); err != nil {
		return Receipt{}, err
	}
	pull = request.Queue[0]
	if p.Run != nil {
		for _, finding := range pull.Runs[0].Findings {
			if finding.Disposition == "routed" && !validFindingRoute(finding.Route, pull.Number, true) || finding.Disposition != "routed" && finding.Route != nil {
				return Receipt{}, validationError("Native routed findings require their active receiving route.")
			}
		}
		if err = validateFinalizedCounts(ctx, tx, scope.ProjectID, nativeSource, []PullInput{pull}); err != nil {
			return Receipt{}, err
		}
	}
	id := core.NewID("review_snapshot")
	next := revision + 1
	fingerprint := sha256.Sum256([]byte(previousID + "\x00" + mustJSON(p)))
	if _, err = tx.ExecContext(ctx, `INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID, id, next, repositoryID, nativeSource, observed, time.Now().UTC().Format(time.RFC3339Nano), hex.EncodeToString(fingerprint[:])); err != nil {
		return Receipt{}, err
	}
	write := newHistorySnapshotWrite(scope.ProjectID, next)
	if err = preserveRetiredNativeQueueEntry(ctx, tx, write, pull.Number); err != nil {
		return Receipt{}, err
	}
	body, position, lifecycleChanged, err := nativePullBody(ctx, tx, scope.ProjectID, previousID, pull, partialBranches)
	if err != nil {
		return Receipt{}, err
	}
	if p.Run != nil {
		if recovering != nil {
			var order int
			if err = tx.QueryRowContext(ctx, `SELECT run_order FROM review_current_runs WHERE project_id=? AND pull_number=? AND id=?`, scope.ProjectID, pull.Number, runOpaqueID(scope.ProjectID, nativeSource, p.Run.SourceRunID)).Scan(&order); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return Receipt{}, nativeCaptureRecoveryConflict()
				}
				return Receipt{}, err
			}
			err = write.run(ctx, tx, nativeSource, pull.Number, order, pull.Runs[0])
		} else {
			err = appendNativeRun(ctx, tx, write, pull.Number, pull.Runs[0])
		}
		if err != nil {
			return Receipt{}, err
		}
	}
	if p.ExternalHostedSourceID != "" {
		if _, err = stageExternalHostedRemoval(ctx, tx, write, pull.Number, pull.Runs[0].HeadSHA, p.ExternalHostedSourceID); err != nil {
			return Receipt{}, err
		}
	}
	if p.Attempt != nil {
		if err = publishNativeAttempt(ctx, tx, write, previousID, id, pull.Number, *p.Attempt); err != nil {
			return Receipt{}, err
		}
	}
	if p.Run != nil {
		if err = checkNativeRunDetail(ctx, tx, scope.ProjectID, id, runOpaqueID(scope.ProjectID, nativeSource, p.Run.SourceRunID)); err != nil {
			return Receipt{}, err
		}
	}
	// Only the selected PR's compact projection changes. Unrelated bodies and
	// original producers remain referenced directly, never recopied/relabelled.
	if err = rebuildNativeSummary(ctx, tx, write, id, pull.Number, position, body); err != nil {
		return Receipt{}, err
	}
	if err = write.applyCurrent(ctx, tx, id, revision); err != nil {
		return Receipt{}, err
	}
	if err = core.AppendEvent(ctx, tx, scope, "review.observed", id, next, map[string]any{"snapshot_id": id, "pull_number": pull.Number, "source": nativeSource}); err != nil {
		return Receipt{}, err
	}
	// Public review facts contain lifecycle and finalized runs, not private
	// attempt activity. Avoid rebuilding every selected public PR on a no-op.
	if p.Run != nil || lifecycleChanged {
		if err = publicsite.Refresh(ctx, tx, scope.ProjectID, PublicSiteReviewFacts); err != nil {
			return Receipt{}, err
		}
	}
	return Receipt{ID: id, Revision: next, Outcome: "observed"}, nil
}

// A full observation can close the last current retirement marker while its
// latest immutable retirement record remains retained. If native execution
// later reintroduces that missing parent, preserve its retired queue status.
// Existing parents are left under explicit queue control, including parents
// made visible by a deliberate queue-edit reactivation.
func preserveRetiredNativeQueueEntry(ctx context.Context, tx *sql.Tx, write *historySnapshotWrite, number int64) error {
	var parentExists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_pulls WHERE project_id=? AND number=?)`, write.project, number).Scan(&parentExists); err != nil {
		return err
	}
	if parentExists {
		return nil
	}
	var markerExists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_retired WHERE project_id=? AND number=?)`, write.project, number).Scan(&markerExists); err != nil {
		return err
	}
	if markerExists {
		return nil
	}
	var reason string
	err := tx.QueryRowContext(ctx, `SELECT reason FROM review_retired_versions WHERE project_id=? AND number=? ORDER BY version_revision DESC LIMIT 1`, write.project, number).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !oneOf(reason, "superseded", "defunct") {
		return historyInconsistent()
	}
	var position int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1)+1 FROM review_current_retired WHERE project_id=?`, write.project).Scan(&position); err != nil {
		return err
	}
	return write.retired(ctx, tx, number, position, reason)
}

func retainedPullBody(ctx context.Context, tx *sql.Tx, project, previous string, number int64) ([]any, int, error) {
	body := make([]any, len(historyPullRecord.body))
	targets := make([]any, 0, len(body)+1)
	for i := range body {
		targets = append(targets, &body[i])
	}
	var position int
	targets = append(targets, &position)
	err := tx.QueryRowContext(ctx, "SELECT "+strings.Join(historyPullRecord.body, ",")+",position FROM review_pulls WHERE project_id=? AND snapshot_id=? AND number=?", project, previous, number).Scan(targets...)
	return body, position, err
}

func nativePullBody(ctx context.Context, tx *sql.Tx, project, previous string, pull PullInput, partialBranches bool) ([]any, int, bool, error) {
	body, position, err := retainedPullBody(ctx, tx, project, previous, pull.Number)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, false, err
	}
	metadataJSON, metadataErr := inheritedPullMetadata(body, pull)
	if metadataErr != nil {
		return nil, 0, false, metadataErr
	}
	if partialBranches {
		metadata, err := ReadPullMetadata(metadataJSON, pull.State)
		if err != nil {
			return nil, 0, false, err
		}
		metadata.Branches = nil
		metadataJSON = mustJSON(metadata)
	}
	lifecycleChanged := errors.Is(err, sql.ErrNoRows) || body[1] != pull.State
	body[12] = metadataJSON
	complete := any(int64(0))
	if err == nil && body[2] == pull.HeadSHA {
		complete = body[7]
	}
	if errors.Is(err, sql.ErrNoRows) {
		if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position),-1)+1 FROM review_current_pulls WHERE project_id=?", project).Scan(&position); err != nil {
			return nil, 0, false, err
		}
		body[8], body[9], body[10], body[11], body[13] = int64(0), int64(0), "[]", "[]", int64(1)
	}
	body[0], body[1], body[2], body[3], body[4], body[5], body[6], body[7] = pull.Title, pull.State, pull.HeadSHA, pull.BaseRef, pull.BaseSHA, pull.CIState, pull.Mergeability, complete
	return body, position, lifecycleChanged, nil
}

func appendNativeRun(ctx context.Context, tx *sql.Tx, write *historySnapshotWrite, number int64, run RunInput) error {
	var existing int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_run_versions WHERE project_id=? AND source=? AND source_run_id=?)`, write.project, nativeSource, run.SourceRunID).Scan(&existing); err != nil {
		return err
	}
	if existing != 0 {
		return core.Fail("observation_conflict", "A native captured run already exists; append decisions without replacing source evidence.", 409)
	}
	// No run has been staged yet. Use the indexed current placement table
	// so retained history is not traversed merely to append the next run.
	order, err := allocatePhysicalRunOrder(ctx, tx, write.project, number, write.revision)
	if err != nil {
		return err
	}
	return write.run(ctx, tx, nativeSource, number, order, run)
}

func publishNativeAttempt(ctx context.Context, tx *sql.Tx, write *historySnapshotWrite, previousSnapshot, stagedSnapshot string, number int64, a Attempt) error {
	if a.SourceRunID != "" {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM review_runs WHERE project_id=? AND snapshot_id=? AND pull_number=? AND id=? AND source=? AND source_run_id=? AND channel=? AND head_sha=?`, write.project, stagedSnapshot, number, runOpaqueID(write.project, nativeSource, a.SourceRunID), nativeSource, a.SourceRunID, a.Channel, a.HeadSHA).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return validationError("A native attempt must link to its own captured run on this PR.")
		}
	}
	var position int
	// No attempt has been staged yet. Resolve an existing attempt's position
	// from the prior workspace snapshot, rather than traversing retained intervals
	// at the new snapshot revision. For a new attempt, use the indexed current
	// placement table directly; it still reflects the old workspace at this point.
	err := tx.QueryRowContext(ctx, `SELECT position FROM review_attempts WHERE project_id=? AND snapshot_id=? AND source=? AND source_attempt_id=?`, write.project, previousSnapshot, nativeSource, a.SourceAttemptID).Scan(&position)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) {
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1)+1 FROM review_current_attempts WHERE project_id=? AND pull_number=?`, write.project, number).Scan(&position); err != nil {
			return err
		}
	}
	return write.attempt(ctx, tx, nativeSource, number, position, a)
}

func rebuildNativeSummary(ctx context.Context, tx *sql.Tx, write *historySnapshotWrite, snapshot string, number int64, position int, body []any) error {
	totals, err := write.prospectiveTotals(ctx, tx, number)
	if err != nil {
		return err
	}
	return rebuildCurrentSummary(ctx, tx, write, snapshot, number, position, body, totals, false)
}

func rebuildCurrentSummary(ctx context.Context, tx *sql.Tx, write *historySnapshotWrite, snapshot string, number int64, position int, body []any, totals summaryTotals, preserveCompleteness bool) error {
	if err := validateCurrentSummaryFront(ctx, write.historyRead(tx), write.project, number); err != nil {
		return err
	}
	runs, err := write.recentCurrentRuns(ctx, write.historyRead(tx), number)
	if err != nil {
		return err
	}
	attempts, err := write.latestCurrentAttempts(ctx, write.historyRead(tx), number)
	if err != nil {
		return err
	}
	if totals.incomplete != 0 && !preserveCompleteness {
		body[7] = int64(0)
	}
	body[8], body[9], body[10], body[11] = totals.runs, totals.attempts, mustJSON(runs), mustJSON(attempts)
	return write.pull(ctx, tx, number, position, body)
}
