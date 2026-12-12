package reviews

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// historyFindingColumns reads a finding's full retained value; text columns
// come from the finding's single stored text row.
var historyFindingColumns = []string{"f.position", "f.source_finding_id", "t.title", "t.detail", "t.severity", "f.disposition", "f.decision_reason", "f.actor", "f.decided_at", "f.fix_sha", "f.proof_note", "f.resolved_at", "f.route_json", "f.operational_proof_json"}

// historyFindingDecisionColumns are the per-version columns after the text key.
var historyFindingDecisionColumns = []string{"position", "source_finding_id", "text_revision", "disposition", "decision_reason", "actor", "decided_at", "fix_sha", "proof_note", "resolved_at", "route_json", "operational_proof_json"}

const historyFindingTextJoin = " JOIN review_finding_texts t ON t.project_id=f.project_id AND t.run_id=f.run_id AND t.source_finding_id=f.source_finding_id AND t.text_revision=f.text_revision"

func historyFindingValues(position int, finding Finding) []any {
	return []any{int64(position), finding.SourceFindingID, finding.Title, finding.Detail, finding.Severity, finding.Disposition, finding.DecisionReason, finding.Actor, finding.DecidedAt, finding.FixSHA, finding.ProofNote, finding.ResolvedAt, mustJSON(finding.Route), mustJSON(finding.OperationalProof)}
}

func historyFindingDecisionValues(position int, textRevision int64, finding Finding) []any {
	return []any{int64(position), finding.SourceFindingID, textRevision, finding.Disposition, finding.DecisionReason, finding.Actor, finding.DecidedAt, finding.FixSHA, finding.ProofNote, finding.ResolvedAt, mustJSON(finding.Route), mustJSON(finding.OperationalProof)}
}

// findingTextRevision reuses the newest stored text row when the text is
// unchanged and otherwise stores the text once under this run version.
func (w *historySnapshotWrite) findingTextRevision(ctx context.Context, tx *sql.Tx, runID string, version int64, finding Finding) (int64, error) {
	var revision int64
	var title, detail, severity string
	err := w.historyRead(tx).QueryRowContext(ctx, `SELECT text_revision,title,detail,severity FROM review_finding_texts WHERE project_id=? AND run_id=? AND source_finding_id=? ORDER BY text_revision DESC LIMIT 1`, w.project, runID, finding.SourceFindingID).Scan(&revision, &title, &detail, &severity)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil && title == finding.Title && detail == finding.Detail && severity == finding.Severity {
		return revision, nil
	}
	if err := w.insert(ctx, tx, "review_finding_texts", []string{"project_id", "run_id", "source_finding_id", "text_revision", "title", "detail", "severity"}, []any{w.project, runID, finding.SourceFindingID, version, finding.Title, finding.Detail, finding.Severity}); err != nil {
		return 0, err
	}
	return version, nil
}

// A run and its bounded detail share one immutable version. Comparing detail
// separately prevents summary-only equality from hiding an adjudication change.
func historyFindingsEqual(ctx context.Context, tx HistoryQuery, project, id string, version int64, findings []Finding) (bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(historyFindingColumns, ",")+" FROM review_finding_versions f"+historyFindingTextJoin+" WHERE f.project_id=? AND f.run_id=? AND f.run_version_revision=? ORDER BY f.position", project, id, version)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	position := 0
	equal := true
	for rows.Next() {
		stored := make([]any, len(historyFindingColumns))
		targets := make([]any, len(stored))
		for i := range stored {
			targets[i] = &stored[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return false, err
		}
		if position >= len(findings) || !reflect.DeepEqual(stored, historyFindingValues(position, findings[position])) {
			equal = false
		}
		position++
	}
	return equal && position == len(findings), rows.Err()
}

