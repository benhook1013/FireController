package reviews

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

// historyFindingColumns reads a finding's full retained value; text columns
// come from the finding's single stored text row.
var historyFindingColumns = []string{"f.position", "f.source_finding_id", "t.title", "t.detail", "t.severity", "f.disposition", "f.decision_reason", "f.actor", "f.decided_at", "f.fix_sha", "f.proof_note", "f.resolved_at", "f.route_json", "f.operational_proof_json"}

// historyFindingDecisionColumns are the per-version columns after the text key.
var historyFindingDecisionColumns = []string{"position", "source_finding_id", "text_revision", "disposition", "decision_reason", "actor", "decided_at", "fix_sha", "proof_note", "resolved_at", "route_json", "operational_proof_json"}

const historyFindingTextMatch = " review_finding_texts t ON t.project_id=f.project_id AND t.run_id=f.run_id AND t.source_finding_id=f.source_finding_id AND t.text_revision=f.text_revision"

const historyFindingTextJoin = " JOIN" + historyFindingTextMatch

func historyFindingValues(position int, finding Finding) []any {
	return []any{int64(position), finding.SourceFindingID, finding.Title, finding.Detail, finding.Severity, finding.Disposition, finding.DecisionReason, finding.Actor, finding.DecidedAt, finding.FixSHA, finding.ProofNote, finding.ResolvedAt, mustJSON(finding.Route), mustJSON(finding.OperationalProof)}
}

func historyFindingDecisionValues(position int, textRevision int64, finding Finding) []any {
	return []any{int64(position), finding.SourceFindingID, textRevision, finding.Disposition, finding.DecisionReason, finding.Actor, finding.DecidedAt, finding.FixSHA, finding.ProofNote, finding.ResolvedAt, mustJSON(finding.Route), mustJSON(finding.OperationalProof)}
}

