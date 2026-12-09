package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/benhook1013/FireController/internal/core"
)

// Include the final newline written by core.WriteJSON's JSON encoder.
const maxRunDetailBytes = 4 << 20

// readRunDetail is shared by public reads and pre-commit native capacity checks.
func readRunDetail(ctx context.Context, tx *sql.Tx, meta snapshotMeta, runID string) (RunDetailResponse, error) {
	response := RunDetailResponse{ProjectID: meta.ProjectID, Findings: []FindingView{}}
	setMetaDetail(&response, meta)
	var pullNum, attributable, complete, finalized int
	var runRevision int64
	var limits string
	err := tx.QueryRowContext(ctx, `SELECT pull_number,id,source,source_run_id,channel,head_sha,reviewer,scope,outcome,attributable,complete,started_at,finished_at,found,accepted,routed,finalized,fixed,coverage_limits_json,version_revision FROM review_runs WHERE project_id=? AND snapshot_id=? AND id=?`, meta.ProjectID, meta.SnapshotID, runID).Scan(
		&pullNum, &response.Run.ID, &response.Run.Source, &response.Run.SourceRunID, &response.Run.Channel, &response.Run.HeadSHA, &response.Run.Reviewer, &response.Run.Scope, &response.Run.Outcome, &attributable, &complete, &response.Run.StartedAt, &response.Run.FinishedAt, &response.Run.Found, &response.Run.Accepted, &response.Run.Routed, &finalized, &response.Run.Fixed, &limits, &runRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return response, notFound("The review run is unavailable in this snapshot.")
	}
	if err != nil {
		return response, err
	}
	response.PullNumber = int64(pullNum)
	response.Run.PullNumber = int64(pullNum)
	response.Run.Attributable = attributable != 0
	response.Run.Complete = complete != 0
	response.Run.Finalized = finalized != 0
	if err := strictStoredJSON(limits, &response.Run.CoverageLimits); err != nil {
		return response, err
	}
	// The snapshot selects the exact version, including incomplete runs.
	// An absent text row must fail this detail read, not silently omit one
	// authoritative finding as an inner join would.
	rows, err := tx.QueryContext(ctx, `SELECT f.source_finding_id,t.title,t.detail,t.severity,f.disposition,f.decision_reason,f.actor,f.decided_at,f.fix_sha,f.proof_note,f.resolved_at,f.route_json,f.operational_proof_json
 FROM review_finding_versions f LEFT JOIN review_finding_texts t USING(project_id,run_id,source_finding_id,text_revision)
 WHERE f.project_id=? AND f.run_id=? AND f.run_version_revision=? AND f.pull_number=? ORDER BY f.position LIMIT 101`, meta.ProjectID, runID, runRevision, pullNum)
	if err != nil {
		return response, err
	}
	defer rows.Close()
	for rows.Next() {
		var finding Finding
		var title, detail, severity sql.NullString
		var routeJSON, operationalProofJSON string
		if err := rows.Scan(&finding.SourceFindingID, &title, &detail, &severity, &finding.Disposition, &finding.DecisionReason, &finding.Actor, &finding.DecidedAt, &finding.FixSHA, &finding.ProofNote, &finding.ResolvedAt, &routeJSON, &operationalProofJSON); err != nil {
			return response, err
		}
		if !title.Valid || !detail.Valid || !severity.Valid {
			return response, core.Fail("storage_unavailable", "Stored finding text is unavailable.", 500)
		}
		finding.Title, finding.Detail, finding.Severity = title.String, detail.String, severity.String
		finding.OperationalProof, err = decodeOperationalProof(operationalProofJSON, finding.Disposition, finding.FixSHA, finding.ProofNote, finding.ResolvedAt)
		if err != nil {
			return response, err
		}
		finding.Route, err = decodeFindingRoute(routeJSON, int64(pullNum))
		if err != nil || finding.Route != nil && finding.Disposition != "routed" {
			if err == nil {
				err = core.Fail("storage_unavailable", "Stored finding route is unavailable.", 500)
			}
			return response, err
		}
		response.Findings = append(response.Findings, FindingView{Finding: finding})
	}
	if err := rows.Err(); err != nil {
		return response, err
	}
	if len(response.Findings) > 100 {
		return response, core.Fail("storage_unavailable", "The stored review run exceeds its bounded detail size.", 500)
	}
	if response.Run.Complete && int64(len(response.Findings)) != response.Run.Found {
		return response, core.Fail("storage_unavailable", "The stored complete review finding inventory is incomplete.", 500)
	}
	return response, nil
}

func encodedRunDetailSize(response RunDetailResponse) (int, error) {
	body, err := json.Marshal(response)
	return len(body) + 1, err
}

// Reject an oversized adjudication before copying a snapshot and updating its
// findings. HTML escaping and nested receiver proof count in the same public
// encoder budget as the final stored read. The final check remains authoritative.
func preflightNativeAdjudicationDetail(ctx context.Context, tx *sql.Tx, project, previous, runID string, next snapshotMeta, updates map[string]NativeFindingUpdate, accepted, routed int64, finalized bool, fixed int64) error {
	meta, found, err := selectSnapshot(ctx, tx, project, previous)
	if err != nil {
		return err
	}
	if !found {
		return notFound("The review snapshot is unavailable.")
	}
	response, err := readRunDetail(ctx, tx, meta, runID)
	if err != nil {
		return err
	}
	for i := range response.Findings {
		finding := &response.Findings[i]
		update, ok := updates[finding.SourceFindingID]
		if !ok {
			return nativeAdjudicationConflict()
		}
		finding.Disposition, finding.DecisionReason = update.Disposition, update.DecisionReason
		finding.Actor, finding.DecidedAt = update.Actor, update.DecidedAt
		finding.OperationalProof = update.OperationalProof
		finding.FixSHA, finding.ProofNote, finding.ResolvedAt = update.FixSHA, update.ProofNote, update.ResolvedAt
		finding.Route = update.Route
	}
	setMetaDetail(&response, next)
	response.Run.Accepted, response.Run.Routed = accepted, routed
	response.Run.Finalized, response.Run.Fixed = finalized, fixed
	size, err := encodedRunDetailSize(response)
	if err != nil {
		return err
	}
	if size > maxRunDetailBytes {
		return core.Fail("workspace_capacity", "The retained review run exceeds its bounded detail size; no history was dropped.", 409)
	}
	return nil
}

