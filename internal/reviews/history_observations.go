package reviews

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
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
	basisEnabled, err := runOrderBasisInstalled(ctx, tx)
	if err != nil {
		return err
	}
	physicalWorkerReplay := basisEnabled && req.Source == subagentSource
	basisEnabled = basisEnabled && !physicalWorkerReplay
	workerReportPulls := make(map[int64]bool)
	if len(req.Queue) != 0 {
		args := make([]any, 0, len(req.Queue)+2)
		for _, pull := range req.Queue {
			args = append(args, pull.Number)
		}
		args = append(args, w.project, subagentSource)
		presenceSQL := workerReportPresenceQuery(len(req.Queue))
		if basisEnabled {
			presenceSQL = indexedWorkerReportPresenceQuery(len(req.Queue))
			args = args[:len(args)-1]
		}
		rows, err := tx.QueryContext(ctx, presenceSQL, args...)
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
	var retained []retainedReviewOnlyPull
	positions := make([]int, len(req.Queue))
	for i := range positions {
		positions[i] = i
	}
	if stable {
		for i, pull := range req.Queue {
			if err := tx.QueryRowContext(ctx, `SELECT position FROM review_current_pulls WHERE project_id=? AND number=?`, w.project, pull.Number).Scan(&positions[i]); err != nil {
				return err
			}
		}
	} else {
		retained, err = w.reviewOnlyOmissions(ctx, tx, req, basisEnabled)
		if err != nil {
			return err
		}
		if len(retained) != 0 && len(req.Queue) != 0 {
			positions, err = w.deliveryPositions(ctx, tx, req.Queue)
			if err != nil {
				return err
			}
		}
	}
	for index, pull := range req.Queue {
		position := positions[index]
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
			if basisEnabled {
				recent, err = w.stageDeliveryRunBasis(ctx, tx, req.Source, pull.Number, pull.Runs, selected[historyRunRecord.memberships], &total)
			} else {
				recent, err = w.preserveWorkerReviewRuns(ctx, tx, req.Source, pull.Number, pull.Runs, selected[historyRunRecord.memberships], &total)
			}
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
		if physicalWorkerReplay {
			if err := putRunOrderBasis(ctx, tx, w.project, pull.Number, w.revision, -1); err != nil {
				return err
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
			if err := w.closeOmitted(ctx, tx, spec, selected[spec.memberships], delivery, basisEnabled); err != nil {
				return err
			}
		}
	} else {
		if err := w.preserveReviewOnly(ctx, tx, req, retained, selected, totals, basisEnabled, physicalWorkerReplay); err != nil {
			return err
		}
		for _, spec := range []historyRecordSpec{historyPullRecord, historyRunRecord, historyAttemptRecord, historyRetiredRecord} {
			if err := w.closeOmitted(ctx, tx, spec, selected[spec.memberships], nil, basisEnabled); err != nil {
				return err
			}
		}
	}
	w.replacementTotals = totals
	return nil
}

func (w *historySnapshotWrite) closeOmitted(ctx context.Context, tx *sql.Tx, spec historyRecordSpec, selected map[string]bool, delivery []PullInput, basisEnabled bool) error {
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
	query := "SELECT " + columns + ",m.start_revision FROM " + spec.memberships + " m WHERE m.project_id=? AND m.end_revision IS NULL"
	if runs && basisEnabled {
		query = "SELECT " + columns + `,m.start_revision FROM review_delivery_child_candidates d CROSS JOIN review_run_memberships m
 ON (m.project_id,m.id)=(d.project_id,d.id) WHERE d.project_id=? AND m.end_revision IS NULL`
	}
	args := []any{w.project}
	if delivery != nil {
		if len(delivery) == 0 {
			return nil
		}
		if runs && basisEnabled {
			query += " AND d.pull_number IN ("
		} else {
			query += " AND m.pull_number IN ("
		}
		query += strings.TrimSuffix(strings.Repeat("?,", len(delivery)), ",") + ")"
		for _, pull := range delivery {
			args = append(args, pull.Number)
		}
	}
	rows, err := tx.QueryContext(ctx, query, args...)

	if err != nil {
		return err
	}
	type closure struct {
		keys  []any
		start int64
	}
	var omitted []closure
	for rows.Next() {
		keys, targets := make([]any, len(spec.keys)), make([]any, len(spec.keys))
		for i := range keys {
			targets[i] = &keys[i]
		}
		var hasProof bool
		if runs {
			targets = append(targets, &hasProof)
		}
		var start int64
		targets = append(targets, &start)
		if err := rows.Scan(targets...); err != nil {
			rows.Close()
			return err
		}
		if !selected[mustJSON(keys)] {
			if hasProof {
				rows.Close()
				return core.Fail("observation_conflict", "An observation cannot omit a current native run with retained operational proof.", 409)
			}
			if start < 1 || start >= w.revision {
				rows.Close()
				return historyInconsistent()
			}
			omitted = append(omitted, closure{keys, start})
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// Finish enumerating before changing the same membership table.
	batchColumns := "(" + strings.Join(spec.keys, ",") + ",start_revision)"
	for batch := range slices.Chunk(omitted, historyCurrentBatchSize) {
		args := make([]any, 0, 2+len(batch)*(len(spec.keys)+1))
		args = append(args, w.revision, w.project)
		for _, close := range batch {
			args = append(args, close.keys...)
			args = append(args, close.start)
		}
		result, err := w.exec(ctx, tx, "UPDATE "+spec.memberships+
			" SET end_revision=? WHERE project_id=? AND end_revision IS NULL AND "+
			batchColumns+" IN (VALUES "+historyBatchValues(len(batch), len(spec.keys)+1)+")", args...)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != int64(len(batch)) {
			return historyInconsistent()
		}
		for _, close := range batch {
			w.pending[spec.current+":"+mustJSON(close.keys)] = historyCurrentChange{spec: spec, keys: close.keys}
		}
	}
	return nil
}

// Reuse the prior slots of incoming members. Only a new member needs a
// fresh slot; omitted catalog or worker-owned rows never get displaced.
func (w *historySnapshotWrite) deliveryPositions(ctx context.Context, tx *sql.Tx, incoming []PullInput) ([]int, error) {
	positions := make([]int, 0, len(incoming))
	for _, pull := range incoming {
		var position int
		err := tx.QueryRowContext(ctx, `SELECT position FROM review_current_pulls WHERE project_id=? AND number=?`, w.project, pull.Number).Scan(&position)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		positions = append(positions, position)
	}
	slices.Sort(positions)
	additional := len(incoming) - len(positions)
	if additional == 0 {
		return positions, nil
	}
	var last int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),-1) FROM review_current_pulls WHERE project_id=?`, w.project).Scan(&last); err != nil {
		return nil, err
	}
	// Leave room for existing append-only writers to compute a next slot.
	if last >= math.MaxInt-additional {
		return nil, historyInconsistent()
	}
	for i := 1; i <= additional; i++ {
		positions = append(positions, last+i)
	}
	return positions, nil
}

type retainedReviewOnlyPull struct {
	number            int64
	position          int
	delivery          bool
	retirementVersion sql.NullInt64
}

// Full Delivery replacement cannot discard separately recorded worker reviews.
func (w *historySnapshotWrite) reviewOnlyOmissions(ctx context.Context, tx *sql.Tx, req ObservationRequest, basisEnabled bool) ([]retainedReviewOnlyPull, error) {
	incoming := make(map[int64]bool, len(req.Queue))
	for _, pull := range req.Queue {
		incoming[pull.Number] = true
	}
	query := `SELECT c.number,c.position,v.delivery_selected,rmm.version_revision FROM review_current_pulls c JOIN review_pull_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision LEFT JOIN review_current_retired rc ON rc.project_id=c.project_id AND rc.number=c.number
 LEFT JOIN review_retired_memberships rmm ON rmm.project_id=rc.project_id AND rmm.number=rc.number AND rmm.start_revision=rc.start_revision
 WHERE c.project_id=? AND (v.delivery_selected=0 OR EXISTS (`
	args := []any{w.project}
	if basisEnabled {
		query += `SELECT 1 FROM review_worker_run_totals t WHERE (t.project_id,t.pull_number)=(c.project_id,c.number)`
	} else {
		query += ` SELECT 1 FROM review_current_runs r JOIN review_run_memberships rm ON rm.project_id=r.project_id AND rm.id=r.id AND rm.start_revision=r.start_revision
 JOIN review_run_versions rv ON rv.project_id=rm.project_id AND rv.id=rm.id AND rv.version_revision=rm.version_revision
 WHERE r.project_id=c.project_id AND r.pull_number=c.number AND rv.source=?`
		args = append(args, subagentSource)
	}
	rows, err := tx.QueryContext(ctx, query+`)) ORDER BY c.position`, args...)
	if err != nil {
		return nil, err
	}
	var numbers []retainedReviewOnlyPull
	for rows.Next() {
		var n retainedReviewOnlyPull
		if err = rows.Scan(&n.number, &n.position, &n.delivery, &n.retirementVersion); err != nil {
			rows.Close()
			return nil, err
		}
		if !incoming[n.number] {
			numbers = append(numbers, n)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return numbers, nil
}

func (w *historySnapshotWrite) preserveReviewOnly(ctx context.Context, tx *sql.Tx, req ObservationRequest, numbers []retainedReviewOnlyPull, selected map[string]map[string]bool, totals map[int64]summaryTotals, basisEnabled, physicalWorkerReplay bool) error {
	retirementPosition := len(req.Retired)
	var catalogOnly []int64
	for _, prior := range numbers {
		number := prior.number
		keys := []any{number}
		key := mustJSON(keys)
		if prior.retirementVersion.Valid && !selected[historyRetiredRecord.memberships][key] {
			// Preserve the existing version when its parent survives omission.
			// Explicit retirements already own the positions at the front.
			if err := w.membership(ctx, tx, historyRetiredRecord, keys, prior.retirementVersion.Int64, []any{retirementPosition}); err != nil {
				return err
			}
			selected[historyRetiredRecord.memberships][key] = true
			retirementPosition++
		}
		if prior.delivery {
			body, _, err := retainedTransferPullBody(ctx, tx, w.project, number)
			if err != nil {
				return err
			}
			total := summaryTotals{}
			var recent []RunSummary
			if basisEnabled {
				recent, err = w.stageDeliveryRunBasis(ctx, tx, req.Source, number, nil, selected[historyRunRecord.memberships], &total)
			} else {
				recent, err = w.preserveWorkerReviewRuns(ctx, tx, req.Source, number, nil, selected[historyRunRecord.memberships], &total)
			}
			if err != nil {
				return err
			}
			if physicalWorkerReplay {
				if err := putRunOrderBasis(ctx, tx, w.project, number, w.revision, -1); err != nil {
					return err
				}
			}
			body[7], body[8], body[9], body[10], body[11], body[13] = int64(0), total.runs, int64(0), mustJSON(recent), "[]", int64(0)
			if err = w.pull(ctx, tx, number, prior.position, body); err != nil {
				return err
			}
			selected[historyPullRecord.memberships][mustJSON([]any{number})] = true
			totals[number] = total
			continue
		}
		// An unrelated catalog parent keeps its exact membership, current pointer and totals.
		selected[historyPullRecord.memberships][key] = true
		catalogOnly = append(catalogOnly, number)
	}
	for batch := range slices.Chunk(catalogOnly, historyCurrentBatchSize) {
		args := []any{w.project}
		for _, number := range batch {
			args = append(args, number)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		for _, spec := range []historyRecordSpec{historyRunRecord, historyAttemptRecord} {
			table := spec.current
			if basisEnabled && spec.current == historyRunRecord.current {
				table = "review_delivery_child_candidates"
			}
			children, err := tx.QueryContext(ctx, "SELECT "+strings.Join(spec.keys, ",")+" FROM "+table+" WHERE project_id=? AND pull_number IN ("+placeholders+")", args...)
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

// The incoming pull list is already request-bounded. A correlated existence
// probe stops at the first matching worker instead of reading every worker
// merely to deduplicate the distinct pull numbers.
func workerReportPresenceQuery(count int) string {
	wanted := strings.TrimSuffix(strings.Repeat("(?),", count), ",")
	return `WITH wanted(pull_number) AS (VALUES ` + wanted + `)
 SELECT wanted.pull_number FROM wanted WHERE EXISTS (
 SELECT 1` + currentRecentRunFrom + `
 WHERE c.project_id=? AND c.pull_number=wanted.pull_number AND v.source=?)`
}

// Worker reports belong to their original producer, not the Delivery
// snapshot. Keep their immutable versions and use the same merged order for
// compact summaries and physical memberships, from which current reads,
// updates, and rebuilds independently select the first three.
func (w *historySnapshotWrite) preserveWorkerReviewRuns(ctx context.Context, tx *sql.Tx, source string, number int64, incoming []RunInput, selected map[string]bool, total *summaryTotals) ([]RunSummary, error) {
	type placement struct {
		id      string
		version int64
		prior   int64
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
	rows, err := w.historyRead(tx).QueryContext(ctx, `SELECT m.version_revision,m.run_order,m.pull_number,m.end_revision,`+currentRecentRunColumns+`,c.run_order`+currentRecentRunFrom+` WHERE c.project_id=? AND c.pull_number=? AND v.source=? ORDER BY c.run_order DESC`, w.project, number, subagentSource)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var version, membershipOrder, membershipPull int64
		var membershipEnd sql.NullInt64
		row := prefixedRunScanner{rows: rows, prefix: []any{&version, &membershipOrder, &membershipPull, &membershipEnd}}
		run, err := scanOrderedCurrentRun(row, number)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if incomingIDs[run.summary.ID] || selected[mustJSON([]any{run.summary.ID})] {
			continue
		}
		if membershipEnd.Valid || membershipPull != number || membershipOrder != run.order || version < 1 || version >= w.revision {
			rows.Close()
			return nil, historyInconsistent()
		}
		placements = append(placements, placement{id: run.summary.ID, version: version, prior: membershipOrder, input: -1, instant: deliveryRunTime(run.summary.StartedAt, run.summary.FinishedAt)})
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
			// The exact joined open membership already proves this no-op.
			// Do not seek it again when the merge leaves its position unchanged.
			if int64(order) != item.prior {
				if err := w.membership(ctx, tx, historyRunRecord, keys, item.version, []any{number, order}); err != nil {
					return nil, err
				}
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

type prefixedRunScanner struct {
	rows   *sql.Rows
	prefix []any
}

func (s prefixedRunScanner) Scan(values ...any) error {
	return s.rows.Scan(append(s.prefix, values...)...)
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

func indexedWorkerReportPresenceQuery(count int) string {
	wanted := strings.TrimSuffix(strings.Repeat("(?),", count), ",")
	return `WITH wanted(pull_number) AS (VALUES ` + wanted + `)
 SELECT wanted.pull_number FROM wanted WHERE EXISTS (
 SELECT 1 FROM review_worker_run_totals t WHERE t.project_id=? AND t.pull_number=wanted.pull_number)`
}

// Worker placements and their immutable bodies are not rewritten in a
// Delivery refresh. Only request runs, exact top-three worker pointers and
// the new logical fence participate. The caller separately closes omitted
// non-workers without scanning protected producer rows.
func (w *historySnapshotWrite) stageDeliveryRunBasis(ctx context.Context, tx *sql.Tx, source string, number int64, incoming []RunInput, selected map[string]bool, total *summaryTotals) ([]RunSummary, error) {
	q := w.historyRead(tx)
	count, workerFront, err := seekDeliveryWorkers(ctx, q, w.project, number)
	if err != nil {
		return nil, err
	}
	if count > math.MaxInt64-total.runs {
		return nil, historyInconsistent()
	}
	total.runs += count
	// The worker subsystem emits completed, complete subagent runs only.
	if err := total.channels.add("subagent", count); err != nil {
		return nil, err
	}
	if len(incoming) == 0 {
		var hasDelivery bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_delivery_child_candidates WHERE project_id=? AND pull_number=?)`, w.project, number).Scan(&hasDelivery); err != nil {
			return nil, err
		}
		if !hasDelivery {
			// No run is being merged or removed. Preserve the existing basis,
			// including the physical append order of worker-only history.
			prior, err := effectiveRunOrderBasis(ctx, q, w.project, number, w.revision-1)
			if err != nil {
				return nil, err
			}
			front, err := currentRunFront(ctx, q, w.project, number, prior, nil)
			if err != nil {
				return nil, err
			}
			if int64(len(front)) != min(3, count) {
				return nil, historyInconsistent()
			}
			recent := make([]RunSummary, 0, len(front))
			for _, run := range front {
				if run.summary.Source != subagentSource || run.summary.Channel != "subagent" || !run.summary.Complete || run.summary.Outcome != "completed" {
					return nil, historyInconsistent()
				}
				recent = append(recent, run.summary)
			}
			return recent, nil
		}
	}
	firstOrder, err := allocatePhysicalRunOrder(ctx, q, w.project, number, w.revision)
	if err != nil {
		return nil, err
	}
	if firstOrder > math.MaxInt-len(incoming) {
		return nil, historyInconsistent()
	}
	fence := int64(firstOrder + len(incoming) - 1)
	basis := runOrderBasis{revision: w.revision, prefixEndOrder: fence}
	if err := putRunOrderBasis(ctx, tx, w.project, number, basis.revision, basis.prefixEndOrder); err != nil {
		return nil, err
	}
	type candidate struct {
		summary RunSummary
		key     runOrderKey
	}
	front := make([]candidate, 0, 3+len(incoming))
	for _, pointer := range workerFront {
		row := w.historyRead(tx).QueryRowContext(ctx, `SELECT `+currentRecentRunColumns+`,c.run_order`+currentRecentRunFrom+`
 WHERE (c.project_id,c.id,c.pull_number,c.start_revision,c.run_order)=(?,?,?,?,?) AND v.source=? AND v.channel='subagent' AND v.complete=1 AND v.outcome='completed'`,
			w.project, pointer.id, number, pointer.revision, pointer.order, subagentSource)
		run, err := scanOrderedCurrentRun(row, number)
		if err != nil {
			return nil, err
		}
		front = append(front, candidate{run.summary, basis.key(pointer.id, pointer.order, true, run.summary.StartedAt, run.summary.FinishedAt)})
	}
	for i, run := range incoming {
		order := firstOrder + i
		summary := summarizeRun(w.project, source, number, run)
		if err := w.run(ctx, tx, source, number, order, run); err != nil {
			return nil, err
		}
		selected[mustJSON([]any{summary.ID})] = true
		front = append(front, candidate{summary, basis.key(summary.ID, int64(order), false, run.StartedAt, run.FinishedAt)})
	}
	slices.SortFunc(front, func(a, b candidate) int {
		if a.key.newestBefore(b.key) {
			return -1
		}
		if b.key.newestBefore(a.key) {
			return 1
		}
		return 0
	})
	recent := make([]RunSummary, 0, 3)
	for _, item := range front[:min(3, len(front))] {
		recent = append(recent, item.summary)
	}
	return recent, nil
}