// findingTextRevision preserves the exact predecessor's text identity on a
// decision-only change. A migrated A/B/A history can reference the first A
// while the newest standalone text row is still B.
func (w *historySnapshotWrite) findingTextRevision(ctx context.Context, tx *sql.Tx, runID string, priorVersion, version int64, finding Finding) (int64, error) {
	var revision int64
	var title, detail, severity string
	err := sql.ErrNoRows
	q := w.historyRead(tx)
	if priorVersion != 0 {
		err = q.QueryRowContext(ctx, `SELECT f.text_revision,t.title,t.detail,t.severity FROM review_finding_versions f
 LEFT JOIN review_finding_texts t USING(project_id,run_id,source_finding_id,text_revision)
 WHERE f.project_id=? AND f.run_id=? AND f.run_version_revision=? AND f.source_finding_id=?`, w.project, runID, priorVersion, finding.SourceFindingID).Scan(&revision, &title, &detail, &severity)
	}
	if errors.Is(err, sql.ErrNoRows) {
		// Reappearing findings may still reuse their newest retained text.
		err = q.QueryRowContext(ctx, `SELECT text_revision,title,detail,severity FROM review_finding_texts WHERE project_id=? AND run_id=? AND source_finding_id=? ORDER BY text_revision DESC LIMIT 1`, w.project, runID, finding.SourceFindingID).Scan(&revision, &title, &detail, &severity)
	}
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
	// A retained version with missing text is inconsistent, not an empty
	// list that can compare equal to incoming findings.
	rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(historyFindingColumns, ",")+
		",t.text_revision IS NOT NULL FROM review_finding_versions f LEFT JOIN"+historyFindingTextMatch+
		" WHERE f.project_id=? AND f.run_id=? AND f.run_version_revision=? ORDER BY f.position", project, id, version)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	position := 0
	equal := true
	for rows.Next() {
		stored := make([]any, len(historyFindingColumns))
		targets := make([]any, len(stored)+1)
		for i := range stored {
			targets[i] = &stored[i]
		}
		var hasText bool
		targets[len(stored)] = &hasText
		if err := rows.Scan(targets...); err != nil {
			return false, err
		}
		if !hasText {
			return false, historyInconsistent()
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
	id := runOpaqueID(project, source, run.SourceRunID)
	prior, changed, err := retainedRunVersion(ctx, tx, project, source, number, run, id)
	return prior.revision, changed, err
}

func retainedRunVersion(ctx context.Context, tx HistoryQuery, project, source string, number int64, run RunInput, id string) (retainedHistoryVersion, bool, error) {
	prior, err := readRetainedHistoryVersion(ctx, tx, project, historyRunRecord, []any{id}, len(run.Findings) == 0)
	if err != nil || prior.revision == 0 {
		return prior, false, err
	}
	for index, want := range map[int]any{0: number, 1: source, 2: run.SourceRunID, 3: run.Channel, 4: run.HeadSHA, 6: run.Scope} {
		if prior.values[index] != want {
			return retainedHistoryVersion{}, false, core.Fail("observation_conflict", "A retained run's source identity and owning PR cannot change.", 409)
		}
	}
	// Do not skip validation of unexpected retained findings. The exact
	// indexed existence check proved the prior version is empty.
	if len(run.Findings) == 0 && !prior.hasFindings {
		return prior, false, nil
	}
	equal, err := historyFindingsEqual(ctx, tx, project, id, prior.revision, run.Findings)
	if err != nil {
		return retainedHistoryVersion{}, false, err
	}
	return prior, !equal, nil
}

func (w *historySnapshotWrite) run(ctx context.Context, tx *sql.Tx, source string, number int64, order int, run RunInput) error {
	summary := summarizeRun(w.project, source, number, run)
	prior, changedDetail, err := retainedRunVersion(ctx, w.historyRead(tx), w.project, source, number, run, summary.ID)
	if err != nil {
		return err
	}
	version, err := w.versionAgainst(ctx, tx, historyRunRecord, []any{summary.ID}, []any{number, source, run.SourceRunID, run.Channel, run.HeadSHA, run.Reviewer, run.Scope, run.Outcome, run.Attributable, run.Complete, run.StartedAt, run.FinishedAt, run.Found, run.Accepted, run.Routed, run.Finalized, summary.Fixed, mustJSON(run.CoverageLimits)}, changedDetail, prior)
	if err != nil {
		return err
	}
	if version != prior.revision {
		columns := append([]string{"project_id", "run_id", "run_version_revision", "pull_number"}, historyFindingDecisionColumns...)
		for position, finding := range run.Findings {
			textRevision, err := w.findingTextRevision(ctx, tx, summary.ID, prior.revision, version, finding)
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
	_, err := retainedAttemptVersion(ctx, tx, project, source, number, attempt)
	return err
}

func retainedAttemptVersion(ctx context.Context, tx HistoryQuery, project, source string, number int64, attempt Attempt) (retainedHistoryVersion, error) {
	prior, err := readRetainedHistoryVersion(ctx, tx, project, historyAttemptRecord, []any{source, attempt.SourceAttemptID}, false)
	if err != nil || prior.revision == 0 {
		return prior, err
	}
	v := prior.values
	channel, head, state, started, run, trigger, provider, reason, err := retainedAttemptIdentity(v)
	if err != nil {
		return retainedHistoryVersion{}, err
	}
	// Unknown metadata may be learned once; known source facts remain fixed.
	if v[0] != number || channel != attempt.Channel || head != "" && head != attempt.HeadSHA || started != "" && started != attempt.StartedAt {
		return retainedHistoryVersion{}, core.Fail("observation_conflict", "A retained attempt's source identity and owning PR cannot change.", 409)
	}
	for _, identity := range [][2]string{{run, attempt.SourceRunID}, {trigger, attempt.TriggerID}, {provider, attempt.ProviderReviewID}} {
		if identity[0] != "" && identity[0] != identity[1] {
			return retainedHistoryVersion{}, core.Fail("observation_conflict", "Known capture and provider identities cannot be cleared or replaced.", 409)
		}
	}
	if oneOf(state, "completed", "failed", "cancelled", "rate_limited", "held") && state != attempt.State && !allowsRetainedHostedRecovery(ctx, project, source, state, reason, run, attempt) {
		return retainedHistoryVersion{}, core.Fail("observation_conflict", "A settled retained attempt cannot be reopened.", 409)
	}
	return prior, nil
}

// Read fields from historyAttemptRecord's canonical body, including reason.
func retainedAttemptIdentity(values []any) (channel, head, state, started, run, trigger, provider, reason string, err error) {
	for i, target := range []*string{&channel, &head, &state, &started, &run, &trigger, &provider, &reason} {
		v, ok := values[[8]int{1, 2, 3, 4, 7, 8, 9, 10}[i]].(string)
		if !ok {
			err = historyInconsistent()
			return
		}
		*target = v
	}
	return
}

func (w *historySnapshotWrite) attempt(ctx context.Context, tx *sql.Tx, source string, number int64, position int, attempt Attempt) error {
	prior, err := retainedAttemptVersion(ctx, w.historyRead(tx), w.project, source, number, attempt)
	if err != nil {
		return err
	}
	version, err := w.versionAgainst(ctx, tx, historyAttemptRecord, []any{source, attempt.SourceAttemptID}, []any{number, attempt.Channel, attempt.HeadSHA, attempt.State, attempt.StartedAt, attempt.FinishedAt, attempt.DurationSeconds, attempt.SourceRunID, attempt.TriggerID, attempt.ProviderReviewID, attempt.Reason}, false, prior)
	if err != nil {
		return err
	}
	return w.membership(ctx, tx, historyAttemptRecord, []any{source, attempt.SourceAttemptID}, version, []any{number, position})
}
