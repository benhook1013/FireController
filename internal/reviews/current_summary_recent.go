package reviews

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"

	"github.com/benhook1013/FireController/internal/strictjson"
)

// Three admitted summaries, including escaped coverage limits, fit below 512 KiB.
const maxCurrentRecentSummaryBytes = 512 << 10

// Fetch at most each admitted text limit plus one refusal byte. Invalid
// numeric storage must not reach a numeric scanner as an unbounded string.
const currentRecentRunColumns = `CAST(substr(CAST(v.id AS BLOB),1,129) AS TEXT),
 CAST(substr(CAST(v.source AS BLOB),1,129) AS TEXT),
 CAST(substr(CAST(v.source_run_id AS BLOB),1,257) AS TEXT),
 CAST(substr(CAST(v.channel AS BLOB),1,9) AS TEXT),
 CASE WHEN v.head_sha='' THEN '' ELSE CAST(substr(CAST(v.head_sha AS BLOB),1,41) AS TEXT) END,
 CASE WHEN v.reviewer='' THEN '' ELSE CAST(substr(CAST(v.reviewer AS BLOB),1,129) AS TEXT) END,
 CAST(substr(CAST(v.scope AS BLOB),1,129) AS TEXT),
 CAST(substr(CAST(v.outcome AS BLOB),1,13) AS TEXT),
 CASE WHEN typeof(v.attributable)='integer' THEN v.attributable END,
 CASE WHEN typeof(v.complete)='integer' THEN v.complete END,
 CASE WHEN v.started_at='' THEN '' ELSE CAST(substr(CAST(v.started_at AS BLOB),1,65) AS TEXT) END,
 CASE WHEN v.finished_at='' THEN '' ELSE CAST(substr(CAST(v.finished_at AS BLOB),1,65) AS TEXT) END,
 CASE WHEN typeof(v.found)='integer' THEN v.found END,
 CASE WHEN typeof(v.accepted)='integer' THEN v.accepted END,
 CASE WHEN typeof(v.routed)='integer' THEN v.routed END,
 CASE WHEN typeof(v.finalized)='integer' THEN v.finalized END,
 CASE WHEN typeof(v.fixed)='integer' THEN v.fixed END,
 CAST(substr(CAST(v.coverage_limits_json AS BLOB),1,102401) AS TEXT)`

const currentRecentRunFrom = ` FROM review_current_runs c
 CROSS JOIN review_run_memberships m ON m.project_id=c.project_id AND m.id=c.id AND m.start_revision=c.start_revision
 CROSS JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision`

