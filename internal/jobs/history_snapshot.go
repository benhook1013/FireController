package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
)

type historySnapshotReader interface {
	queryer
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ValidateHistorySnapshot inspects every retained row without requiring that
// all intermediate revisions survived compaction. First and current revisions
// must remain; retained snapshots use the same validation as the history API.
func ValidateHistorySnapshot(ctx context.Context, q historySnapshotReader) error {
	var invalid bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j WHERE
        j.revision != COALESCE((SELECT MAX(h.revision) FROM job_history h WHERE h.project_id=j.project_id AND h.job_id=j.id),0)
        OR NOT EXISTS(SELECT 1 FROM job_history h WHERE h.project_id=j.project_id AND h.job_id=j.id AND h.revision=1))`).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return jobHistoryUnavailable()
	}
	rows, err := q.QueryContext(ctx, `SELECT h.project_id,h.job_id,h.revision,h.actor_id,
        CASE WHEN typeof(state_json)='text' AND length(CAST(state_json AS BLOB))<=? THEN state_json END,
        h.created_at,j.title,j.brief,COALESCE(j.worker_id,''),j.status,j.created_at,j.updated_at
        FROM job_history h LEFT JOIN jobs j ON j.project_id=h.project_id AND j.id=h.job_id AND j.revision=h.revision
        ORDER BY h.project_id,h.job_id,h.revision`, maxJobContext)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var project, id string
		var item historyEntry
		var state, title, brief, status, created, updated sql.NullString
		var worker string
		if err := rows.Scan(&project, &id, &item.Revision, &item.ActorID, &state, &item.CreatedAt, &title, &brief, &worker, &status, &created, &updated); err != nil {
			return err
		}
		item.State = []byte(state.String)
		if !state.Valid || !validStoredJobHistory(item, project, id) {
			return jobHistoryUnavailable()
		}
		// A current-revision row records this same job state. Older retained
		// revisions can differ, and legacy revisions can omit progress.
		if title.Valid {
			current := job{
				ID: id, ProjectID: project, Title: title.String, Brief: brief.String,
				WorkerID: worker, Status: status.String, Revision: item.Revision,
				CreatedAt: created.String, UpdatedAt: updated.String,
			}
			var retained job
			if json.Unmarshal(item.State, &retained) != nil || retained != current {
				return jobHistoryUnavailable()
			}
		}
	}
	return rows.Err()
}
