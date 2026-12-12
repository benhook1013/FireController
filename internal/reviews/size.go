package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewsize"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

// Size limits are read-only context. The suggestion is a presentation preference;
// the maximum remains owned and enforced by review execution policy.
func readSizeLimits(ctx context.Context, tx *sql.Tx, project string) (reviewsize.Limits, error) {
	var limits reviewsize.Limits
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='table' AND name IN ('project_presentations','review_policy_config')`)
	if err != nil {
		return limits, err
	}
	tables := map[string]bool{}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			rows.Close()
			return limits, err
		}
		tables[name] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return limits, err
	}
	for _, spec := range []struct {
		table, query, field string
		value               *int64
	}{
		{"project_presentations", `SELECT state_json FROM project_presentations WHERE project_id=?`, "suggested_max_pr_files", &limits.Suggested},
		{"review_policy_config", `SELECT body_json FROM review_policy_config WHERE project_id=? ORDER BY revision DESC LIMIT 1`, "max_review_files", &limits.Maximum},
	} {
		if !tables[spec.table] {
			continue
		}
		var raw string
		err = tx.QueryRowContext(ctx, spec.query, project).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return limits, err
		}
		if len(raw) > 20<<10 {
			return limits, historyInconsistent()
		}
		var fields map[string]json.RawMessage
		if strictjson.Decode([]byte(raw), &fields) != nil || fields == nil {
			return limits, historyInconsistent()
		}
		if value, found := fields[spec.field]; found {
			if string(value) == "null" || json.Unmarshal(value, spec.value) != nil || *spec.value < 0 || *spec.value > 100000 {
				return limits, historyInconsistent()
			}
		}
	}
	return limits, nil
}

func storedReviewSize(ctx context.Context, tx *sql.Tx, project, snapshot string, number int64, files *int64, retained int64, limits reviewsize.Limits) *reviewsize.Assessment {
	if limits.Suggested == 0 && limits.Maximum == 0 {
		return nil
	}
	var completed int64
	if retained > 0 {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM review_runs WHERE project_id=? AND snapshot_id=? AND pull_number=? AND outcome='completed' AND complete=1 AND attributable=1`, project, snapshot, number).Scan(&completed); err != nil {
			return reviewsize.Unavailable(number)
		}
	}
	if completed < 0 || completed > retained {
		return reviewsize.Unavailable(number)
	}
	return reviewsize.Assess(number, limits, files, &completed, retained)
}

func attachReviewSizes(ctx context.Context, tx *sql.Tx, project, snapshot string, items []PullSummary) {
	limits, err := readSizeLimits(ctx, tx, project)
	for i := range items {
		p := &items[i]
		if p.State != "open" && p.State != "unknown" {
			continue
		}
		if err != nil {
			p.ReviewSize = reviewsize.Unavailable(p.Number)
			continue
		}
		var files *int64
		if p.Diff != nil {
			v := p.Diff.Files
			files = &v
		}
		p.ReviewSize = storedReviewSize(ctx, tx, project, snapshot, p.Number, files, p.RunCount, limits)
	}
}

// CurrentReviewSize reads current size context for a read-only projection.
func CurrentReviewSize(ctx context.Context, tx *sql.Tx, project string, number int64) *reviewsize.Assessment {
	return reviewSizeAt(ctx, tx, project, "", number, "")
}

// ReceiptReviewSize provides optional size context without spending the write
// transaction's remaining budget. A nonempty head pins observed file counts.
func ReceiptReviewSize(ctx context.Context, tx *sql.Tx, project string, number int64, head string) *reviewsize.Assessment {
	const readLimit = 50 * time.Millisecond
	const writeSlack = 100 * time.Millisecond
	budget := readLimit
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-writeSlack)
	}
	if budget <= 0 || ctx.Err() != nil {
		return reviewsize.Unavailable(number)
	}
	optional, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	size := reviewSizeAt(optional, tx, project, "", number, head)
	if optional.Err() != nil {
		return reviewsize.Unavailable(number)
	}
	return size
}

func reviewSizeAt(ctx context.Context, tx *sql.Tx, project, selectedSnapshot string, number int64, head string) *reviewsize.Assessment {
	limits, err := readSizeLimits(ctx, tx, project)
	if err != nil {
		return reviewsize.Unavailable(number)
	}
	return reviewSizeWithLimits(ctx, tx, project, selectedSnapshot, number, head, limits)
}

func reviewSizeWithLimits(ctx context.Context, tx *sql.Tx, project, selectedSnapshot string, number int64, head string, limits reviewsize.Limits) *reviewsize.Assessment {
	if limits.Suggested == 0 && limits.Maximum == 0 {
		return nil
	}
	var installed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_workspace')`).Scan(&installed); err != nil {
		return reviewsize.Unavailable(number)
	}
	if !installed {
		return reviewsize.Assess(number, limits, nil, nil, 0)
	}
	var snapshot, raw, state, observedHead string
	var retained int64
	var err error
	if selectedSnapshot == "" {
		err = tx.QueryRowContext(ctx, `SELECT w.snapshot_id,p.metadata_json,p.run_count,p.state,p.head_sha FROM review_workspace w JOIN review_pulls p ON p.project_id=w.project_id AND p.snapshot_id=w.snapshot_id WHERE w.project_id=? AND p.number=?`, project, number).Scan(&snapshot, &raw, &retained, &state, &observedHead)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT snapshot_id,metadata_json,run_count,state,head_sha FROM review_pulls WHERE project_id=? AND snapshot_id=? AND number=?`, project, selectedSnapshot, number).Scan(&snapshot, &raw, &retained, &state, &observedHead)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return reviewsize.Assess(number, limits, nil, nil, 0)
	}
	if err != nil {
		return reviewsize.Unavailable(number)
	}
	metadata, err := ReadPullMetadata(raw, state)
	if err != nil {
		return reviewsize.Unavailable(number)
	}
	var files *int64
	if metadata.Diff != nil && (head == "" || observedHead == head) {
		v := metadata.Diff.Files
		files = &v
	}
	return storedReviewSize(ctx, tx, project, snapshot, number, files, retained, limits)
}
