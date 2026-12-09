package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/publicsite"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/strictjson"
)

const (
	maxQueuePulls       = 100
	maxPullRuns         = 100
	maxSnapshotRuns     = 200
	maxPullAttempts     = 100
	maxSnapshotAttempts = 200
	maxRunFindings      = 100
	maxSnapshotFindings = 1000
	maxObservationBytes = 256 << 10
)

func validateObservation(req *ObservationRequest) error {
	return validateObservationWithRetainedTime(req, false)
}

// A trusted recovery may carry forward an already admitted observation time.
// It still checks the timestamp's shape and every ordinary record invariant.
func validateObservationWithRetainedTime(req *ObservationRequest, retainedTime bool) error {
	if req.ExpectedRevision == nil || *req.ExpectedRevision < 0 || req.RepositoryID <= 0 || !validText(req.Source, 128, true) {
		return validationError("Provide an expected revision, repository identity and bounded source label.")
	}
	observed, err := parseTimestamp(req.ObservedAt, true)
	if err != nil || !retainedTime && observed.After(time.Now().Add(5*time.Minute)) {
		return validationError("observed_at must be a valid RFC3339Nano timestamp no more than five minutes in the future.")
	}
	if req.Queue == nil {
		req.Queue = []PullInput{}
	}
	if req.Retired == nil {
		req.Retired = []RetiredPull{}
	}
	return validateObservationContent(req.Queue, req.Retired, true)
}

// validateObservationContent shares record admission without inventing retained
// links. Complete observations require every linked run in their own document;
// additive transfer resolves links against its retained destination separately.
func validateObservationContent(queue []PullInput, retirements []RetiredPull, requireIncludedLinks bool) error {
	return validateObservationRecords(queue, retirements, requireIncludedLinks, false)
}

