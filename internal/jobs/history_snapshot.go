package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"

	"github.com/benhook1013/FireController/internal/core"
)

type historySnapshotReader interface {
	queryer
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Bound the encoded snapshot relative to the authoritative opaque project ID.
// JSON can use six ASCII bytes per input byte. SQLite's storage encoding may
// be UTF-16, so the fixed part is scaled by the database's ASCII width.
const retainedHistoryState = `CASE WHEN typeof(h.state_json)='text' AND
 octet_length(h.state_json)<=?*octet_length('a')+6*octet_length(h.project_id) THEN h.state_json END`

func fitsRetainedHistoryState(stateBytes, projectBytes int) bool {
	// Check the allowance by division to avoid overflow on either platform.
	extra := stateBytes - maxJobContext
	return extra <= 0 || (extra-1)/6 < projectBytes
}

// ValidateHistorySnapshot inspects every retained row without requiring that
// all intermediate revisions survived compaction. First and current revisions
// must remain; field validation matches the history API, without its response budget.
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
		progressFields = `,CASE WHEN typeof(p.job_revision)='integer' THEN p.job_revision END,
			CASE WHEN typeof(p.summary)='text' AND octet_length(p.summary)<=8192*octet_length('a') THEN p.summary END,
			CASE WHEN typeof(p.next)='text' AND octet_length(p.next)<=8192*octet_length('a') THEN p.next END,
			CASE WHEN typeof(p.blocker)='text' AND octet_length(p.blocker)<=4096*octet_length('a') THEN p.blocker END,
			CASE WHEN typeof(p.evidence_json)='text' AND octet_length(p.evidence_json)<=65536*octet_length('a') THEN p.evidence_json END`
		progressJoin = " LEFT JOIN job_progress p ON p.project_id=j.project_id AND p.job_id=j.id AND j.revision=h.revision"
	}
	rows, err := q.QueryContext(ctx, `SELECT h.project_id,
        CASE WHEN typeof(h.job_id)='text' AND octet_length(h.job_id)<=128*octet_length('a') THEN h.job_id END,
        CASE WHEN typeof(h.revision)='integer' THEN h.revision END,
        CASE WHEN typeof(h.actor_id)='text' AND octet_length(h.actor_id)<=128*octet_length('a') THEN h.actor_id END,
        `+retainedHistoryState+`,
        CASE WHEN typeof(h.created_at)='text' AND octet_length(h.created_at)<=64*octet_length('a') THEN h.created_at END,
        COALESCE(j.revision=h.revision,0),
        CASE WHEN j.revision=h.revision AND typeof(j.title)='text' AND octet_length(j.title)<=?*octet_length('a') THEN j.title END,
        CASE WHEN j.revision=h.revision AND typeof(j.brief)='text' AND octet_length(j.brief)<=?*octet_length('a') THEN j.brief END,
        CASE WHEN j.revision=h.revision AND j.worker_id IS NULL THEN '' WHEN j.revision=h.revision AND typeof(j.worker_id)='text' AND octet_length(j.worker_id)<=?*octet_length('a') THEN j.worker_id END,
        CASE WHEN j.revision=h.revision AND typeof(j.status)='text' AND octet_length(j.status)<=16*octet_length('a') THEN j.status END,
        CASE WHEN typeof(j.created_at)='text' AND octet_length(j.created_at)<=64*octet_length('a') THEN j.created_at END,
        CASE WHEN j.revision=h.revision AND typeof(j.updated_at)='text' AND octet_length(j.updated_at)<=64*octet_length('a') THEN j.updated_at END`+progressFields+`
        FROM job_history h LEFT JOIN jobs j ON j.project_id=h.project_id AND j.id=h.job_id`+progressJoin+`
        ORDER BY h.project_id,h.job_id,h.revision`, maxJobContext, maxTitle, maxBrief, core.MaxEventPayloadBytes)
	if err != nil {
		return err
	}
	defer rows.Close()
	var lastProject, lastJob string
	var seenProgress bool
	for rows.Next() {
		var project string
		var id, actor, at, state, title, brief, worker, status, created, updated sql.NullString
		var currentRow bool
		var revision, progressRevision sql.NullInt64
		var summary, next, blocker, evidence sql.NullString
		if err := rows.Scan(&project, &id, &revision, &actor, &state, &at, &currentRow, &title, &brief, &worker, &status, &created, &updated,
			&progressRevision, &summary, &next, &blocker, &evidence); err != nil {
			return err
		}
		if !id.Valid || !revision.Valid || !actor.Valid || !at.Valid || !state.Valid || !fitsRetainedHistoryState(len(state.String), len(project)) {
			return jobHistoryUnavailable()
		}
		item := historyEntry{Revision: revision.Int64, ActorID: actor.String, State: []byte(state.String), CreatedAt: at.String}
		retainedJob, retainedProgress, valid := decodeStoredJobHistory(item, project, id.String)
		// Creation time is immutable across both native and legacy writes.
		if !valid || !created.Valid || retainedJob.CreatedAt != created.String {
			return jobHistoryUnavailable()
		}
		if project != lastProject || id.String != lastJob {
			lastProject, lastJob, seenProgress = project, id.String, false
		}
		// Older snapshots can lack progress. Once a retained revision has
		// recorded it, every later native revision must carry it, even empty.
		if retainedProgress != nil {
			seenProgress = true
		} else if seenProgress {
			return jobHistoryUnavailable()
		}
		// A current-revision row records this same job state. Older retained
		// revisions can differ, and a legacy prefix can omit progress.
		if currentRow {
			if !title.Valid || !brief.Valid || !worker.Valid || !status.Valid || !updated.Valid {
				return jobHistoryUnavailable()
			}
			current := job{
				ID: id.String, ProjectID: project, Title: title.String, Brief: brief.String,
				WorkerID: worker.String, Status: status.String, Revision: item.Revision,
				CreatedAt: created.String, UpdatedAt: updated.String,
			}
			if retainedJob != current {
				return jobHistoryUnavailable()
			}
			if retainedProgress != nil {
				// Current progress can be inherited from an older job edit.
				// This row is authoritative for the current snapshot, unlike
				// a nearest surviving archived row after independent pruning.
				if !progressRevision.Valid || progressRevision.Int64 < 1 || progressRevision.Int64 > item.Revision ||
					!summary.Valid || !next.Valid || !blocker.Valid || !evidence.Valid {
					return jobHistoryUnavailable()
				}
				canonical, err := decodeProgress(summary.String, next.String, blocker.String, evidence.String)
				if err != nil || !reflect.DeepEqual(*retainedProgress, canonical) {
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
// the exact revision, actor and write timestamp. Match by revision before
// comparing attribution so a mismatch cannot look like pruning. Check only
// retained overlaps because either archive may be pruned independently.
func validateRetainedProgressOverlap(ctx context.Context, q historySnapshotReader) error {
	// Scan the progress archive once and probe job history by its composite
	// primary key; this also works on backups before the progress retention index.
	rows, err := q.QueryContext(ctx, `SELECT
		`+retainedHistoryState+`,
		CASE WHEN typeof(p.summary)='text' AND octet_length(p.summary)<=8192*octet_length('a') THEN p.summary END,
		CASE WHEN typeof(p.next)='text' AND octet_length(p.next)<=8192*octet_length('a') THEN p.next END,
		CASE WHEN typeof(p.blocker)='text' AND octet_length(p.blocker)<=4096*octet_length('a') THEN p.blocker END,
		CASE WHEN typeof(p.evidence_json)='text' AND octet_length(p.evidence_json)<=65536*octet_length('a') THEN p.evidence_json END,
		h.actor_id=p.actor_id AND h.created_at=p.created_at
		FROM job_progress_history p
		CROSS JOIN job_history h ON h.project_id=p.project_id AND h.job_id=p.job_id AND h.revision=p.job_revision
		WHERE p.job_revision>1`, maxJobContext)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var state, summary, next, blocker, evidence sql.NullString
		var attributionMatches bool
		if err := rows.Scan(&state, &summary, &next, &blocker, &evidence, &attributionMatches); err != nil {
			return err
		}
		var snapshot struct {
			Progress *progress `json:"progress"`
		}
		// The first pass already checked the decoded snapshot and its project
		// allowance. This joined pass only reconciles the overlapping progress.
		if !state.Valid || json.Unmarshal([]byte(state.String), &snapshot) != nil {
			return jobHistoryUnavailable()
		}
		if snapshot.Progress == nil {
			continue // legacy snapshot, not an exact copy of migrated progress
		}
		if !attributionMatches || !summary.Valid || !next.Valid || !blocker.Valid || !evidence.Valid {
			return jobHistoryUnavailable()
		}
		archived, err := decodeProgress(summary.String, next.String, blocker.String, evidence.String)
		if err != nil || !reflect.DeepEqual(*snapshot.Progress, archived) {
			return jobHistoryUnavailable()
		}
	}
	return rows.Err()
}