func currentRecentRunsQuery(touched int) string {
	query := `SELECT ` + currentRecentRunColumns + `,CASE WHEN typeof(c.run_order)='integer' THEN c.run_order END` + currentRecentRunFrom + ` WHERE c.project_id=? AND c.pull_number=?`
	if touched > 0 {
		query += ` AND c.id NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", touched), ",") + `)`
	}
	return query + ` ORDER BY c.run_order DESC LIMIT 3`
}

type orderedCurrentRun struct {
	summary RunSummary
	order   int64
}

func scanOrderedCurrentRun(row interface{ Scan(...any) error }, number int64) (orderedCurrentRun, error) {
	var run orderedCurrentRun
	var limits string
	r := &run.summary
	r.PullNumber = number
	if err := row.Scan(&r.ID, &r.Source, &r.SourceRunID, &r.Channel, &r.HeadSHA, &r.Reviewer, &r.Scope, &r.Outcome, &r.Attributable, &r.Complete, &r.StartedAt, &r.FinishedAt, &r.Found, &r.Accepted, &r.Routed, &r.Finalized, &r.Fixed, &limits, &run.order); err != nil {
		return run, err
	}
	if !validText(r.ID, 128, true) || !validText(r.Source, 128, true) || !validText(r.SourceRunID, 256, true) || !validText(r.Reviewer, 128, false) || !validText(r.Scope, 128, true) || !validSHA(r.HeadSHA) || !validText(r.StartedAt, 64, false) || !validText(r.FinishedAt, 64, false) || !oneOf(r.Channel, "hosted", "cli", "manual", "subagent") || !oneOf(r.Outcome, "completed", "active", "prepared", "posting", "failed", "cancelled", "rate_limited", "uncertain", "unknown") {
		return run, historyInconsistent()
	}
	if len(limits) > 100<<10 || json.Unmarshal([]byte(limits), &r.CoverageLimits) != nil || r.CoverageLimits == nil || len(r.CoverageLimits) > 16 {
		return run, historyInconsistent()
	}
	for _, limit := range r.CoverageLimits {
		if !validText(limit, 1024, true) {
			return run, historyInconsistent()
		}
	}
	return run, nil
}

// Validate only the selected current front. Missing producer source is the
// existing read fallback; every other consumed field and position must match.
// Decode at most three records rather than allocating an attacker-sized array.
func validateCurrentRecentSummary(ctx context.Context, q HistoryQuery, project string, number int64, stored string) error {
	if len(stored) > maxCurrentRecentSummaryBytes {
		return historyInconsistent()
	}
	d := json.NewDecoder(strings.NewReader(stored))
	opening, err := d.Token()
	if err != nil || opening != json.Delim('[') {
		return historyInconsistent()
	}
	previous := make([]RunSummary, 0, 3)
	for d.More() {
		if len(previous) == 3 {
			return historyInconsistent()
		}
		var raw json.RawMessage
		var item RunSummary
		if d.Decode(&raw) != nil || strictjson.Decode(raw, &item) != nil {
			return historyInconsistent()
		}
		previous = append(previous, item)
	}
	closing, err := d.Token()
	if err != nil || closing != json.Delim(']') {
		return historyInconsistent()
	}
	var extra json.RawMessage
	if d.Decode(&extra) != io.EOF {
		return historyInconsistent()
	}
	var revision int64
	if err := q.QueryRowContext(ctx, `SELECT coalesce((SELECT revision FROM review_workspace WHERE project_id=?),0)`, project).Scan(&revision); err != nil {
		return err
	}
	basis, err := effectiveRunOrderBasis(ctx, q, project, number, revision)
	if err != nil {
		return err
	}
	front, err := currentRunFront(ctx, q, project, number, basis, nil)
	if err != nil {
		return err
	}
	expected := make([]RunSummary, 0, len(front))
	for _, run := range front {
		expected = append(expected, run.summary)
	}
	if len(previous) != len(expected) {
		return historyInconsistent()
	}
	for i := range previous {
		if previous[i].Source == "" {
			previous[i].Source = expected[i].Source
		}
	}
	if mustJSON(previous) != mustJSON(expected) {
		return historyInconsistent()
	}
	return nil
}

// recentCurrentRuns reduces only the indexed old top three and the bounded
// staged changes. Historical intervals are not scanned, and current references
// remain unchanged until the caller has finished all prospective reads.
func (w *historySnapshotWrite) recentCurrentRuns(ctx context.Context, tx HistoryQuery, number int64) ([]RunSummary, error) {
	changed := []historyCurrentChange{}
	ids := []string{}
	for _, change := range w.pending {
		if change.spec.current == historyRunRecord.current {
			changed = append(changed, change)
			ids = append(ids, change.keys[0].(string))
		}
	}
	basis, err := effectiveRunOrderBasis(ctx, tx, w.project, number, w.revision)
	if err != nil {
		return nil, err
	}
	candidates, err := currentRunFront(ctx, tx, w.project, number, basis, ids)
	if err != nil {
		return nil, err
	}
	for _, change := range changed {
		if change.values == nil || change.values[1] != number {
			continue
		}
		row := tx.QueryRowContext(ctx, `SELECT `+currentRecentRunColumns+`,CASE WHEN typeof(m.run_order)='integer' THEN m.run_order END
 FROM review_run_memberships m CROSS JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision
 WHERE m.project_id=? AND m.id=? AND m.start_revision=? AND m.pull_number=?`, w.project, change.keys[0], change.values[0], number)
		run, err := scanOrderedCurrentRun(row, number)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, run)
	}
	sortCurrentFront(candidates, basis)
	if len(candidates) > 3 {
		candidates = candidates[:3]
	}
	result := make([]RunSummary, 0, len(candidates))
	for _, run := range candidates {
		result = append(result, run.summary)
	}
	return result, nil
}

func sortCurrentFront(candidates []orderedCurrentRun, basis runOrderBasis) {
	slices.SortFunc(candidates, func(a, b orderedCurrentRun) int {
		x := basis.key(a.summary.ID, a.order, a.summary.Source == subagentSource, a.summary.StartedAt, a.summary.FinishedAt)
		y := basis.key(b.summary.ID, b.order, b.summary.Source == subagentSource, b.summary.StartedAt, b.summary.FinishedAt)
		if x.newestBefore(y) {
			return -1
		}
		if y.newestBefore(x) {
			return 1
		}
		return 0
	})
}

func currentRunFront(ctx context.Context, q HistoryQuery, project string, pull int64, basis runOrderBasis, excluded []string) ([]orderedCurrentRun, error) {
	args := []any{project, pull}
	addExcluded := func(input string, args []any, field string) (string, []any) {
		if len(excluded) > 0 {
			input += ` AND ` + field + ` NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(excluded)), ",") + `)`
			for _, id := range excluded {
				args = append(args, id)
			}
		}
		return input, args
	}
	read := func(query string, args []any) ([]orderedCurrentRun, error) {
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		result := make([]orderedCurrentRun, 0, 3)
		for rows.Next() {
			r, err := scanOrderedCurrentRun(rows, pull)
			if err != nil {
				return nil, err
			}
			result = append(result, r)
		}
		return result, rows.Err()
	}
	if basis.revision == 0 {
		for _, id := range excluded {
			args = append(args, id)
		}
		return read(currentRecentRunsQuery(len(excluded)), args)
	}
	base := `SELECT ` + currentRecentRunColumns + `,c.run_order` + currentRecentRunFrom + ` WHERE c.project_id=? AND c.pull_number=?`
	suffix, suffixArgs := addExcluded(base+` AND c.run_order>?`, append(slices.Clone(args), basis.prefixEndOrder), "c.id")
	result, err := read(suffix+` ORDER BY c.run_order DESC LIMIT 3`, suffixArgs)
	if err != nil || len(result) == 3 {
		return result, err
	}

	// The suffix query found fewer than three survivors; at most two
	// unaffected workers can be skipped by the indexed prefix seek.
	worker, workerArgs := addExcluded(`SELECT id FROM review_worker_run_front WHERE project_id=? AND pull_number=? AND physical_order<=?`,
		append(slices.Clone(args), basis.prefixEndOrder), "id")
	worker += ` ORDER BY event_known DESC,event_seconds DESC,event_nanos DESC,physical_order DESC,id DESC LIMIT 3`
	nonworker, nonworkerArgs := addExcluded(`SELECT c.id,c.run_order,coalesce(nullif(v.finished_at,''),v.started_at) AS raw_time
 FROM review_delivery_child_candidates d CROSS JOIN review_current_runs c ON (c.project_id,c.id)=(d.project_id,d.id)
 CROSS JOIN review_run_memberships m ON (m.project_id,m.id,m.start_revision)=(c.project_id,c.id,c.start_revision)
 CROSS JOIN review_run_versions v ON (v.project_id,v.id,v.version_revision)=(m.project_id,m.id,m.version_revision)
 WHERE d.project_id=? AND d.pull_number=? AND c.run_order<=?`, append(slices.Clone(args), basis.prefixEndOrder), "c.id")
	nonworker = `WITH selected AS (` + nonworker + `), normalized AS (SELECT *,` + normalizedTimelineTimeSQL + ` AS timeline_time FROM selected)
 SELECT id FROM normalized ORDER BY ` + timelineKeySQL + ` DESC,run_order DESC LIMIT 3`
	ready, err := currentNonworkerFrontReady(ctx, q, project, pull)
	if err != nil {
		return nil, err
	}
	if ready {
		for _, part := range []struct {
			index, table, sourceTest string
		}{
			{"review_worker_run_chronological", "review_worker_run_front", "="},
			{"review_nonworker_run_chronological", "review_nonworker_run_front", "<>"},
		} {
			indexed, indexedArgs := addExcluded(`SELECT id,start_revision,physical_order FROM `+part.table+
				` INDEXED BY `+part.index+` WHERE project_id=? AND pull_number=? AND physical_order<=?`,
				append(slices.Clone(args), basis.prefixEndOrder), "id")
			indexed += ` ORDER BY event_known DESC,event_seconds DESC,event_nanos DESC,physical_order DESC,id DESC LIMIT 3`
			rows, err := q.QueryContext(ctx, indexed, indexedArgs...)
			if err != nil {
				return nil, err
			}
			var pointers []deliveryWorkerPointer
			for rows.Next() {
				var p deliveryWorkerPointer
				if err := rows.Scan(&p.id, &p.revision, &p.order); err != nil {
					rows.Close()
					return nil, err
				}
				pointers = append(pointers, p)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			if err := rows.Close(); err != nil {
				return nil, err
			}
			// Hydrate only the exact point winners. A general current-run
			// filter can choose the pull-order index and visit the whole pull.
			for _, p := range pointers {
				row := q.QueryRowContext(ctx, `SELECT `+currentRecentRunColumns+`,c.run_order`+currentRecentRunFrom+
					` WHERE (c.project_id,c.id,c.pull_number,c.start_revision,c.run_order)=(?,?,?,?,?) AND v.source`+part.sourceTest+`?`,
					project, p.id, pull, p.revision, p.order, subagentSource)
				winner, err := scanOrderedCurrentRun(row, pull)
				if err != nil {
					return nil, err
				}
				result = append(result, winner)
			}
		}
	} else {
		for _, part := range []struct {
			query string
			args  []any
		}{{worker, workerArgs}, {nonworker, nonworkerArgs}} {
			query := base + ` AND c.id IN (` + part.query + `)`
			chunk, err := read(query, append(slices.Clone(args), part.args...))
			if err != nil {
				return nil, err
			}
			result = append(result, chunk...)
		}
	}
	sortCurrentFront(result, basis)
	return result[:min(len(result), 3)], nil
}