// compareRetainedObserver is used only for the reserved additive Hosted group.
// Its admission checks equality with exact retained rows and its writer skips
// the entire group; this does not authorize another producer to write proof.
func validateObservationRecords(queue []PullInput, retirements []RetiredPull, requireIncludedLinks, compareRetainedObserver bool) error {
	if len(queue) > maxQueuePulls || len(retirements) > maxQueuePulls {
		return validationError("The observation exceeds the bounded queue or retirement count.")
	}
	var runCount, attemptCount, findingCount int
	pullNumbers := make(map[int64]struct{}, len(queue))
	runIDs := make(map[string]struct{})
	attemptIDs := make(map[string]struct{})
	for pullIndex := range queue {
		pull := &queue[pullIndex]
		if pull.Number < 1 || pull.Number > 2147483647 {
			return validationError("Pull request numbers must be positive 32-bit values.")
		}
		if _, exists := pullNumbers[pull.Number]; exists {
			return validationError("Pull request numbers must be unique within an observation.")
		}
		pullNumbers[pull.Number] = struct{}{}
		if !validText(pull.Title, 500, true) || !oneOf(pull.State, "open", "merged", "closed", "unknown") ||
			!validSHA(pull.HeadSHA) || !validText(pull.BaseRef, 256, false) || !validSHA(pull.BaseSHA) ||
			!oneOf(pull.CIState, "unknown", "pending", "success", "failure", "not_required") ||
			!oneOf(pull.Mergeability, "unknown", "mergeable", "conflicting") {
			return validationError("A pull request contains invalid identity, state or summary fields.")
		}
		if err := pullMetadata(*pull).Validate(pull.State); err != nil {
			return err
		}
		if pull.Runs == nil {
			pull.Runs = []RunInput{}
		}
		if pull.Attempts == nil {
			pull.Attempts = []Attempt{}
		}
		if len(pull.Runs) > maxPullRuns || len(pull.Attempts) > maxPullAttempts {
			return validationError("A pull request exceeds its bounded run or attempt count.")
		}
		runCount += len(pull.Runs)
		attemptCount += len(pull.Attempts)
		if runCount > maxSnapshotRuns || attemptCount > maxSnapshotAttempts {
			return validationError("The observation exceeds the bounded run or attempt count.")
		}
		localRuns := make(map[string]struct{}, len(pull.Runs))
		for runIndex := range pull.Runs {
			run := &pull.Runs[runIndex]
			if !validText(run.SourceRunID, 256, true) || !oneOf(run.Channel, "cli", "hosted", "manual", "subagent") ||
				!validSHA(run.HeadSHA) || !validText(run.Reviewer, 128, false) || !validText(run.Scope, 128, true) ||
				!oneOf(run.Outcome, "completed", "active", "prepared", "posting", "failed", "cancelled", "rate_limited", "uncertain", "unknown") ||
				run.Found < 0 || run.Accepted < 0 || run.Routed < 0 || run.Accepted > run.Found-run.Routed ||
				(run.Complete && int64(len(run.Findings)) != run.Found) || int64(len(run.Findings)) > run.Found {
				return validationError("A review run contains invalid identity, state, count or finding fields.")
			}
			if _, exists := runIDs[run.SourceRunID]; exists {
				return validationError("source_run_id values must be unique within the observation source.")
			}
			runIDs[run.SourceRunID] = struct{}{}
			localRuns[run.SourceRunID] = struct{}{}
			if run.CoverageLimits == nil {
				run.CoverageLimits = []string{}
			}
			if len(run.CoverageLimits) > 16 {
				return validationError("A review run exceeds its bounded coverage limit count.")
			}
			for _, coverageLimit := range run.CoverageLimits {
				if !validText(coverageLimit, 1024, true) {
					return validationError("A review run contains an invalid coverage limit.")
				}
			}
			if run.Findings == nil {
				run.Findings = []Finding{}
			}
			if len(run.Findings) > maxRunFindings {
				return validationError("A review run exceeds its bounded finding count.")
			}
			findingCount += len(run.Findings)
			if findingCount > maxSnapshotFindings {
				return validationError("The observation exceeds the bounded finding count.")
			}
			if err := validateRunTimes(*run); err != nil {
				return err
			}
			titleLimit := 500
			if run.Channel == "cli" {
				titleLimit = reviewprovider.MaxFindingTitleBytes
			}
			seenFindings := make(map[string]struct{}, len(run.Findings))
			for _, finding := range run.Findings {
				if !validText(finding.SourceFindingID, 256, true) || !validText(finding.Title, titleLimit, true) ||
					!validText(finding.Detail, 16<<10, false) || !oneOf(finding.Severity, "info", "low", "medium", "high", "critical", "unknown") ||
					!oneOf(finding.Disposition, "unadjudicated", "accepted", "routed", "rejected") ||
					!validText(finding.DecisionReason, 2<<10, false) || !validText(finding.Actor, 128, false) ||
					!validSHA(finding.FixSHA) || !validText(finding.ProofNote, 2<<10, false) {
					return validationError("A finding contains invalid identity, content or disposition fields.")
				}
				if _, exists := seenFindings[finding.SourceFindingID]; exists {
					return validationError("source_finding_id values must be unique within a run.")
				}
				seenFindings[finding.SourceFindingID] = struct{}{}
				if finding.Route != nil && (finding.Disposition != "routed" || !validFindingRoute(finding.Route, pull.Number, false)) {
					return validationError("A finding route must retain bounded receiving identity, disposition and proof.")
				}
				if finding.OperationalProof != nil {
					if !compareRetainedObserver {
						return validationError("Operational proof must be recorded through native adjudication.")
					}
					if run.Channel != "hosted" || finding.Disposition != "accepted" || finding.FixSHA != "" ||
						finding.ProofNote != "" || finding.ResolvedAt != "" || !ValidOperationalProof(finding.OperationalProof) {
						return validationError("An observer comparison requires a valid retained operational proof.")
					}
				}
				if ((finding.FixSHA != "" || finding.ProofNote != "") && finding.Disposition != "accepted") || (finding.ResolvedAt != "" && finding.FixSHA == "") {
					return validationError("Fix evidence must belong to an accepted finding and include its fix SHA.")
				}
				if _, err := parseTimestamp(finding.DecidedAt, false); err != nil {
					return validationError("Finding decision timestamps must be empty or RFC3339Nano.")
				}
				if _, err := parseTimestamp(finding.ResolvedAt, false); err != nil {
					return validationError("Finding resolution timestamps must be empty or RFC3339Nano.")
				}
			}
		}
		for _, attempt := range pull.Attempts {
			if !validText(attempt.SourceAttemptID, 256, true) || !oneOf(attempt.Channel, "cli", "hosted", "manual", "subagent") ||
				!validSHA(attempt.HeadSHA) || !oneOf(attempt.State, "prepared", "preparing", "held", "posting", "active", "completed", "failed", "cancelled", "rate_limited", "uncertain", "unknown") ||
				(attempt.DurationSeconds != nil && *attempt.DurationSeconds < 0) || !validText(attempt.SourceRunID, 256, false) ||
				!validText(attempt.TriggerID, 128, false) || !validText(attempt.ProviderReviewID, 128, false) || !ValidAttemptReason(attempt.State, attempt.Reason) {
				return validationError("A review attempt contains invalid identity, state or time fields.")
			}
			if _, exists := attemptIDs[attempt.SourceAttemptID]; exists {
				return validationError("source_attempt_id values must be unique within the observation source.")
			}
			attemptIDs[attempt.SourceAttemptID] = struct{}{}
			if requireIncludedLinks && attempt.SourceRunID != "" {
				if _, exists := localRuns[attempt.SourceRunID]; !exists {
					return validationError("An attempt source_run_id must refer to a run on the same pull request.")
				}
			}
			if err := validateAttemptTimes(attempt); err != nil {
				return err
			}
		}
	}
	retired := make(map[int64]struct{}, len(retirements))
	for _, entry := range retirements {
		if entry.Number < 1 || entry.Number > 2147483647 || !oneOf(entry.Reason, "superseded", "defunct") {
			return validationError("Retired pull requests require a valid number and reason.")
		}
		if _, exists := retired[entry.Number]; exists {
			return validationError("Retired pull request numbers must be unique.")
		}
		if _, stillQueued := pullNumbers[entry.Number]; stillQueued {
			return validationError("A pull request cannot be both queued and retired.")
		}
		retired[entry.Number] = struct{}{}
	}
	return nil
}

