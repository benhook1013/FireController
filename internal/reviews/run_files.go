package reviews

import (
	"context"
	"database/sql"
	"encoding/json"
)

// attachRunFiles shows the file count the round's PR checkpoint comment
// states: CLI reviewed files, or Hosted's materialized comparison count. A
// round without a checkpoint, or one whose checkpoint omits the count, shows none.
func attachRunFiles(ctx context.Context, tx *sql.Tx, project string, groups ...[]RunSummary) error {
	runs := make(map[string][]*RunSummary)
	ids := make([]string, 0)
	for _, group := range groups {
		for i := range group {
			run := &group[i]
			if run.Source != nativeSource || (run.Channel != "cli" && run.Channel != "hosted") {
				continue
			}
			if _, seen := runs[run.SourceRunID]; !seen {
				ids = append(ids, run.SourceRunID)
			}
			runs[run.SourceRunID] = append(runs[run.SourceRunID], run)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var available bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='review_checkpoint_publications' AND type='table')").Scan(&available); err != nil || !available {
		return err
	}
	selected, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.evidence_id,json_extract(c.body_json,'$.payload.pull_number'),json_extract(c.body_json,'$.payload.channel'),
		json_extract(c.body_json,'$.payload.head_sha'),json_extract(c.body_json,'$.payload.files')
		FROM json_each(?) selected JOIN review_checkpoint_publications c ON c.project_id=? AND c.evidence_id=selected.value
		WHERE json_type(c.body_json,'$.payload.files')='integer'`, string(selected), project)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, channel, head string
		var number, files int64
		if err := rows.Scan(&id, &number, &channel, &head, &files); err != nil {
			return err
		}
		if files < 0 {
			continue
		}
		for _, run := range runs[id] {
			if run.PullNumber == number && run.Channel == channel && run.HeadSHA == head {
				count := files
				run.Files = &count
			}
		}
	}
	return rows.Err()
}
