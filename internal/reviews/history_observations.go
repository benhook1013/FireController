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
		if workerReportPulls[pull.Number] {
			var err error
			recent, err = w.preserveWorkerReviewRuns(ctx, tx, req.Source, pull.Number, pull.Runs, selected[historyRunRecord.memberships], &total)
			if err != nil {
				return err
			}
		} else {
			for i := len(pull.Runs) - 1; i >= 0 && len(recent) < 3; i-- {
				recent = append(recent, summarizeRun(w.project, req.Source, pull.Number, pull.Runs[i]))
			}
			for order, run := range pull.Runs {
				if err := w.run(ctx, tx, req.Source, pull.Number, order, run); err != nil {
					return err
				}
				keep(historyRunRecord, runOpaqueID(w.project, req.Source, run.SourceRunID))
			}
		}
		body := []any{pull.Title, pull.State, pull.HeadSHA, pull.BaseRef, pull.BaseSHA, pull.CIState, pull.Mergeability, pull.Complete, total.runs, len(pull.Attempts), mustJSON(recent), mustJSON(latestAttempts(pull.Attempts)), mustJSON(pullMetadata(pull)), int64(1)}
		for order, attempt := range pull.Attempts {
			if err := w.attempt(ctx, tx, req.Source, pull.Number, order, attempt); err != nil {
				return err
			}
			keep(historyAttemptRecord, req.Source, attempt.SourceAttemptID)
		}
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
// immutable bodies and child memberships. Queue positions are not review IDs.
func (w *historySnapshotWrite) preserveReviewOnly(ctx context.Context, tx *sql.Tx, req ObservationRequest, selected map[string]map[string]bool, totals map[int64]summaryTotals) error {
	rows, err := tx.QueryContext(ctx, `SELECT c.number,v.delivery_selected,rmm.version_revision FROM review_current_pulls c JOIN review_pull_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision LEFT JOIN review_current_retired rc ON rc.project_id=c.project_id AND rc.number=c.number
 LEFT JOIN review_retired_memberships rmm ON rmm.project_id=rc.project_id AND rmm.number=rc.number AND rmm.start_revision=rc.start_revision
 WHERE c.project_id=? AND (v.delivery_selected=0 OR EXISTS (
 SELECT 1 FROM review_current_runs r JOIN review_run_memberships rm ON rm.project_id=r.project_id AND rm.id=r.id AND rm.start_revision=r.start_revision
 JOIN review_run_versions rv ON rv.project_id=rm.project_id AND rv.id=rm.id AND rv.version_revision=rm.version_revision
 WHERE r.project_id=c.project_id AND r.pull_number=c.number AND rv.source=?)) ORDER BY c.position`, w.project, subagentSource)
	if err != nil {
		return err
	}
	type retainedPull struct {
		number            int64
		delivery          bool
		retirementVersion sql.NullInt64
	}
	var numbers []retainedPull
	for rows.Next() {
		var n retainedPull
		if err = rows.Scan(&n.number, &n.delivery, &n.retirementVersion); err != nil {
			rows.Close()
			return err
		}
		if !selected[historyPullRecord.memberships][mustJSON([]any{n.number})] {
			numbers = append(numbers, n)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for i, prior := range numbers {
		number := prior.number
		keys := []any{number}
		key := mustJSON(keys)
		if prior.retirementVersion.Valid && !selected[historyRetiredRecord.memberships][key] {
			// Preserve the existing version when its parent survives omission.
			// Explicit retirements already own the positions at the front.
			if err := w.membership(ctx, tx, historyRetiredRecord, keys, prior.retirementVersion.Int64, []any{len(req.Retired) + i}); err != nil {
				return err
			}
			selected[historyRetiredRecord.memberships][key] = true
		}
		body, _, err := retainedTransferPullBody(ctx, tx, w.project, number)
		if err != nil {
			return err
		}
		if prior.delivery {
			total := summaryTotals{}
			recent, err := w.preserveWorkerReviewRuns(ctx, tx, req.Source, number, nil, selected[historyRunRecord.memberships], &total)
			if err != nil {
				return err
			}
			body[7], body[8], body[9], body[10], body[11], body[13] = int64(0), total.runs, int64(0), mustJSON(recent), "[]", int64(0)
			if err = w.pull(ctx, tx, number, len(req.Queue)+i, body); err != nil {
				return err
			}
			selected[historyPullRecord.memberships][mustJSON([]any{number})] = true
			totals[number] = total
			continue
		}
		if err = w.pull(ctx, tx, number, len(req.Queue)+i, body); err != nil {
			return err
		}
		selected[historyPullRecord.memberships][mustJSON([]any{number})] = true
		total, err := readSummaryTotals(ctx, tx, w.project, number)
		if err != nil {
			return err
		}
		totals[number] = total
		for _, spec := range []historyRecordSpec{historyRunRecord, historyAttemptRecord} {
			children, err := tx.QueryContext(ctx, "SELECT "+strings.Join(spec.keys, ",")+" FROM "+spec.current+" WHERE project_id=? AND pull_number=?", w.project, number)
			if err != nil {
				return err
			}
			for children.Next() {
				keys, targets := make([]any, len(spec.keys)), make([]any, len(spec.keys))
				for j := range keys {
					targets[j] = &keys[j]
				}
				if err = children.Scan(targets...); err != nil {
					children.Close()
					return err
				}
				selected[spec.memberships][mustJSON(keys)] = true
			}
			err = children.Err()
			children.Close()
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Worker reports belong to their original producer, not the Delivery
// snapshot. Keep their immutable versions and use the same merged order for
// compact summaries and physical memberships, from which current reads,
// updates, and rebuilds independently select the first three.
func (w *historySnapshotWrite) preserveWorkerReviewRuns(ctx context.Context, tx *sql.Tx, source string, number int64, incoming []RunInput, selected map[string]bool, total *summaryTotals) ([]RunSummary, error) {
	type placement struct {
		id      string
		version int64
		input   int
		instant time.Time
	}
	placements := make([]placement, 0, len(incoming))
	incomingIDs := make(map[string]bool, len(incoming))
	// At equal times keep the ordinary newest-first Delivery order and the
	// prior newest-first worker positions. Unreported times sort last.
	for i := len(incoming) - 1; i >= 0; i-- {
		run := incoming[i]
		id := runOpaqueID(w.project, source, run.SourceRunID)
		incomingIDs[id] = true
		placements = append(placements, placement{id: id, input: i, instant: deliveryRunTime(run.StartedAt, run.FinishedAt)})
	}
	workerFront := make([]RunSummary, 0, 3)
	rows, err := w.historyRead(tx).QueryContext(ctx, `SELECT m.version_revision,`+currentRecentRunColumns+`,c.run_order`+currentRecentRunFrom+` WHERE c.project_id=? AND c.pull_number=? AND v.source=? ORDER BY c.run_order DESC`, w.project, number, subagentSource)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var version int64
		row := prefixedVersionScanner{rows: rows, version: &version}
		run, err := scanOrderedCurrentRun(row, number)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if incomingIDs[run.summary.ID] || selected[mustJSON([]any{run.summary.ID})] {
			continue
		}
		placements = append(placements, placement{id: run.summary.ID, version: version, input: -1, instant: deliveryRunTime(run.summary.StartedAt, run.summary.FinishedAt)})
		total.runs++
		if run.summary.Outcome == "completed" {
			if err := total.channels.add(run.summary.Channel, 1); err != nil {
				rows.Close()
				return nil, err
			}
		}
		if !run.summary.Complete {
			total.incomplete++
		}
		workerFront = addRecentDeliveryRun(workerFront, run.summary)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(placements, func(a, b placement) int { return b.instant.Compare(a.instant) })
	recent := make([]RunSummary, 0, 3)
	for i, item := range placements {
		order := len(placements) - 1 - i
		keys := []any{item.id}
		if item.input >= 0 {
			run := incoming[item.input]
			if err := w.run(ctx, tx, source, number, order, run); err != nil {
				return nil, err
			}
			if i < 3 {
				recent = append(recent, summarizeRun(w.project, source, number, run))
			}
		} else {
			if err := w.membership(ctx, tx, historyRunRecord, keys, item.version, []any{number, order}); err != nil {
				return nil, err
			}
			if i < 3 {
				index := slices.IndexFunc(workerFront, func(run RunSummary) bool { return run.ID == item.id })
				if index < 0 {
					return nil, historyInconsistent()
				}
				recent = append(recent, workerFront[index])
			}
		}
		selected[mustJSON(keys)] = true
	}
	return recent, nil
}

type prefixedVersionScanner struct {
	rows    *sql.Rows
	version *int64
}

func (s prefixedVersionScanner) Scan(values ...any) error {
	return s.rows.Scan(append([]any{s.version}, values...)...)
}

// Merge the two retained sources using the same actual event time. Older
// worker reports must not evict a newer Delivery run from compact summaries.
// Stable ordering preserves the original observation order for equal times.
func addRecentDeliveryRun(recent []RunSummary, run RunSummary) []RunSummary {
	recent = append(recent, run)
	slices.SortStableFunc(recent, func(a, b RunSummary) int {
		return deliveryRunTime(b.StartedAt, b.FinishedAt).Compare(deliveryRunTime(a.StartedAt, a.FinishedAt))
	})
	if len(recent) > 3 {
		return recent[:3]
	}
	return recent
}

func deliveryRunTime(started, finished string) time.Time {
	if finished == "" {
		finished = started
	}
	at, _ := time.Parse(time.RFC3339Nano, finished)
	return at
}