func validateRunTimes(run RunInput) error {
	start, startErr := parseTimestamp(run.StartedAt, false)
	finish, finishErr := parseTimestamp(run.FinishedAt, false)
	if startErr != nil || finishErr != nil || (run.StartedAt != "" && run.FinishedAt != "" && finish.Before(start)) {
		return validationError("Review run timestamps must be empty or valid, ordered RFC3339Nano values.")
	}
	if run.Outcome == "completed" {
		if run.StartedAt == "" || run.FinishedAt == "" {
			return validationError("Completed review runs require ordered start and finish timestamps.")
		}
	} else if run.Complete && (run.StartedAt == "" || run.FinishedAt == "") {
		return validationError("Complete review runs require ordered start and finish timestamps.")
	}
	return nil
}

func validateAttemptTimes(attempt Attempt) error {
	start, startErr := parseTimestamp(attempt.StartedAt, false)
	finish, finishErr := parseTimestamp(attempt.FinishedAt, false)
	if startErr != nil || finishErr != nil || (attempt.FinishedAt != "" && attempt.StartedAt != "" && finish.Before(start)) {
		return validationError("Review attempt timestamps must be valid and ordered.")
	}
	if attempt.State == "completed" && (attempt.StartedAt == "" || attempt.FinishedAt == "") {
		return validationError("Completed attempts require start and finish timestamps.")
	}
	return nil
}

func validText(value string, maxBytes int, nonblank bool) bool {
	if len(value) > maxBytes || !utf8.ValidString(value) || nonblank && strings.TrimSpace(value) == "" {
		return false
	}
	for _, r := range value {
		if r == 0x7f || r < 0x20 && r != '\t' && r != '\r' && r != '\n' {
			return false
		}
	}
	return true
}

