package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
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
	// Older backup schemas have no independent current progress table.
	var hasProgress bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='job_progress')`).Scan(&hasProgress); err != nil {
		return err
	}
	progressFields, progressJoin := ",NULL,NULL,NULL,NULL,NULL", ""
	if hasProgress {
		progressFields = `,p.job_revision,
			CASE WHEN typeof(p.summary)='text' AND length(CAST(p.summary AS BLOB))<=8192 THEN p.summary END,
			CASE WHEN typeof(p.next)='text' AND length(CAST(p.next AS BLOB))<=8192 THEN p.next END,
			CASE WHEN typeof(p.blocker)='text' AND length(CAST(p.blocker AS BLOB))<=4096 THEN p.blocker END,
			CASE WHEN typeof(p.evidence_json)='text' AND length(CAST(p.evidence_json AS BLOB))<=65536 THEN p.evidence_json END`
		progressJoin = " LEFT JOIN job_progress p ON p.project_id=j.project_id AND p.job_id=j.id"
	}
	rows, err := q.QueryContext(ctx, `SELECT h.project_id,h.job_id,h.revision,h.actor_id,
        CASE WHEN typeof(state_json)='text' AND length(CAST(state_json AS BLOB))<=? THEN state_json END,
        h.created_at,j.title,j.brief,COALESCE(j.worker_id,''),j.status,j.created_at,j.updated_at`+progressFields+`
        FROM job_history h LEFT JOIN jobs j ON j.project_id=h.project_id AND j.id=h.job_id AND j.revision=h.revision`+progressJoin+`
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
		var progressRevision sql.NullInt64
		var summary, next, blocker, evidence sql.NullString
		if err := rows.Scan(&project, &id, &item.Revision, &item.ActorID, &state, &item.CreatedAt, &title, &brief, &worker, &status, &created, &updated,
			&progressRevision, &summary, &next, &blocker, &evidence); err != nil {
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
			var retained struct {
				job
				Progress *progress `json:"progress"`
			}
			if json.Unmarshal(item.State, &retained) != nil || retained.job != current {
				return jobHistoryUnavailable()
			}
			if retained.Progress != nil && hasProgress {
				// Current progress can be inherited from an older job edit.
				// This row is authoritative for the current snapshot, unlike
				// a nearest surviving archived row after independent pruning.
				if !progressRevision.Valid || progressRevision.Int64 < 1 || progressRevision.Int64 > item.Revision ||
					!summary.Valid || !next.Valid || !blocker.Valid || !evidence.Valid {
					return jobHistoryUnavailable()
				}
				canonical, err := decodeProgress(summary.String, next.String, blocker.String, evidence.String)
				if err != nil || !reflect.DeepEqual(*retained.Progress, canonical) {
					return jobHistoryUnavailable()
				}
			}
		}
	}
	return rows.Err()
}
