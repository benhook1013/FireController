package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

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
	}

	// Bind the same current source row the adjudication writer will mutate
	// to its first, observer-owned publication, inside this writer transaction.
	id := ExternalHostedRunID(scope.ProjectID, input.SourceRunID)
	if id == "" {
		return validationError("External Hosted settlement requires an original capture identity.")
	}
	var pull int64
	err := tx.QueryRowContext(ctx, `SELECT v.pull_number FROM review_workspace w
 JOIN review_snapshots current ON current.project_id=w.project_id AND current.snapshot_id=w.snapshot_id
 JOIN review_runs v ON v.project_id=w.project_id AND v.snapshot_id=w.snapshot_id
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=(
   SELECT min(initial.version_revision) FROM review_run_versions initial WHERE initial.project_id=v.project_id AND initial.id=v.id)
 WHERE w.project_id=? AND v.id=? AND v.source=? AND v.source_run_id=?
 AND v.channel='hosted' AND v.complete=1 AND v.attributable=1 AND v.outcome='completed'
 AND s.repository_id=current.repository_id AND `+externalHostedCaptureProof+` LIMIT 1`,
		scope.ProjectID, id, externalHostedSource, input.SourceRunID).Scan(&pull)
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
	_, err = ExternalHostedFinalizedRunAccepted(ctx, tx, scope.ProjectID, pull, id)
	return err
}

// ExternalHostedFinalizedRunAccepted supplies maintenance proof for round
// replay. A run's final version remains immutable even after membership ends.
func ExternalHostedFinalizedRunAccepted(ctx context.Context, q HistoryQuery, project string, pull int64, id string) (int64, error) {
	var sourceID string
	var accepted, found, revision int64
	err := q.QueryRowContext(ctx, `SELECT v.source_run_id,v.accepted,v.found,v.version_revision FROM review_run_versions v
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=(
   SELECT min(initial.version_revision) FROM review_run_versions initial WHERE initial.project_id=v.project_id AND initial.id=v.id)
 WHERE v.project_id=? AND v.id=? AND v.pull_number=? AND v.source=? AND v.channel='hosted'
 AND v.complete=1 AND v.attributable=1 AND v.outcome='completed' AND v.finalized=1 AND v.accepted=v.fixed AND v.routed=0
 AND `+externalHostedCaptureProof+` ORDER BY v.version_revision DESC LIMIT 1`, project, id, pull, externalHostedSource).Scan(&sourceID, &accepted, &found, &revision)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (ExternalHostedRunID(project, sourceID) != id || accepted < 0 || found < accepted || found > 100) {
		return 0, historyInconsistent()
	}
	if err != nil {
		return 0, err
	}
	rows, err := q.QueryContext(ctx, `SELECT disposition,fix_sha,proof_note,resolved_at,
 CASE WHEN length(CAST(operational_proof_json AS BLOB))<=16384 THEN operational_proof_json END,
 disposition='accepted' AND length(fix_sha)=40 AND fix_sha NOT GLOB '*[^0-9a-f]*' AND trim(proof_note)!='' AND resolved_at!='',
 disposition='rejected' AND fix_sha='' AND proof_note='' AND resolved_at=''
 FROM review_finding_versions WHERE project_id=? AND run_id=? AND run_version_revision=? LIMIT ?`, project, id, revision, found+1)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var findings, fixed, rejected int64
	for rows.Next() {
		var disposition, sha, note, at string
		var raw sql.NullString
		var commitFixed, isRejected bool
		if err := rows.Scan(&disposition, &sha, &note, &at, &raw, &commitFixed, &isRejected); err != nil {
			return 0, err
		}
		if !raw.Valid {
			return 0, historyInconsistent()
		}
		findings++
		if raw.String != "null" {
			proof, err := decodeOperationalProof(raw.String, disposition, sha, note, at)
			if err != nil || proof == nil {
				return 0, historyInconsistent()
			}
			fixed++
		} else if commitFixed {
			fixed++
		} else if isRejected {
			rejected++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if findings != found || fixed != accepted || rejected != found-accepted {
		return 0, historyInconsistent()
	}
	return accepted, nil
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
