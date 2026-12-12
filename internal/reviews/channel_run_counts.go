package reviews

import (
	"context"
	"database/sql"
)

// ChannelRunCounts counts completed review outcomes in the selected snapshot,
// including clean and unfinalized reviews. RunCount separately counts all
// retained history records, including failed captures; neither grants credit.
type ChannelRunCounts struct {
	Hosted   int64 `json:"hosted"`
	CLI      int64 `json:"cli"`
	Subagent int64 `json:"subagent"`
	Manual   int64 `json:"manual"`
}

// Valid uses subtraction so malformed large counters cannot overflow a sum.
func (c ChannelRunCounts) Valid(total int64) bool {
	if total < 0 {
		return false
	}
	for _, n := range []int64{c.Hosted, c.CLI, c.Subagent, c.Manual} {
		if n < 0 || n > total {
			return false
		}
		total -= n
	}
	return true
}
func (c *ChannelRunCounts) add(channel string, delta int64) error {
	switch channel {
	case "hosted":
		c.Hosted += delta
	case "cli":
		c.CLI += delta
	case "subagent":
		c.Subagent += delta
	case "manual":
		c.Manual += delta
	default:
		return historyInconsistent()
	}
	return nil
}

const channelRunCountColumns = "hosted_run_count,cli_run_count,subagent_run_count,manual_run_count"

const channelRunCountAggregate = `SELECT coalesce(sum(v.channel='hosted'),0),coalesce(sum(v.channel='cli'),0),coalesce(sum(v.channel='subagent'),0),coalesce(sum(v.channel='manual'),0)
 FROM review_current_runs r
 CROSS JOIN review_run_memberships m ON m.project_id=r.project_id AND m.id=r.id AND m.start_revision=r.start_revision AND m.pull_number=r.pull_number AND m.run_order=r.run_order
 CROSS JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision AND v.pull_number=m.pull_number
 WHERE r.project_id=t.project_id AND r.pull_number=t.pull_number AND v.outcome='completed'`

func validateChannelRunCounts(ctx context.Context, q HistoryQuery) error {
	var bad bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM review_current_totals t WHERE typeof(hosted_run_count)!='integer' OR typeof(cli_run_count)!='integer' OR typeof(subagent_run_count)!='integer' OR typeof(manual_run_count)!='integer' OR hosted_run_count<0 OR cli_run_count<0 OR subagent_run_count<0 OR manual_run_count<0 OR run_count<hosted_run_count+cli_run_count+subagent_run_count+manual_run_count OR ("+channelRunCountColumns+")!=("+channelRunCountAggregate+"))").Scan(&bad)
	if err != nil {
		return err
	}
	if bad {
		return historyInconsistent()
	}
	return nil
}

// The workspace check and both branches run inside the caller's captured read
// transaction. Mutable current caches never label a pinned historical response.
func fillChannelRunCounts(ctx context.Context, tx *sql.Tx, project string, meta snapshotMeta, pull *PullSummary) error {
	var current bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_workspace WHERE project_id=? AND snapshot_id=? AND revision=?)`, project, meta.SnapshotID, meta.Revision).Scan(&current); err != nil {
		return err
	}
	var counts ChannelRunCounts
	if current {
		if err := tx.QueryRowContext(ctx, `SELECT `+channelRunCountColumns+` FROM review_current_totals WHERE project_id=? AND pull_number=?`, project, pull.Number).Scan(&counts.Hosted, &counts.CLI, &counts.Subagent, &counts.Manual); err != nil {
			return err
		}
	} else {
		rows, err := tx.QueryContext(ctx, historicalChannelRunCountsSQL, project, pull.Number, meta.Revision, meta.Revision)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var channel string
			var count int64
			if err = rows.Scan(&channel, &count); err != nil {
				return err
			}
			if err = counts.add(channel, count); err != nil {
				return err
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	if !counts.Valid(pull.RunCount) {
		return historyInconsistent()
	}
	pull.RunCounts = counts
	return nil
}

const historicalChannelRunCountsSQL = `SELECT v.channel,count(*)
 FROM review_run_memberships m INDEXED BY review_run_memberships_page
 CROSS JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision AND v.pull_number=m.pull_number
 WHERE m.project_id=? AND m.pull_number=? AND m.start_revision<=? AND (m.end_revision IS NULL OR ?<m.end_revision) AND v.outcome='completed'
 GROUP BY v.channel`