func validSHA(value string) bool {
	if value == "" {
		return true
	}
	if len(value) != 40 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func oneOf(value string, options ...string) bool {
	for _, option := range options {
		if value == option {
			return true
		}
	}
	return false
}

func parseTimestamp(value string, required bool) (time.Time, error) {
	if value == "" {
		if required {
			return time.Time{}, errors.New("timestamp required")
		}
		return time.Time{}, nil
	}
	if !validText(value, 64, true) {
		return time.Time{}, errors.New("invalid timestamp")
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed, nil
}

func validationError(message string) error {
	return core.Fail("validation_failed", message, http.StatusBadRequest)
}

func runOpaqueID(projectID, source, sourceRunID string) string {
	sum := sha256.Sum256([]byte(projectID + "\x00" + source + "\x00" + sourceRunID))
	return "review_run_" + hex.EncodeToString(sum[:])[:32]
}

func appendObservation(store *core.Store, w http.ResponseWriter, r *http.Request) {
	scope, err := store.AdminScope(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var req ObservationRequest
	if err := core.ReadJSON(w, r, &req); err != nil {
		core.WriteError(w, err)
		return
	}
	requestBytes, err := normalizeObservation(&req)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	key, err := core.IdempotencyKey(r, "validation_failed")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	result, err := recordObservation(r.Context(), store, scope, key, req, requestBytes)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusCreated, json.RawMessage(result))
}

// normalizeObservation is the canonical normalization used by direct and guided
// imports. In particular, retain source text, timestamp spelling and array order.
func normalizeObservation(req *ObservationRequest) ([]byte, error) {
	if err := validateObservation(req); err != nil {
		return nil, err
	}
	body, err := json.Marshal(req)
	if err != nil || len(body) > maxObservationBytes {
		return nil, validationError("The normalized observation exceeds 256 KiB.")
	}
	return body, nil
}

func recordObservation(ctx context.Context, store *core.Store, scope core.Scope, key string, req ObservationRequest, requestBytes []byte) (json.RawMessage, error) {
	payloadHash := sha256.Sum256(requestBytes)
	return store.Mutate(ctx, scope, core.Mutation{
		Operation: "reviews.observe", Target: "workspace", Key: key, Request: req,
	}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		currentRevision, unchanged, stable, err := admitObservationWithRepeat(ctx, tx, scope.ProjectID, req)
		if err != nil {
			return nil, err
		}
		nextRevision := currentRevision + 1
		snapshotID := core.NewID("review_snapshot")
		recordedAt := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_snapshots
			(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256)
			VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID, snapshotID, nextRevision, req.RepositoryID, req.Source,
			req.ObservedAt, recordedAt, hex.EncodeToString(payloadHash[:])); err != nil {
			return nil, err
		}
		write := newHistorySnapshotWrite(scope.ProjectID, nextRevision)
		if !unchanged {
			if err := write.observationWithLayout(ctx, tx, req, stable); err != nil {
				return nil, err
			}
		}
		if err := write.applyCurrent(ctx, tx, snapshotID, currentRevision); err != nil {
			return nil, err
		}
		if err := core.AppendEvent(ctx, tx, scope, "review.observed", snapshotID, nextRevision,
			map[string]any{"snapshot_id": snapshotID, "queue_count": len(req.Queue)}); err != nil {
			return nil, err
		}
		if err := publicsite.Refresh(ctx, tx, scope.ProjectID, PublicSiteReviewFacts); err != nil {
			return nil, err
		}
		return Receipt{ID: snapshotID, Revision: nextRevision, Outcome: "observed"}, nil
	})
}

// admitObservation performs only SELECTs so preview and apply use the same
// destination guards, each within its own authorized snapshot.
func admitObservation(ctx context.Context, tx *sql.Tx, projectID string, req ObservationRequest) (int64, error) {
	revision, _, _, err := admitObservationWithRepeat(ctx, tx, projectID, req)
	return revision, err
}