// Only the touched run is loaded; no unrelated run history is scanned.
func checkNativeRunDetail(ctx context.Context, tx *sql.Tx, project, snapshot, runID string) error {
	meta, found, err := selectSnapshot(ctx, tx, project, snapshot)
	if err != nil {
		return err
	}
	if !found {
		return notFound("The review snapshot is unavailable.")
	}
	response, err := readRunDetail(ctx, tx, meta, runID)
	if err != nil {
		return err
	}
	size, err := encodedRunDetailSize(response)
	if err != nil {
		return err
	}
	if size > maxRunDetailBytes {
		return core.Fail("workspace_capacity", "The retained review run exceeds its bounded detail size; no history was dropped.", 409)
	}
	return nil
}

// MergeStatus projects GitHub's observed merge state for the browser. Required
// CI is separate; this is not a merge action or controller review verdict.
type MergeStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func mergeStatus(p PullSummary) *MergeStatus {
	if p.State == "merged" || p.State == "closed" {
		return nil
	}
	result := func(state, reason string) *MergeStatus { return &MergeStatus{state, reason} }
	if p.State != "open" {
		return result("unknown", "pull_state_unknown")
	}
	if p.IsDraft != nil && *p.IsDraft {
		return result("blocked", "draft")
	}
	switch p.mergeStateStatus {
	case "CLEAN":
		return result("ready", "github_clean")
	case "BLOCKED":
		return result("blocked", "github_blocked")
	case "BEHIND":
		return result("blocked", "github_behind")
	case "DIRTY":
		return result("blocked", "github_dirty")
	case "DRAFT":
		return result("blocked", "github_draft")
	case "UNSTABLE":
		return result("pending", "github_unstable")
	case "HAS_HOOKS":
		return result("pending", "github_has_hooks")
	}
	return result("unknown", "merge_state_unknown")
}

func includeMergeStatus(items []PullSummary) {
	for i := range items {
		items[i].MergeStatus = mergeStatus(items[i])
	}
}

// Display-only current obligations are distinct from immutable finalized source
// counts. Selected run versions keep pinned snapshots from seeing later decisions.
// Read scalar inventory for only the displayed page, never finding bodies.
// Finding versions store a validated operational receipt or the canonical 'null'.
func attachRunDisplay(ctx context.Context, tx *sql.Tx, project, snapshot string, groups ...[]RunSummary) error {
	if err := attachDisplayStarts(ctx, tx, project, groups...); err != nil {
		return err
	}
	if err := attachHostedRequestTimes(ctx, tx, project, groups...); err != nil {
		return err
	}
	return attachCurrentFindings(ctx, tx, project, snapshot, false, groups...)
}

// The ordinary timeline exposes the retained undecided count without opting
// in to the full display metadata. Both paths use the same selected version.
func attachCurrentFindings(ctx context.Context, tx *sql.Tx, project, snapshot string, partialOnly bool, groups ...[]RunSummary) error {
	runs := map[string][]*RunSummary{}
	ids := []string{}
	for _, group := range groups {
		for i := range group {
			run := &group[i]
			if partialOnly && !isPartialCLIResult(*run) {
				continue
			}
			if _, exists := runs[run.ID]; !exists {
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
	rows, err := tx.QueryContext(ctx, `SELECT r.id,count(f.source_finding_id),
 coalesce(sum(CASE WHEN f.disposition='accepted' THEN 1 ELSE 0 END),0),
 coalesce(sum(CASE WHEN f.disposition='accepted' AND f.fix_sha='' AND f.operational_proof_json='null' THEN 1 ELSE 0 END),0),
 coalesce(sum(CASE WHEN f.disposition='unadjudicated' THEN 1 ELSE 0 END),0)
 FROM json_each(?) selected JOIN review_runs r ON r.id=selected.value
 LEFT JOIN review_finding_versions f ON f.project_id=r.project_id AND f.run_id=r.id
 AND f.pull_number=r.pull_number AND f.run_version_revision=r.version_revision
 WHERE r.project_id=? AND r.snapshot_id=? GROUP BY r.id`, string(selected), project, snapshot)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var total, accepted, pending, undecided int64
		if err := rows.Scan(&id, &total, &accepted, &pending, &undecided); err != nil {
			return err
		}
		for _, run := range runs[id] {
			partial := isPartialCLIResult(*run) && (total > 0 || run.Finalized && run.Found == 0)
			if partial {
				retainedUndecided := undecided
				run.RetainedUndecided = &retainedUndecided
			}
			if !partialOnly && (run.Complete && total == run.Found || partial) {
				// Partial CLI projections describe retained findings only, not a completed round.
				currentAccepted, currentPending := accepted, pending
				run.CurrentAccepted, run.CurrentPendingFixes = &currentAccepted, &currentPending
			}
		}
	}
	return rows.Err()
}
