package reviews

import (
	"context"
	"database/sql"
	"strings"
)

// Full Delivery replacement cannot discard separately recorded worker reviews.
// Move their catalog placements after the explicit queue and retain their exact
// immutable bodies and child memberships. Queue positions are not review IDs.
func (w *historySnapshotWrite) preserveReviewOnly(ctx context.Context, tx *sql.Tx, req ObservationRequest, selected map[string]map[string]bool, totals map[int64]summaryTotals) error {
	delivery := "v.delivery_selected"
	if w.queueActive {
		// A retired catalog PR can have its current parent omitted, just as
		// before migration. Worker-owned history still retains its parent.
		delivery = "(" + currentQueueContainsCatalogPullSQL + " OR rc.number IS NOT NULL)"
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.number,`+delivery+`,rmm.version_revision FROM review_current_pulls c JOIN review_pull_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision LEFT JOIN review_current_retired rc ON rc.project_id=c.project_id AND rc.number=c.number
 LEFT JOIN review_retired_memberships rmm ON rmm.project_id=rc.project_id AND rmm.number=rc.number AND rmm.start_revision=rc.start_revision
 WHERE c.project_id=? AND (`+delivery+`=0 OR EXISTS (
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
			recent, err := w.preserveWorkerReviewRuns(ctx, tx, number, 0, selected[historyRunRecord.memberships], &total, []RunSummary{})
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
// snapshot. Keep their immutable versions while giving the merged membership
// distinct positions after the incoming runs.
func (w *historySnapshotWrite) preserveWorkerReviewRuns(ctx context.Context, tx *sql.Tx, number int64, order int, selected map[string]bool, total *summaryTotals, recent []RunSummary) ([]RunSummary, error) {
	rows, err := w.historyRead(tx).QueryContext(ctx, `SELECT m.version_revision,`+currentRecentRunColumns+`,c.run_order`+currentRecentRunFrom+` WHERE c.project_id=? AND c.pull_number=? AND v.source=? ORDER BY c.run_order`, w.project, number, subagentSource)
	if err != nil {
		return nil, err
	}
	type retainedRun struct {
		id      string
		version int64
	}
	var retained []retainedRun
	for rows.Next() {
		var version int64
		row := prefixedVersionScanner{rows: rows, version: &version}
		run, err := scanOrderedCurrentRun(row, number)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if selected[mustJSON([]any{run.summary.ID})] {
			continue
		}
		retained = append(retained, retainedRun{run.summary.ID, version})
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
		recent = append([]RunSummary{run.summary}, recent...)
		if len(recent) > 3 {
			recent = recent[:3]
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for offset, item := range retained {
		keys := []any{item.id}
		if err := w.membership(ctx, tx, historyRunRecord, keys, item.version, []any{number, order + offset}); err != nil {
			return nil, err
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
