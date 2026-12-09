package reviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/publicsite"
	"net/http"
)

var externalHostedIdentity = regexp.MustCompile(`^(?:run|publication):[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// PublishExternalHosted retains independently verified provider results only.
// The caller owns collection completeness, original provider identity/head and
// rechecked enrollment. This creates no attempt, native credit or round state.
// changed means one additive archive snapshot was published; repeats are inert.
func PublishExternalHosted(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID, number int64, runs []RunInput) (Receipt, bool, error) {
	return publishExternalHosted(ctx, tx, scope, repositoryID, number, runs, nil)
}

// PublishObservedExternalHosted publishes each verified observer tuple and its
// archive row atomically. No external request can supply this private witness.
func PublishObservedExternalHosted(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID, number int64, runs []RunInput, observed map[string]ExternalHostedIdentityTuple) (Receipt, bool, error) {
	if scope.PrincipalID != externalHostedIdentityActor || observed == nil {
		return Receipt{}, false, externalHostedIdentityUnproven()
	}
	return publishExternalHosted(ctx, tx, scope, repositoryID, number, runs, observed)
}

func publishExternalHosted(ctx context.Context, tx *sql.Tx, scope core.Scope, repositoryID, number int64, runs []RunInput, observed map[string]ExternalHostedIdentityTuple) (Receipt, bool, error) {
	if len(runs) > maxPullRuns {
		return Receipt{}, false, validationError("Select one bounded external hosted batch.")
	}
	visible, err := externalHostedVisible(ctx, tx, scope.ProjectID, repositoryID, number)
	if err != nil || !visible {
		return Receipt{}, false, err
	}
	cutoff, err := readExternalHostedFrontier(ctx, tx, scope.ProjectID, repositoryID, number)
	if errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, false, transferConflict("Initialize hosted discovery before collecting provider results.")
	}
	if err != nil {
		return Receipt{}, false, err
	}
	var previous, observedAt string
	var revision int64
	if err = tx.QueryRowContext(ctx, `SELECT w.snapshot_id,w.revision,s.observed_at FROM review_workspace w JOIN review_snapshots s ON s.project_id=w.project_id AND s.snapshot_id=w.snapshot_id WHERE w.project_id=?`, scope.ProjectID).Scan(&previous, &revision, &observedAt); err != nil {
		return Receipt{}, false, err
	}
	current := Receipt{ID: previous, Revision: revision, Outcome: "observed"}
	old, position, err := retainedTransferPullBody(ctx, tx, scope.ProjectID, number)
	if err != nil {
		return Receipt{}, false, err
	}
	// Only retained metadata participates in validation; incoming provider results
	// cannot alter a PR's current title, state, comparison, CI or completeness.
	text := make([]string, 7)
	for i := range text {
		var ok bool
		text[i], ok = old[i].(string)
		if !ok {
			return Receipt{}, false, historyInconsistent()
		}
	}
	p := PullInput{Number: number, Title: text[0], State: text[1], HeadSHA: text[2], BaseRef: text[3], BaseSHA: text[4], CIState: text[5], Mergeability: text[6], Runs: append([]RunInput(nil), runs...)}
	for i := range p.Runs {
		p.Runs[i].Findings = append([]Finding(nil), p.Runs[i].Findings...)
		for j := range p.Runs[i].Findings {
			if p.Runs[i].Findings[j].Disposition == "" {
				p.Runs[i].Findings[j].Disposition = "unadjudicated"
			}
		}
	}
	// Normalize only our copied input, never caller-owned source findings.
	copied := []PullInput{p}
	if err = validateObservationContent(copied, nil, true); err != nil {
		return Receipt{}, false, err
	}
	p = copied[0]
	for _, run := range p.Runs {
		if observed != nil {
			proof, ok := observed[run.SourceRunID]
			if !ok || !proof.Valid() || proof.SourceRunID != run.SourceRunID || proof.HeadSHA != run.HeadSHA {
				return Receipt{}, false, validationError("External Hosted publication lacks its exact bounded observer identity.")
			}
		}
		if !externalHostedIdentity.MatchString(run.SourceRunID) || run.Channel != "hosted" || run.HeadSHA == "" || run.FinishedAt == "" || !run.Complete || run.Outcome != "completed" || run.Finalized || run.Accepted != 0 || run.Routed != 0 {
			return Receipt{}, false, validationError("External hosted results require original provider identity, head and finish without adjudication credit.")
		}
		for _, f := range run.Findings {
			if f.Disposition != "unadjudicated" || f.DecisionReason != "" || f.Actor != "" || f.DecidedAt != "" || f.FixSHA != "" || f.ProofNote != "" || f.ResolvedAt != "" || f.Route != nil || f.OperationalProof != nil {
				return Receipt{}, false, validationError("External discovery cannot supply local finding decisions, routes or fixes.")
			}
		}
	}
	body, err := json.Marshal(p.Runs)
	if err != nil {
		return Receipt{}, false, validationError("External hosted results cannot be encoded.")
	}
	if len(body) > maxRunDetailBytes {
		return Receipt{}, false, core.Fail("workspace_capacity", "External hosted results exceed the bounded trusted run detail size; no history was dropped.", 409)
	}
	var frontier time.Time
	if cutoff != "" {
		frontier, _ = time.Parse(time.RFC3339Nano, cutoff)
	}
	added := make([]RunInput, 0, len(p.Runs))
	for _, run := range p.Runs {
		finished, _ := parseTimestamp(run.FinishedAt, true)
		if finished.IsZero() {
			return Receipt{}, false, validationError("External hosted results require a genuine finish time.")
		}
		if !frontier.IsZero() && !finished.After(frontier) {
			continue
		}
		// This exact identity lookup includes omitted historical/imported versions.
		// No text similarity, current-head assumption or native-evidence aliasing.
		var owner int64
		var channel, head string
		err = tx.QueryRowContext(ctx, `SELECT pull_number,channel,CASE WHEN length(CAST(head_sha AS BLOB))<=40 THEN head_sha END FROM review_run_versions INDEXED BY review_run_versions_external_source WHERE project_id=? AND source_run_id=? LIMIT 1`, scope.ProjectID, run.SourceRunID).Scan(&owner, &channel, &head)
		if err == nil {
			if owner != number || channel != "hosted" || head != run.HeadSHA {
				return Receipt{}, false, transferConflict("A retained external provider identity belongs to different source facts.")
			}
			// Imported history may have reused this ID in another version. A
			// matching first row cannot make contradictory retained identity safe.
			var conflicting bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_run_versions INDEXED BY review_run_versions_external_source WHERE project_id=? AND source_run_id=? AND (pull_number!=? OR channel!='hosted' OR head_sha!=?))`, scope.ProjectID, run.SourceRunID, number, run.HeadSHA).Scan(&conflicting); err != nil {
				return Receipt{}, false, err
			}
			if conflicting {
				return Receipt{}, false, transferConflict("Retained external provider identity has contradictory source facts.")
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Receipt{}, false, err
		}
		added = append(added, run)
	}
	if len(added) == 0 {
		return current, false, nil
	}
	if revision == math.MaxInt64 {
		return Receipt{}, false, core.Fail("revision_exhausted", "The review workspace revision cannot advance further.", 409)
	}
	id := core.NewID("review_snapshot")
	next := revision + 1
	recorded := time.Now().UTC().Format(time.RFC3339Nano)
	digest := sha256.Sum256([]byte(previous + "\x00" + mustJSON(added)))
	if _, err = tx.ExecContext(ctx, `INSERT INTO review_snapshots(project_id,snapshot_id,revision,repository_id,source,observed_at,recorded_at,payload_sha256) VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID, id, next, repositoryID, externalHostedSource, observedAt, recorded, hex.EncodeToString(digest[:])); err != nil {
		return Receipt{}, false, err
	}
	write := newHistorySnapshotWrite(scope.ProjectID, next)
	reads := newHistoryReads(tx)
	defer reads.close()
	write.reads = reads
	order, err := allocatePhysicalRunOrder(ctx, tx, scope.ProjectID, number, next)
	if err != nil {
		return Receipt{}, false, err
	}
	for _, run := range added {
		if err = write.run(ctx, tx, externalHostedSource, number, order, run); err != nil {
			return Receipt{}, false, err
		}
		order++
	}
	if err = rebuildNativeSummary(ctx, tx, write, id, number, position, old); err != nil {
		return Receipt{}, false, err
	}
	if err = write.applyCurrent(ctx, tx, id, revision); err != nil {
		return Receipt{}, false, err
	}
	for _, run := range added {
		if err = checkNativeRunDetail(ctx, tx, scope.ProjectID, id, runOpaqueID(scope.ProjectID, externalHostedSource, run.SourceRunID)); err != nil {
			return Receipt{}, false, err
		}
	}
	eventSequence, err := core.AppendEventSequence(ctx, tx, scope, "review.observed", id, next, map[string]any{"snapshot_id": id, "source": externalHostedSource, "pull_number": number, "imported_history": true, "native_coverage": false})
	if err != nil {
		return Receipt{}, false, err
	}
	if observed != nil {
		for _, run := range added {
			if err := writeExternalHostedIdentity(ctx, tx, scope.ProjectID, id, next, eventSequence, repositoryID, number, observed[run.SourceRunID]); err != nil {
				return Receipt{}, false, err
			}
		}
	}
	if err = publicsite.Refresh(ctx, tx, scope.ProjectID, PublicSiteReviewFacts); err != nil {
		return Receipt{}, false, err
	}
	return Receipt{ID: id, Revision: next, Outcome: "observed"}, true, nil
}

// Archived producer labels were also available to history imports. Only the
// observer's capture event proves the original run came through verification.
const externalHostedCaptureProof = `EXISTS(SELECT 1 FROM events e
 WHERE e.project_id=s.project_id AND e.resource_id=s.snapshot_id AND e.revision=s.revision
 AND e.event_type='review.observed'
 AND json_extract(e.payload_json,'$.source')='github-hosted-observer'
 AND json_extract(e.payload_json,'$.pull_number')=v.pull_number
 AND json_type(e.payload_json,'$.native_coverage')='false')`

var externalHostedRunID = regexp.MustCompile("^review_run_[0-9a-f]{32}$")

// ExternalHostedRunID returns the stable history identity for a provider run.
func ExternalHostedRunID(project, sourceID string) string {
	if !externalHostedIdentity.MatchString(sourceID) {
		return ""
	}
	return runOpaqueID(project, externalHostedSource, sourceID)
}

// PendingExternalHosted reads bounded IDs from the current membership of one
// PR. Superseded observer copies of native captures do not become obligations.
func PendingExternalHosted(ctx context.Context, q HistoryQuery, project string, repository, pull int64, limit int) ([]string, error) {
	if limit < 0 {
		return nil, validationError("Pending Hosted run limit must not be negative.")
	}
	condition := ""
	args := []any{project, externalHostedSource, repository}
	if pull != 0 {
		condition = " AND c.pull_number=?"
		args = append(args, pull)
	}
	args = append(args, limit)
	rows, err := q.QueryContext(ctx, `SELECT v.id
 FROM review_current_runs c
 JOIN review_run_memberships m ON m.project_id=c.project_id AND m.id=c.id AND m.start_revision=c.start_revision
 JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=(
   SELECT min(initial.version_revision) FROM review_run_versions initial WHERE initial.project_id=v.project_id AND initial.id=v.id)
 WHERE c.project_id=? AND v.source=? AND v.channel='hosted'
 AND v.complete=1 AND v.attributable=1 AND v.outcome='completed' AND v.finalized=0 AND s.repository_id=? AND `+
		externalHostedCaptureProof+condition+` ORDER BY c.run_order LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func ExternalHostedSettlementRun(ctx context.Context, tx *sql.Tx, project string, repository, pull int64, id string) (RunDetailResponse, error) {
	detail, err := externalHostedArchiveRun(ctx, tx, project, repository, pull, id)
	if err == nil && detail.Run.Finalized {
		return RunDetailResponse{}, nativeAdjudicationConflict()
	}
	return detail, err
}

func externalHostedArchiveRun(ctx context.Context, tx *sql.Tx, project string, repository, pull int64, id string) (RunDetailResponse, error) {
	refused := notFound("The completed external Hosted run is unavailable for settlement on this PR.")
	if !externalHostedRunID.MatchString(id) {
		return RunDetailResponse{}, refused
	}
	var meta snapshotMeta
	meta.ProjectID = project
	err := tx.QueryRowContext(ctx, `SELECT current.snapshot_id FROM review_workspace w
 JOIN review_snapshots current ON current.project_id=w.project_id AND current.snapshot_id=w.snapshot_id
 JOIN review_current_runs c ON c.project_id=w.project_id AND c.id=?
 JOIN review_run_memberships m ON m.project_id=c.project_id AND m.id=c.id AND m.start_revision=c.start_revision
 JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=(
   SELECT min(initial.version_revision) FROM review_run_versions initial WHERE initial.project_id=v.project_id AND initial.id=v.id)
 WHERE w.project_id=? AND current.repository_id=? AND s.repository_id=? AND `+externalHostedCaptureProof, id, project, repository, repository).Scan(&meta.SnapshotID)
	if errors.Is(err, sql.ErrNoRows) {
		return RunDetailResponse{}, refused
	}
	if err != nil {
		return RunDetailResponse{}, err
	}
	detail, err := readRunDetail(ctx, tx, meta, id)
	if err != nil {
		return RunDetailResponse{}, err
	}
	run := detail.Run
	if run.Source != externalHostedSource || run.PullNumber != pull || run.Channel != "hosted" ||
		!run.Complete || !run.Attributable || run.Outcome != "completed" ||
		run.Found != int64(len(detail.Findings)) || ExternalHostedRunID(project, run.SourceRunID) != id {
		return RunDetailResponse{}, refused
	}
	return detail, nil
}

func FinalizeExternalHostedRun(ctx context.Context, tx *sql.Tx, scope core.Scope, input NativeAdjudication) error {
	if !input.Finalized {
		return validationError("External Hosted settlement must finalize the original capture.")
	}
	// External settlement closes an original capture with terminal proofs, not
	// a cross-PR route. An accepted route belongs to the explicit native route
	// workflow, not to this replay contract.
	for _, finding := range input.Findings {
		if finding.Disposition == "routed" || finding.Route != nil {
			return validationError("External Hosted settlement does not support routed findings.")
		}
		if finding.Disposition == "accepted" && finding.FixSHA == "" && finding.OperationalProof == nil {
			return validationError("An accepted External Hosted finding requires commit or operational proof before settlement.")
		}
	}

	// Bind the same current source row the adjudication writer will mutate
	// to its first, observer-owned publication, inside this writer transaction.
	id := ExternalHostedRunID(scope.ProjectID, input.SourceRunID)
	if id == "" {
		return validationError("External Hosted settlement requires an original capture identity.")
	}
	var pull, repository int64
	err := tx.QueryRowContext(ctx, `SELECT v.pull_number,current.repository_id FROM review_workspace w
 JOIN review_snapshots current ON current.project_id=w.project_id AND current.snapshot_id=w.snapshot_id
 JOIN review_runs v ON v.project_id=w.project_id AND v.snapshot_id=w.snapshot_id
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=(
   SELECT min(initial.version_revision) FROM review_run_versions initial WHERE initial.project_id=v.project_id AND initial.id=v.id)
 WHERE w.project_id=? AND v.id=? AND v.source=? AND v.source_run_id=?
 AND v.channel='hosted' AND v.complete=1 AND v.attributable=1 AND v.outcome='completed' AND v.finalized=0
 AND s.repository_id=current.repository_id AND `+externalHostedCaptureProof+` LIMIT 1`,
		scope.ProjectID, id, externalHostedSource, input.SourceRunID).Scan(&pull, &repository)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound("The completed external Hosted run is unavailable for settlement on this PR.")
	}
	if err != nil {
		return err
	}
	_, changed, err := updateSourceAdjudication(ctx, tx, scope, externalHostedSource, input)
	if err == nil && !changed {
		return nativeAdjudicationConflict()
	}
	if err != nil {
		return err
	}
	proof, err := ReadExternalHostedFinalizedRunProof(ctx, tx, scope.ProjectID, pull, id)
	if err == nil && proof.RepositoryID != repository {
		return historyInconsistent()
	}
	return err
}