func admitObservationWithRepeat(ctx context.Context, tx *sql.Tx, projectID string, req ObservationRequest) (int64, bool, bool, error) {
	var repositoryID int64
	if err := tx.QueryRowContext(ctx, "SELECT github_repository_id FROM projects WHERE id=?", projectID).Scan(&repositoryID); err != nil {
		return 0, false, false, err
	}
	if repositoryID != req.RepositoryID {
		return 0, false, false, validationError("repository_id does not match the configured project repository.")
	}
	currentRevision, currentSnapshot, currentObserved, currentSource, currentDigest := int64(0), "", "", "", ""
	err := tx.QueryRowContext(ctx, `SELECT w.revision,w.snapshot_id,s.observed_at,s.source,s.payload_sha256
		FROM review_workspace w JOIN review_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id
		WHERE w.project_id=?`, projectID).Scan(&currentRevision, &currentSnapshot, &currentObserved, &currentSource, &currentDigest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		currentRevision, currentSnapshot, currentObserved = 0, "", ""
	}
	if *req.ExpectedRevision != currentRevision {
		return 0, false, false, &core.Error{Code: "revision_conflict", Message: "The review observation revision changed.", Status: http.StatusConflict, Details: map[string]int64{"current_revision": currentRevision}}
	}
	if currentRevision == int64(^uint64(0)>>1) {
		return 0, false, false, core.Fail("revision_exhausted", "The review workspace revision cannot advance further.", http.StatusConflict)
	}
	observed, _ := parseTimestamp(req.ObservedAt, true)
	if currentObserved != "" {
		previous, parseErr := parseTimestamp(currentObserved, true)
		if parseErr != nil {
			return 0, false, false, core.Fail("storage_unavailable", "The stored review observation timestamp is invalid.", http.StatusInternalServerError)
		}
		if observed.Before(previous) {
			return 0, false, false, core.Fail("stale_observation", "The observation is older than the current project snapshot.", http.StatusConflict)
		}
	}
	unchanged := matchesAdjacentDeliveryPayload(req, currentRevision, currentObserved, currentSource, currentDigest)
	stable := false
	if !unchanged {
		previousPulls, previouslyRetired, retiredOrder, positionsMatch, err := queueNumbersForSnapshot(ctx, tx, projectID, currentSnapshot)
		if err != nil {
			return 0, false, false, err
		}
		if err := validateRetirements(previousPulls, previouslyRetired, req.Queue, req.Retired); err != nil {
			return 0, false, false, err
		}
		stable = positionsMatch && len(previousPulls) == len(req.Queue) && len(retiredOrder) == len(req.Retired)
		if stable {
			for i, n := range previousPulls {
				if req.Queue[i].Number != n {
					stable = false
					break
				}
			}
		}
		if stable {
			for i, n := range retiredOrder {
				if req.Retired[i].Number != n {
					stable = false
					break
				}
			}
		}

	}
	reads := newHistoryReads(tx)
	defer reads.close()
	if req.Source == externalHostedSource {
		return 0, false, false, transferNativeConflict()
	}
	pending, err := PendingExternalHosted(ctx, reads, projectID, repositoryID, 0, 1)
	if err != nil {
		return 0, false, false, err
	}
	if len(pending) != 0 {
		return 0, false, false, core.Fail("external_hosted_pending", "Settle the pending manual Hosted results before replacing the review history snapshot.", http.StatusConflict)
	}
	if err := guardSubagentImport(ctx, reads, projectID, req.Source, req.Queue); err != nil {
		return 0, false, false, err
	}
	// A worker-only full replacement cannot present other producers' runs or attempts.
	// Preserve mixed history; exact worker copies can use additive transfer.
	if req.Source == subagentSource {
		basis, err := runOrderBasisInstalled(ctx, reads)
		if err != nil {
			return 0, false, false, err
		}
		if basis {
			var nonworker bool
			if err := reads.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM review_delivery_child_candidates WHERE project_id=?1)
 OR EXISTS(SELECT 1 FROM review_current_attempts WHERE project_id=?1 AND source<?2)
 OR EXISTS(SELECT 1 FROM review_current_attempts WHERE project_id=?1 AND source>?2)`, projectID, subagentSource).Scan(&nonworker); err != nil {
				return 0, false, false, err
			}
			if nonworker {
				return 0, false, false, core.Fail("observation_conflict", "A worker-only observation cannot replace mixed review history. Use an additive transfer for retained worker reports.", http.StatusConflict)
			}
		}
	}
	if req.Source == nativeSource {
		if err := guardNativeOperationalProofReplacement(ctx, reads, projectID, req.Queue); err != nil {
			return 0, false, false, err
		}
	}
	if err := validateFinalizedCounts(ctx, reads, projectID, req.Source, req.Queue); err != nil {
		return 0, false, false, err
	}
	return currentRevision, unchanged, stable, nil
}

// The immediately preceding snapshot's ordinary request digest is a proof of
// the identical Delivery payload, not a caller-supplied unchanged flag. A
// different queue, retirement, producer, or intervening publication falls back
// to the normal membership/admission path. Replay and native/provider guards
// still run outside this optimization.
func matchesAdjacentDeliveryPayload(req ObservationRequest, revision int64, observed, source, digest string) bool {
	if revision <= 0 || observed == "" || req.Source != source || source == nativeSource || source == externalHostedSource || len(digest) != 64 {
		return false
	}
	prev := revision - 1
	req.ExpectedRevision = &prev
	req.ObservedAt = observed
	encoded, err := json.Marshal(req)
	if err != nil {
		return false
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]) == digest
}

// Queue edits retain retired parents for detail/history. Full replacement only
// requires reasons for newly hidden visible entries, while current retirement
// markers remain valid explicit targets even after their parent was omitted.
func queueNumbersForSnapshot(ctx context.Context, tx *sql.Tx, projectID, snapshotID string) ([]int64, map[int64]bool, []int64, bool, error) {
	retired := make(map[int64]bool)
	if snapshotID == "" {
		return []int64{}, retired, nil, true, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT number,0,position FROM review_pulls WHERE project_id=? AND snapshot_id=? AND delivery_selected=1
 UNION ALL SELECT number,1,position FROM review_retired_pulls WHERE project_id=? AND snapshot_id=? ORDER BY 2,3`, projectID, snapshotID, projectID, snapshotID)
	if err != nil {
		return nil, nil, nil, false, err
	}
	defer rows.Close()
	out := make([]int64, 0)
	var retiredOrder []int64
	dense := true
	for rows.Next() {
		var number, position int64
		var isRetired bool
		if err := rows.Scan(&number, &isRetired, &position); err != nil {
			return nil, nil, nil, false, err
		}
		if isRetired {
			dense = dense && position == int64(len(retiredOrder))
			retiredOrder = append(retiredOrder, number)
			retired[number] = true
		} else {
			out = append(out, number)
		}
	}
	return out, retired, retiredOrder, dense, rows.Err()
}

