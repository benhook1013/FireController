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
	var hasProgress, hasProgressArchive bool
	if err := q.QueryRowContext(ctx, `SELECT
        EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='job_progress'),
        EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='job_progress_history')`).Scan(&hasProgress, &hasProgressArchive); err != nil {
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
			if retained.Progress != nil {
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
	if err := rows.Err(); err != nil {
		return err
	}
	if !hasProgressArchive {
		return nil
	}
	return validateRetainedProgressOverlap(ctx, q)
}

// Unified progress is recorded in job history only after the one-time legacy
// conversion, which does not rewrite job history. Prepared imports can emit
// several progress rows at revision 1, so that revision cannot prove a pair.
// At a later native revision, an archived edit and its job snapshot share
// the exact revision, actor and write timestamp. Check only retained overlaps:
// either archive may be pruned without the other.
func validateRetainedProgressOverlap(ctx context.Context, q historySnapshotReader) error {
	// Scan the progress archive once and probe job history by its composite
	// primary key; this also works on backups before the progress retention index.
	rows, err := q.QueryContext(ctx, `SELECT
		CASE WHEN typeof(h.state_json)='text' AND length(CAST(h.state_json AS BLOB))<=? THEN h.state_json END,
		CASE WHEN typeof(p.summary)='text' AND length(CAST(p.summary AS BLOB))<=8192 THEN p.summary END,
		CASE WHEN typeof(p.next)='text' AND length(CAST(p.next AS BLOB))<=8192 THEN p.next END,
		CASE WHEN typeof(p.blocker)='text' AND length(CAST(p.blocker AS BLOB))<=4096 THEN p.blocker END,
		CASE WHEN typeof(p.evidence_json)='text' AND length(CAST(p.evidence_json AS BLOB))<=65536 THEN p.evidence_json END
		FROM job_progress_history p
		CROSS JOIN job_history h ON h.project_id=p.project_id AND h.job_id=p.job_id AND h.revision=p.job_revision
			AND h.actor_id=p.actor_id AND h.created_at=p.created_at
		WHERE p.job_revision>1`, maxJobContext)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var state, summary, next, blocker, evidence sql.NullString
		if err := rows.Scan(&state, &summary, &next, &blocker, &evidence); err != nil {
			return err
		}
		var snapshot struct {
			Progress *progress `json:"progress"`
		}
		if !state.Valid || json.Unmarshal([]byte(state.String), &snapshot) != nil {
			return jobHistoryUnavailable()
		}
		if snapshot.Progress == nil {
			continue // legacy snapshot, not an exact copy of migrated progress
		}
		if !summary.Valid || !next.Valid || !blocker.Valid || !evidence.Valid {
			return jobHistoryUnavailable()
		}
		archived, err := decodeProgress(summary.String, next.String, blocker.String, evidence.String)
		if err != nil || !reflect.DeepEqual(*snapshot.Progress, archived) {
			return jobHistoryUnavailable()
		}
	}
	return rows.Err()
}