type ExternalHostedFinalizedRunProof struct {
	RepositoryID int64
	Accepted     int64
}

// ReadExternalHostedFinalizedRunProof supplies maintenance proof for round
// replay. A run's final version remains immutable even after membership ends.
// Qualify the latest retained version, not the latest version that qualifies:
// a contradictory successor must not be hidden by older valid proof.
func ReadExternalHostedFinalizedRunProof(ctx context.Context, q HistoryQuery, project string, pull int64, id string) (ExternalHostedFinalizedRunProof, error) {
	var sourceID string
	var repository, accepted, found, revision, reportedFixed int64
	err := q.QueryRowContext(ctx, `SELECT s.repository_id,v.source_run_id,v.accepted,v.found,v.version_revision,v.fixed FROM review_run_versions v
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=(
   SELECT min(initial.version_revision) FROM review_run_versions initial WHERE initial.project_id=v.project_id AND initial.id=v.id)
 JOIN review_snapshots final ON final.project_id=v.project_id AND final.revision=v.version_revision
  AND final.repository_id=s.repository_id
 WHERE v.project_id=? AND v.id=? AND v.pull_number=? AND v.source=? AND v.channel='hosted'
 AND v.version_revision=(SELECT max(latest.version_revision) FROM review_run_versions latest WHERE latest.project_id=v.project_id AND latest.id=v.id)
 AND v.complete=1 AND v.attributable=1 AND v.outcome='completed' AND v.finalized=1 AND v.routed=0
 AND `+externalHostedCaptureProof+``, project, id, pull, externalHostedSource).Scan(&repository, &sourceID, &accepted, &found, &revision, &reportedFixed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (repository < 1 || ExternalHostedRunID(project, sourceID) != id || accepted < 0 || found < accepted || found > 100 || reportedFixed != accepted) {
		return ExternalHostedFinalizedRunProof{}, historyInconsistent()
	}
	if err != nil {
		return ExternalHostedFinalizedRunProof{}, err
	}
	rows, err := q.QueryContext(ctx, `SELECT disposition,fix_sha,proof_note,resolved_at,route_json IS 'null',
 CASE WHEN length(CAST(operational_proof_json AS BLOB))<=16384 THEN operational_proof_json END,
 disposition='accepted' AND length(fix_sha)=40 AND fix_sha NOT GLOB '*[^0-9a-f]*' AND trim(proof_note)!='' AND resolved_at!='',
 disposition='rejected' AND fix_sha='' AND proof_note='' AND resolved_at=''
 FROM review_finding_versions WHERE project_id=? AND run_id=? AND run_version_revision=? LIMIT ?`, project, id, revision, found+1)
	if err != nil {
		return ExternalHostedFinalizedRunProof{}, err
	}
	defer rows.Close()
	var findings, fixed, rejected int64
	for rows.Next() {
		var disposition, sha, note, at string
		var raw sql.NullString
		var routeAbsent, commitFixed, isRejected bool
		if err := rows.Scan(&disposition, &sha, &note, &at, &routeAbsent, &raw, &commitFixed, &isRejected); err != nil {
			return ExternalHostedFinalizedRunProof{}, err
		}
		if !routeAbsent || !raw.Valid {
			return ExternalHostedFinalizedRunProof{}, historyInconsistent()
		}
		findings++
		if raw.String != "null" {
			proof, err := decodeOperationalProof(raw.String, disposition, sha, note, at)
			if err != nil || proof == nil {
				return ExternalHostedFinalizedRunProof{}, historyInconsistent()
			}
			fixed++
		} else if commitFixed && strings.TrimSpace(note) != "" && nativeAdjudicationTime(at) {
			fixed++
		} else if isRejected {
			rejected++
		}
	}
	if err := rows.Err(); err != nil {
		return ExternalHostedFinalizedRunProof{}, err
	}
	if findings != found || fixed != accepted || rejected != found-accepted {
		return ExternalHostedFinalizedRunProof{}, historyInconsistent()
	}
	return ExternalHostedFinalizedRunProof{RepositoryID: repository, Accepted: accepted}, nil
}

// ExternalHostedFinalizedRunAccepted returns the count only after validating
// the original and final repository, even for callers not counting a batch.
func ExternalHostedFinalizedRunAccepted(ctx context.Context, q HistoryQuery, project string, pull int64, id string) (int64, error) {
	proof, err := ReadExternalHostedFinalizedRunProof(ctx, q, project, pull, id)
	return proof.Accepted, err
}

func HostedRequestTimeSchemaSQL() []string {
	return []string{`CREATE TABLE review_hosted_request_times (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 run_id TEXT NOT NULL,
 pull_number INTEGER NOT NULL CHECK(pull_number>0),
 head_sha TEXT NOT NULL,
 source_run_id TEXT NOT NULL,
 requested_at TEXT NOT NULL,
 PRIMARY KEY(project_id,run_id)
)`}
}

type requestTimeViewKey struct{}

func displayTiming(r *http.Request) bool {
	return r.Header.Get(displayStartHeader) == "v1" || r.Header.Get(displayStartHeader) == "v2"
}

func displayTimingContext(ctx context.Context, r *http.Request) context.Context {
	if r.Header.Get(displayStartHeader) == "v2" {
		return context.WithValue(ctx, requestTimeViewKey{}, true)
	}
	return ctx
}

// Record the request attached to the independently decoded original capture.
// It is a display annotation. The archive row and its chronological position
// remain bound to the provider publication.
func RecordExternalHostedRequestTime(ctx context.Context, tx *sql.Tx, project string, repository, pull int64, head, source, requestedAt, completedAt string) (string, error) {
	id := ExternalHostedRunID(project, source)
	detail, err := externalHostedArchiveRun(ctx, tx, project, repository, pull, id)
	if err != nil {
		return "", err
	}
	request, requestErr := time.Parse(time.RFC3339Nano, requestedAt)
	publication, publicationErr := time.Parse(time.RFC3339Nano, detail.Run.FinishedAt)
	completed, completedErr := time.Parse(time.RFC3339Nano, completedAt)
	if detail.Run.HeadSHA != head || detail.Run.SourceRunID != source ||
		requestErr != nil || request.IsZero() || publicationErr != nil || completedErr != nil ||
		!request.Before(publication) || publication.After(completed) {
		return "", nativeAdjudicationConflict()
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO review_hosted_request_times(project_id,run_id,pull_number,head_sha,source_run_id,requested_at)
VALUES(?,?,?,?,?,?) ON CONFLICT(project_id,run_id) DO NOTHING`, project, id, pull, head, source, request.UTC().Format(time.RFC3339Nano)); err != nil {
		return "", err
	}
	var number int64
	var storedHead, storedSource, storedTime string
	if err = tx.QueryRowContext(ctx, `SELECT pull_number,head_sha,source_run_id,requested_at FROM review_hosted_request_times WHERE project_id=? AND run_id=?`, project, id).Scan(&number, &storedHead, &storedSource, &storedTime); err != nil {
		return "", err
	}
	stored, storedErr := time.Parse(time.RFC3339Nano, storedTime)
	if number != pull || storedHead != head || storedSource != source || storedErr != nil || !stored.Equal(request) {
		return "", nativeAdjudicationConflict()
	}
	return id, nil
}

func attachHostedRequestTimes(ctx context.Context, tx *sql.Tx, project string, groups ...[]RunSummary) error {
	if ctx.Value(requestTimeViewKey{}) != true {
		return nil
	}
	runs := make(map[string][]*RunSummary)
	ids := make([]string, 0)
	for _, group := range groups {
		for i := range group {
			run := &group[i]
			if run.Source != externalHostedSource || run.Channel != "hosted" || run.Outcome != "completed" {
				continue
			}
			if _, seen := runs[run.ID]; !seen {
				ids = append(ids, run.ID)
			}
			runs[run.ID] = append(runs[run.ID], run)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	selected, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT t.run_id,t.pull_number,t.head_sha,t.source_run_id,t.requested_at
FROM json_each(?) selected JOIN review_hosted_request_times t ON t.project_id=? AND t.run_id=selected.value`, string(selected), project)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, head, source, requestedAt string
		var number int64
		if err := rows.Scan(&id, &number, &head, &source, &requestedAt); err != nil {
			return err
		}
		requested, err := time.Parse(time.RFC3339Nano, requestedAt)
		if err != nil || requested.IsZero() {
			continue
		}
		for _, run := range runs[id] {
			if run.PullNumber == number && run.HeadSHA == head && run.SourceRunID == source {
				if finish, err := time.Parse(time.RFC3339Nano, run.FinishedAt); err == nil && requested.Before(finish) {
					run.DisplayRequestAt = requestedAt
				}
			}
		}
	}
	return rows.Err()
}