func validateRetirements(previous []int64, previouslyRetired map[int64]bool, queue []PullInput, retired []RetiredPull) error {
	queued := make(map[int64]struct{}, len(queue))
	for _, pull := range queue {
		queued[pull.Number] = struct{}{}
	}
	retiredSet := make(map[int64]string, len(retired))
	for _, item := range retired {
		retiredSet[item.Number] = item.Reason
	}
	previousSet := make(map[int64]struct{}, len(previous))
	for number := range previouslyRetired {
		previousSet[number] = struct{}{}
	}
	for _, number := range previous {
		previousSet[number] = struct{}{}
		_, remains := queued[number]
		_, noted := retiredSet[number]
		if !remains && !noted && !previouslyRetired[number] {
			return validationError("Every removed queue entry requires an explicit retirement reason.")
		}
	}
	for number := range retiredSet {
		if _, existed := previousSet[number]; !existed {
			return validationError("A retirement must refer to an entry in the previous queue snapshot.")
		}
		if _, remains := queued[number]; remains {
			return validationError("A pull request cannot be both queued and retired.")
		}
	}
	return nil
}

const finalizedRunQuery = `SELECT version_revision,pull_number,channel,head_sha,reviewer,scope,found,accepted,routed,id FROM review_run_versions
 WHERE project_id=? AND source=? AND source_run_id=? AND finalized=1 ORDER BY version_revision DESC LIMIT 1`