// Manual observations cannot carry native operational proof. Refuse a
// replacement that would strip it, including after a run was omitted from a
// snapshot. Limit each lookup to the latest version of the submitted run.
func guardNativeOperationalProofReplacement(ctx context.Context, q HistoryQuery, project string, queue []PullInput) error {
	for _, pull := range queue {
		for _, run := range pull.Runs {
			id := runOpaqueID(project, nativeSource, run.SourceRunID)
			var hasProof bool
			err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_finding_versions
 WHERE project_id=? AND run_id=? AND run_version_revision=(
   SELECT max(version_revision) FROM review_run_versions WHERE project_id=? AND id=?
 ) AND operational_proof_json<>'null')`, project, id, project, id).Scan(&hasProof)
			if err != nil {
				return err
			}
			if hasProof {
				return core.Fail("observation_conflict", "A manual observation cannot replace a native run with retained operational proof.", 409)
			}
		}
	}
	return nil
}

// retainedRunState is SELECT-only so preview and immutable writes share identity checks.
func retainedRunState(ctx context.Context, tx HistoryQuery, project, source string, number int64, run RunInput) (int64, bool, error) {
	summary := summarizeRun(project, source, number, run)
	var oldVersion, oldNumber int64
	var oldSource, oldSourceID, oldChannel, oldHead, oldScope string
	err := tx.QueryRowContext(ctx, `SELECT version_revision,pull_number,source,source_run_id,channel,head_sha,scope FROM review_run_versions WHERE project_id=? AND id=? ORDER BY version_revision DESC LIMIT 1`, project, summary.ID).Scan(&oldVersion, &oldNumber, &oldSource, &oldSourceID, &oldChannel, &oldHead, &oldScope)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	changedDetail := false
	if err == nil {
		if oldNumber != number || oldSource != source || oldSourceID != run.SourceRunID || oldChannel != run.Channel || oldHead != run.HeadSHA || oldScope != run.Scope {
			return 0, false, core.Fail("observation_conflict", "A retained run's source identity and owning PR cannot change.", 409)
		}
		equal, err := historyFindingsEqual(ctx, tx, project, summary.ID, oldVersion, run.Findings)
		if err != nil {
			return 0, false, err
		}
		changedDetail = !equal
	}
	return oldVersion, changedDetail, nil
}

func (w *historySnapshotWrite) run(ctx context.Context, tx *sql.Tx, source string, number int64, order int, run RunInput) error {
	summary := summarizeRun(w.project, source, number, run)
	oldVersion, changedDetail, err := retainedRunState(ctx, w.historyRead(tx), w.project, source, number, run)
	if err != nil {
		return err
	}
	version, err := w.version(ctx, tx, historyRunRecord, []any{summary.ID}, []any{number, source, run.SourceRunID, run.Channel, run.HeadSHA, run.Reviewer, run.Scope, run.Outcome, run.Attributable, run.Complete, run.StartedAt, run.FinishedAt, run.Found, run.Accepted, run.Routed, run.Finalized, summary.Fixed, mustJSON(run.CoverageLimits)}, changedDetail)
	if err != nil {
		return err
	}
	if version != oldVersion {
		columns := append([]string{"project_id", "run_id", "run_version_revision", "pull_number"}, historyFindingDecisionColumns...)
		for position, finding := range run.Findings {
			textRevision, err := w.findingTextRevision(ctx, tx, summary.ID, version, finding)
			if err != nil {
				return err
			}
			values := append([]any{w.project, summary.ID, version, number}, historyFindingDecisionValues(position, textRevision, finding)...)
			if err := w.insert(ctx, tx, "review_finding_versions", columns, values); err != nil {
				return err
			}
		}
	}
	return w.membership(ctx, tx, historyRunRecord, []any{summary.ID}, version, []any{number, order})
}

// retainedAttemptState performs the same read-only ownership/settlement guards for preview and writes.
func retainedAttemptState(ctx context.Context, tx HistoryQuery, project, source string, number int64, attempt Attempt) error {
	var oldNumber int64
	var channel, head, started, state, run, trigger, provider, reason string
	err := tx.QueryRowContext(ctx, `SELECT pull_number,channel,head_sha,started_at,state,source_run_id,trigger_id,provider_review_id,reason FROM review_attempt_versions WHERE project_id=? AND source=? AND source_attempt_id=? ORDER BY version_revision DESC LIMIT 1`, project, source, attempt.SourceAttemptID).Scan(&oldNumber, &channel, &head, &started, &state, &run, &trigger, &provider, &reason)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		// Unknown metadata may be learned once; known source facts remain fixed.
		if oldNumber != number || channel != attempt.Channel || head != "" && head != attempt.HeadSHA || started != "" && started != attempt.StartedAt {
			return core.Fail("observation_conflict", "A retained attempt's source identity and owning PR cannot change.", 409)
		}
		for _, identity := range [][2]string{{run, attempt.SourceRunID}, {trigger, attempt.TriggerID}, {provider, attempt.ProviderReviewID}} {
			if identity[0] != "" && identity[0] != identity[1] {
				return core.Fail("observation_conflict", "Known capture and provider identities cannot be cleared or replaced.", 409)
			}
		}
		if oneOf(state, "completed", "failed", "cancelled", "rate_limited", "held") && state != attempt.State && !allowsRetainedHostedRecovery(ctx, project, source, state, reason, run, attempt) {
			return core.Fail("observation_conflict", "A settled retained attempt cannot be reopened.", 409)
		}
	}
	return nil
}

func (w *historySnapshotWrite) attempt(ctx context.Context, tx *sql.Tx, source string, number int64, position int, attempt Attempt) error {
	if err := retainedAttemptState(ctx, w.historyRead(tx), w.project, source, number, attempt); err != nil {
		return err
	}
	version, err := w.version(ctx, tx, historyAttemptRecord, []any{source, attempt.SourceAttemptID}, []any{number, attempt.Channel, attempt.HeadSHA, attempt.State, attempt.StartedAt, attempt.FinishedAt, attempt.DurationSeconds, attempt.SourceRunID, attempt.TriggerID, attempt.ProviderReviewID, attempt.Reason}, false)
	if err != nil {
		return err
	}
	return w.membership(ctx, tx, historyAttemptRecord, []any{source, attempt.SourceAttemptID}, version, []any{number, position})
}
