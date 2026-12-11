package reviewexec

import (
	"strings"
	"testing"
)

// Round progress runs these once per lane on every board load. Each must stay
// on the lane index rather than walking the project's whole operation history.
func TestRoundProgressLaneReadsUseLaneIndex(t *testing.T) {
	f, _, _ := cliAllowanceFixture(t)
	for name, query := range map[string]struct {
		sql  string
		args []any
	}{
		"cancelled wait":      {channelCancelledWaitSQL, []any{attemptProject, 1, "cli"}},
		"queued since":        {channelQueuedSinceSQL, []any{attemptProject, 1, "cli"}},
		"source retry":        {channelSourceRetrySQL, []any{attemptProject, 1, "cli", sourceRetryReason}},
		"activity evidence":   {activityEvidenceSQL, []any{attemptProject, 1, "hosted"}},
		"submission evidence": {submissionEvidenceSQL, []any{attemptProject, 1, HostedFinishedIncompleteReason}},
	} {
		rows, err := f.store.DB().Query("EXPLAIN QUERY PLAN "+query.sql, query.args...)
		if err != nil {
			t.Fatal(name, err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan += detail + "\n"
		}
		err = rows.Err()
		rows.Close()
		if err != nil || !strings.Contains(plan, "review_round_operations_scope (project_id=? AND pull_number=? AND channel=?") {
			t.Fatal(name, "does not use the lane index", plan, err)
		}
	}
}
