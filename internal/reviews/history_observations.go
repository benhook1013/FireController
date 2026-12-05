package reviews

import (
	"context"
	"database/sql"
	"github.com/benhook1013/FireController/internal/core"
	"slices"
	"strings"
	"time"
)

func (w *historySnapshotWrite) pull(ctx context.Context, tx *sql.Tx, number int64, position int, body []any) error {
	version, err := w.version(ctx, tx, historyPullRecord, []any{number}, body, false)
	if err != nil {
		return err
	}
	return w.membership(ctx, tx, historyPullRecord, []any{number}, version, []any{position})
}
func (w *historySnapshotWrite) retired(ctx context.Context, tx *sql.Tx, number int64, position int, reason string) error {
	version, err := w.version(ctx, tx, historyRetiredRecord, []any{number}, []any{reason}, false)
	if err != nil {
		return err
	}
	return w.membership(ctx, tx, historyRetiredRecord, []any{number}, version, []any{position})
}

// A full observation is an explicit complete bounded replacement of current
// membership. Immutable bodies remain retained across omissions and returns.
func (w *historySnapshotWrite) observation(ctx context.Context, tx *sql.Tx, req ObservationRequest) error {
	return w.observationWithLayout(ctx, tx, req, false)
}

func (w *historySnapshotWrite) observationWithLayout(ctx context.Context, tx *sql.Tx, req ObservationRequest, stable bool) error {
	// A Delivery observation cannot itself introduce worker reports. Use the
	// indexed incoming pull set to identify whether any prior current report
	// requires the worker-preservation read. All writes remain in this snapshot.
	workerReportPulls := make(map[int64]bool)
	if len(req.Queue) != 0 {
		args := []any{w.project, subagentSource}
		for _, pull := range req.Queue {
			args = append(args, pull.Number)
		}
		in := strings.TrimSuffix(strings.Repeat("?,", len(req.Queue)), ",")
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT c.pull_number`+currentRecentRunFrom+` WHERE c.project_id=? AND v.source=? AND c.pull_number IN (`+in+`)`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var number int64
			if err := rows.Scan(&number); err != nil {
				return err
			}
			workerReportPulls[number] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	selected := map[string]map[string]bool{}
	totals := make(map[int64]summaryTotals, len(req.Queue))
	for _, spec := range []historyRecordSpec{historyPullRecord, historyRunRecord, historyAttemptRecord, historyRetiredRecord} {
		selected[spec.memberships] = map[string]bool{}
	}
	keep := func(spec historyRecordSpec, keys ...any) { selected[spec.memberships][mustJSON(keys)] = true }
	for position, pull := range req.Queue {
		total := summaryTotals{runs: int64(len(pull.Runs)), attempts: int64(len(pull.Attempts))}
		for _, run := range pull.Runs {
			if run.Outcome == "completed" {
				if err := total.channels.add(run.Channel, 1); err != nil {
					return err
				}
			}
			if !run.Complete {
				total.incomplete++
			}
		}
		recent := make([]RunSummary, 0, 3)
		for i := len(pull.Runs) - 1; i >= 0 && len(recent) < 3; i-- {
			recent = append(recent, summarizeRun(w.project, req.Source, pull.Number, pull.Runs[i]))
		}
		body := []any{pull.Title, pull.State, pull.HeadSHA, pull.BaseRef, pull.BaseSHA, pull.CIState, pull.Mergeability, pull.Complete, len(pull.Runs), len(pull.Attempts), mustJSON(recent), mustJSON(latestAttempts(pull.Attempts)), mustJSON(pullMetadata(pull)), int64(1)}
		for order, run := range pull.Runs {
			if err := w.run(ctx, tx, req.Source, pull.Number, order, run); err != nil {
				return err
			}
			keep(historyRunRecord, runOpaqueID(w.project, req.Source, run.SourceRunID))
		}
		for order, attempt := range pull.Attempts {
			if err := w.attempt(ctx, tx, req.Source, pull.Number, order, attempt); err != nil {
				return err
			}
			keep(historyAttemptRecord, req.Source, attempt.SourceAttemptID)
		}
		if workerReportPulls[pull.Number] {
			var err error
			recent, err = w.preserveWorkerReviewRuns(ctx, tx, pull.Number, len(pull.Runs), selected[historyRunRecord.memberships], &total, recent)
			if err != nil {
				return err
			}
		}
		body[8], body[10] = total.runs, mustJSON(recent)
		if err := w.pull(ctx, tx, pull.Number, position, body); err != nil {
			return err
		}
		keep(historyPullRecord, pull.Number)
		totals[pull.Number] = total
	}
	for position, retired := range req.Retired {
		if err := w.retired(ctx, tx, retired.Number, position, retired.Reason); err != nil {
			return err
		}
		keep(historyRetiredRecord, retired.Number)
	}
	if stable {
		delivery := req.Queue
		if delivery == nil {
			delivery = []PullInput{}
		}
		// Existing Delivery parents and positions are unchanged. Catalog-only
		// parents and all their child memberships keep their exact intervals.
		// Close omitted children only inside the incoming Delivery selection.
		for _, spec := range []historyRecordSpec{historyRunRecord, historyAttemptRecord} {
			if err := w.closeOmitted(ctx, tx, spec, selected[spec.memberships], delivery); err != nil {
				return err
			}
		}
	} else {
		if err := w.preserveReviewOnly(ctx, tx, req, selected, totals); err != nil {
			return err
		}
		for _, spec := range []historyRecordSpec{historyPullRecord, historyRunRecord, historyAttemptRecord, historyRetiredRecord} {
			if err := w.closeOmitted(ctx, tx, spec, selected[spec.memberships], nil); err != nil {
				return err
			}
		}
	}
	w.replacementTotals = totals
	return nil
}

func (w *historySnapshotWrite) closeOmitted(ctx context.Context, tx *sql.Tx, spec historyRecordSpec, selected map[string]bool, delivery []PullInput) error {
	// Stable source identity is selected globally inside the authorized set,
	// before filtering by title or display order.
	columns := strings.Join(spec.keys, ",")
	runs := spec.current == historyRunRecord.current
	if runs {
		// Bind any proof to the exact native version selected by this membership.
		columns = `m.id,EXISTS(SELECT 1 FROM review_run_versions v JOIN review_finding_versions f
 ON (f.project_id,f.run_id,f.run_version_revision)=(v.project_id,v.id,v.version_revision)
 WHERE (v.project_id,v.id,v.version_revision)=(m.project_id,m.id,m.version_revision)
 AND v.source='native-executor' AND f.operational_proof_json<>'null')`
	}
	query := "SELECT " + columns + " FROM " + spec.memberships + " m WHERE m.project_id=? AND m.end_revision IS NULL"
	args := []any{w.project}
	if delivery != nil {
		if len(delivery) == 0 {
			return nil
		}
		query += " AND pull_number IN (" + strings.TrimSuffix(strings.Repeat("?,", len(delivery)), ",") + ")"
		for _, pull := range delivery {
			args = append(args, pull.Number)
		}
	}
	rows, err := tx.QueryContext(ctx, query, args...)

	if err != nil {
		return err
	}
	var omitted [][]any
	for rows.Next() {
		keys, targets := make([]any, len(spec.keys)), make([]any, len(spec.keys))
		for i := range keys {
			targets[i] = &keys[i]
		}
		var hasProof bool
		if runs {
			targets = append(targets, &hasProof)
		}
		if err := rows.Scan(targets...); err != nil {
			rows.Close()
			return err
		}
		if !selected[mustJSON(keys)] {
			if hasProof {
				rows.Close()
				return core.Fail("observation_conflict", "An observation cannot omit a current native run with retained operational proof.", 409)
			}
			omitted = append(omitted, keys)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// Finish enumerating before changing the same membership table.
	for _, keys := range omitted {
		if err := w.remove(ctx, tx, spec, keys); err != nil {
			return err
		}
	}
	return nil
}

// Full Delivery replacement cannot discard separately recorded worker reviews.
// Move their catalog placements after the explicit queue and retain their exact
func addRecentDeliveryRun(recent []RunSummary, run RunSummary) []RunSummary {
	activityTime := func(r RunSummary) time.Time {
		value := r.FinishedAt
		if value == "" {
			value = r.StartedAt
		}
		at, _ := time.Parse(time.RFC3339Nano, value)
		return at
	}
	recent = append(recent, run)
	slices.SortStableFunc(recent, func(a, b RunSummary) int { return activityTime(b).Compare(activityTime(a)) })
	if len(recent) > 3 {
		return recent[:3]
	}
	return recent
}