func validateFinalizedCounts(ctx context.Context, q HistoryQuery, projectID, source string, queue []PullInput) error {
	for _, pull := range queue {
		for _, run := range pull.Runs {
			var channel, headSHA, reviewer, scope, runID string
			var version, pullNumber, found, accepted, routed int64
			err := q.QueryRowContext(ctx, finalizedRunQuery, projectID, source, run.SourceRunID).Scan(&version, &pullNumber, &channel, &headSHA, &reviewer, &scope, &found, &accepted, &routed, &runID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if found != run.Found || accepted != run.Accepted || routed != run.Routed || !run.Finalized ||
				pullNumber != pull.Number || channel != run.Channel || headSHA != run.HeadSHA || reviewer != run.Reviewer || scope != run.Scope {
				return core.Fail("observation_conflict", "Finalized source run identity and counts cannot be changed or reopened.", http.StatusConflict)
			}
			// Every admitted finalized copy retains all previously known findings.
			// The latest finalized copy therefore carries their cumulative identity
			// and text, even when intervening snapshots omitted the run entirely.
			if err := validateFinalizedFindings(ctx, q, projectID, version, pullNumber, runID, run.Findings); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateFinalizedFindings(ctx context.Context, q HistoryQuery, projectID string, version, pullNumber int64, runID string, current []Finding) error {
	currentByID := make(map[string]Finding, len(current))
	for _, finding := range current {
		currentByID[finding.SourceFindingID] = finding
	}
	rows, err := q.QueryContext(ctx, `SELECT f.source_finding_id,t.title,t.detail,f.operational_proof_json <> 'null' FROM review_finding_versions f`+historyFindingTextJoin+`
		WHERE f.project_id=? AND f.run_version_revision=? AND f.pull_number=? AND f.run_id=?`, projectID, version, pullNumber, runID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, title, detail string
		var nativeProof bool
		if err := rows.Scan(&id, &title, &detail, &nativeProof); err != nil {
			return err
		}
		// Imported observations cannot author native proof or replace a
		// finalized copy by silently dropping its retained proof.
		if nativeProof {
			return transferNativeConflict()
		}
		finding, exists := currentByID[id]
		if !exists || finding.Title != title || finding.Detail != detail {
			return core.Fail("observation_conflict", "Finalized source finding identities and text cannot be replaced or removed.", http.StatusConflict)
		}
	}
	return rows.Err()
}

func summarizeRun(projectID, source string, pullNumber int64, run RunInput) RunSummary {
	fixed := int64(0)
	for _, finding := range run.Findings {
		if finding.FixSHA != "" || finding.OperationalProof != nil {
			fixed++
		}
	}
	return RunSummary{Source: source, ID: runOpaqueID(projectID, source, run.SourceRunID), PullNumber: pullNumber,
		SourceRunID: run.SourceRunID, Channel: run.Channel, HeadSHA: run.HeadSHA, Reviewer: run.Reviewer,
		Scope: run.Scope, Outcome: run.Outcome, Attributable: run.Attributable, Complete: run.Complete,
		StartedAt: run.StartedAt, FinishedAt: run.FinishedAt, Found: run.Found, Accepted: run.Accepted,
		Routed: run.Routed, Finalized: run.Finalized, Fixed: fixed, CoverageLimits: run.CoverageLimits}
}

func latestAttempts(attempts []Attempt) []AttemptSummary {
	byChannel := make(map[string]Attempt)
	order := map[string]int{}
	for index, item := range attempts {
		old, exists := byChannel[item.Channel]
		candidate, previous := attemptOrder(item), attemptOrder(old)
		if !exists || candidate.After(previous) || candidate.Equal(previous) && index > order[item.Channel] {
			byChannel[item.Channel] = item
			order[item.Channel] = index
		}
	}
	result := make([]AttemptSummary, 0, len(byChannel))
	for _, channel := range []string{"hosted", "cli", "manual", "subagent"} {
		if item, ok := byChannel[channel]; ok {
			result = append(result, AttemptSummary(item))
		}
	}
	return result
}

func attemptOrder(item Attempt) time.Time {
	start, _ := parseTimestamp(item.StartedAt, false)
	finish, _ := parseTimestamp(item.FinishedAt, false)
	if finish.After(start) {
		return finish
	}
	return start
}

func mustJSON(value any) string { data, _ := json.Marshal(value); return string(data) }

var findingRouteID = regexp.MustCompile(`^review_route_[0-9a-f]{32}$`)
var findingRouteActor = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func validFindingRoute(route *FindingRoute, sourcePull int64, native bool) bool {
	if route == nil || !findingRouteID.MatchString(route.ID) || route.TargetPullNumber < 0 || route.TargetPullNumber > 2147483647 || sourcePull > 0 && route.TargetPullNumber == sourcePull || route.Revision < 1 || !oneOf(route.State, "active", "superseded") || native && route.State != "active" || !oneOf(route.Disposition, "unadjudicated", "accepted", "rejected") || !nativeAdjudicationText(route.Reason, 2048, false) || !nativeAdjudicationText(route.Actor, 128, false) || !nativeAdjudicationText(route.ProofNote, 2048, false) {
		return false
	}
	if route.Disposition == "unadjudicated" {
		return route.Reason == "" && route.Actor == "" && route.DecidedAt == "" && route.FixSHA == "" && route.ProofNote == "" && route.FixedAt == ""
	}
	if strings.TrimSpace(route.Reason) == "" || !findingRouteActor.MatchString(route.Actor) || !nativeAdjudicationTime(route.DecidedAt) {
		return false
	}
	if route.FixSHA == "" {
		return route.ProofNote == "" && route.FixedAt == ""
	}
	return route.TargetPullNumber > 0 && route.State == "active" && route.Disposition == "accepted" && len(route.FixSHA) == 40 && validSHA(route.FixSHA) && strings.TrimSpace(route.ProofNote) != "" && nativeAdjudicationTime(route.FixedAt)
}

func decodeFindingRoute(body string, sourcePull int64) (*FindingRoute, error) {
	if body == "null" {
		return nil, nil
	}
	var route FindingRoute
	if len(body) > 32<<10 || strictjson.Decode([]byte(body), &route) != nil || !validFindingRoute(&route, sourcePull, false) || mustJSON(route) != body {
		return nil, core.Fail("storage_unavailable", "Stored finding route is unavailable.", 500)
	}
	return &route, nil
}
