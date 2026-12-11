package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"

	"github.com/benhook1013/FireController/internal/core"
)

// maxBlockers bounds one job's blocked_by list.
const maxBlockers = 20

// readBlockers returns the job ids that block a job, sorted.
func readBlockers(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID, jobID string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT blocker_job_id FROM job_blockers WHERE project_id=? AND job_id=? ORDER BY blocker_job_id`, projectID, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// openBlockers counts a job's blockers that are not completed.
func openBlockers(ctx context.Context, tx *sql.Tx, projectID, jobID string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM job_blockers b JOIN jobs j ON j.project_id=b.project_id AND j.id=b.blocker_job_id
		WHERE b.project_id=? AND b.job_id=? AND j.status<>'completed'`, projectID, jobID).Scan(&n)
	return n, err
}

// normalizeBlockers validates a requested blocked_by list: bounded, unique,
// existing jobs in the same project, not the job itself and without cycles.
func normalizeBlockers(ctx context.Context, tx *sql.Tx, projectID, jobID string, ids []string) ([]string, error) {
	invalidBlockers := func(message string) error {
		return core.Fail("invalid_blocked_by", message, http.StatusBadRequest)
	}
	if len(ids) > maxBlockers {
		return nil, invalidBlockers("blocked_by accepts at most 20 job ids")
	}
	out := slices.Clone(ids)
	slices.Sort(out)
	if len(slices.Compact(out)) != len(ids) {
		return nil, invalidBlockers("blocked_by contains a duplicate job id")
	}
	for _, id := range out {
		if id == jobID {
			return nil, invalidBlockers("a job cannot block itself")
		}
		if _, err := readJob(ctx, tx, projectID, id); err != nil {
			var failure *core.Error
			if errors.As(err, &failure) && failure.Code == "not_found" {
				return nil, invalidBlockers("blocked_by names a job that does not exist in this project")
			}
			return nil, err
		}
	}
	// Check the complete project-local dependency closure in one SQL call.
	// UNION deduplicates both convergent paths and old cycles.
	if len(out) > 0 {
		seeds, _ := json.Marshal(out)
		var cycle bool
		if err := tx.QueryRowContext(ctx, `WITH RECURSIVE reachable(id) AS (
			SELECT value FROM json_each(?)
			UNION
			SELECT edge.blocker_job_id FROM job_blockers edge JOIN reachable r ON r.id=edge.job_id
			WHERE edge.project_id=?
		) SELECT EXISTS(SELECT 1 FROM reachable WHERE id=?)`, string(seeds), projectID, jobID).Scan(&cycle); err != nil {
			return nil, err
		}
		if cycle {
			return nil, invalidBlockers("blocked_by would create a dependency cycle")
		}
	}
	return out, nil
}

func replaceBlockers(ctx context.Context, tx *sql.Tx, projectID, jobID string, ids []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_blockers WHERE project_id=? AND job_id=?`, projectID, jobID); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_blockers(project_id,job_id,blocker_job_id) VALUES(?,?,?)`, projectID, jobID, id); err != nil {
			return err
		}
	}
	return nil
}

const dependentStatusPageSize = 32

// readyDependentPage selects only blocked jobs whose last open blocker has
// completed. Page in the same write transaction to bound temporary Go state.
func readyDependentPage(ctx context.Context, tx *sql.Tx, projectID, completedID, after string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT b.job_id FROM job_blockers b JOIN jobs j ON j.project_id=b.project_id AND j.id=b.job_id
		WHERE b.project_id=? AND b.blocker_job_id=? AND b.job_id>? AND j.status='blocked'
		AND NOT EXISTS (
			SELECT 1 FROM job_blockers remaining JOIN jobs blocker
				ON blocker.project_id=remaining.project_id AND blocker.id=remaining.blocker_job_id
			WHERE remaining.project_id=b.project_id AND remaining.job_id=b.job_id AND blocker.status<>'completed'
		)
		ORDER BY b.job_id LIMIT ?`, projectID, completedID, after, dependentStatusPageSize)
	return readDependentIDs(rows, err)
}

func activeDependentPage(ctx context.Context, tx *sql.Tx, projectID, blockerID, after string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT b.job_id FROM job_blockers b JOIN jobs j ON j.project_id=b.project_id AND j.id=b.job_id
		WHERE b.project_id=? AND b.blocker_job_id=? AND b.job_id>? AND j.status='active'
		ORDER BY b.job_id LIMIT ?`, projectID, blockerID, after, dependentStatusPageSize)
	return readDependentIDs(rows, err)
}

func readDependentIDs(rows *sql.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dependents := make([]string, 0, dependentStatusPageSize)
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		dependents = append(dependents, id)
	}
	return dependents, rows.Err()
}

// releaseDependents runs when a job completes. Each dependent job that is
// blocked and now has no open blocker returns to active, in the same
// transaction, so agents see it again. No polling or background worker.
func releaseDependents(ctx context.Context, tx *sql.Tx, scope core.Scope, completedID string, projection func(context.Context, *sql.Tx, string, string) error) error {
	return changeDependents(ctx, tx, scope, completedID, "blocked", "active", completedID, readyDependentPage, projection)
}

// Reopening a completed prerequisite makes its active direct dependents
// blocked again. Both active and blocked already block any jobs further down.
func reblockDependents(ctx context.Context, tx *sql.Tx, scope core.Scope, reopenedID string, projection func(context.Context, *sql.Tx, string, string) error) error {
	return changeDependents(ctx, tx, scope, reopenedID, "active", "blocked", "", activeDependentPage, projection)
}

func changeDependents(ctx context.Context, tx *sql.Tx, scope core.Scope, blockerID, from, to, unblockedBy string,
	page func(context.Context, *sql.Tx, string, string, string) ([]string, error),
	projection func(context.Context, *sql.Tx, string, string) error,
) error {
	after := ""
	for {
		dependents, err := page(ctx, tx, scope.ProjectID, blockerID, after)
		if err != nil {
			return err
		}
		for _, id := range dependents {
			item, err := readJob(ctx, tx, scope.ProjectID, id)
			if err != nil {
				return err
			}
			if item.Revision == math.MaxInt64 {
				return revisionConflict(item.Revision)
			}
			item.Status = to
			item.Revision++
			item.UpdatedAt = timestamp()
			res, err := tx.ExecContext(ctx, `UPDATE jobs SET status=?,revision=?,updated_at=? WHERE project_id=? AND id=? AND revision=? AND status=?`,
				item.Status, item.Revision, item.UpdatedAt, scope.ProjectID, id, item.Revision-1, from)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return revisionConflict(item.Revision - 1)
			}
			if err = appendHistory(ctx, tx, scope, item); err != nil {
				return err
			}
			if err = appendJobUpdatedEvent(ctx, tx, scope, item, unblockedBy); err != nil {
				return err
			}
			if projection != nil {
				if err = projection(ctx, tx, scope.ProjectID, id); err != nil {
					return err
				}
			}
			after = id
		}
		if len(dependents) < dependentStatusPageSize {
			return nil
		}
	}
}

// Job updates invalidate project views. An opaque retained owner can fit
// assignment delivery but not a particular job update envelope. Keep the
// exact owner on durable job state and omit only redundant metadata if needed.
func appendJobUpdatedEvent(ctx context.Context, tx *sql.Tx, scope core.Scope, item job, unblockedBy string) error {
	payload := map[string]string{"status": item.Status, "worker_id": item.WorkerID}
	if unblockedBy != "" {
		payload["unblocked_by"] = unblockedBy
	}
	if data, _ := json.Marshal(payload); len(data) > core.MaxEventPayloadBytes {
		delete(payload, "worker_id")
	}
	return core.AppendEvent(ctx, tx, scope, "job.updated", item.ID, item.Revision, payload)
}

// ValidateBlockersSnapshot checks the writer's graph invariants in an immutable
// snapshot. A project-local topological pass visits each edge once.
func ValidateBlockersSnapshot(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT b.project_id,b.job_id,b.blocker_job_id,
		(SELECT j.status FROM jobs j WHERE j.project_id=b.project_id AND j.id=b.job_id),
		(SELECT j.status FROM jobs j WHERE j.project_id=b.project_id AND j.id=b.blocker_job_id)
		FROM job_blockers b ORDER BY b.project_id,b.job_id,b.blocker_job_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	invalid := func() error { return core.Fail("schema_invalid", "The retained job blocker graph is invalid.", 500) }
	var currentProject string
	degree := map[string]int{}
	dependents := map[string][]string{}
	check := func() error {
		var ready []string
		for job, count := range degree {
			if count == 0 {
				ready = append(ready, job)
			}
		}
		for i := 0; i < len(ready); i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			for _, dependent := range dependents[ready[i]] {
				degree[dependent]--
				if degree[dependent] == 0 {
					ready = append(ready, dependent)
				}
			}
		}
		if len(ready) != len(degree) {
			return invalid()
		}
		return nil
	}
	for rows.Next() {
		var project, job, blocker string
		var jobStatus, blockerStatus sql.NullString
		if err := rows.Scan(&project, &job, &blocker, &jobStatus, &blockerStatus); err != nil {
			return err
		}
		if !jobStatus.Valid || !blockerStatus.Valid || job == blocker ||
			jobStatus.String == "active" && blockerStatus.String != "completed" {
			return invalid()
		}
		if project != currentProject {
			if err := check(); err != nil {
				return err
			}
			// Drop the previous project's map storage so checking a small
			// project does not scan capacity retained from a larger one.
			degree = make(map[string]int)
			dependents = make(map[string][]string)
			currentProject = project
		}
		degree[job]++
		if degree[job] > maxBlockers {
			return invalid()
		}
		if _, ok := degree[blocker]; !ok {
			degree[blocker] = 0
		}
		dependents[blocker] = append(dependents[blocker], job)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return check()
}
