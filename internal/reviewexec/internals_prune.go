package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// pullClosedBefore is true when PR pull of project is currently closed or
// merged and that version was recorded before the cutoff parameter.
func pullClosedBefore(project, pull, cutoff string) string {
	return `EXISTS(SELECT 1 FROM review_current_pulls cp
 JOIN review_pull_memberships cm ON cm.project_id=cp.project_id AND cm.number=cp.number AND cm.start_revision=cp.start_revision
 JOIN review_pull_versions cv ON cv.project_id=cm.project_id AND cv.number=cm.number AND cv.version_revision=cm.version_revision
 JOIN review_snapshots cs ON cs.project_id=cv.project_id AND cs.revision=cv.version_revision
 WHERE cp.project_id=` + project + ` AND cp.number=` + pull + ` AND cv.state IN ('closed','merged') AND julianday(cs.recorded_at)<julianday(` + cutoff + `))`
}

// InternalsPruneReport counts deleted (or, in a dry run, eligible) rows per table.
type InternalsPruneReport map[string]int64

const internalsPruneBatch = 200

// pruneKeyed runs batches of a keyed family: list selects up to limit keys
// (id, project) after a cursor; each key's rows are removed by the deletes,
// whose statements take the key's project and id. One transaction per batch.
func pruneKeyed(ctx context.Context, store *core.Store, dryRun bool, report InternalsPruneReport, list string, listArgs func(after string) []any, deletes []struct{ table, where string }) error {
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := InternalsPruneReport{}
		var last string
		var seen int
		run := func(ctx context.Context, tx *sql.Tx) error {
			clear(batch)
			last, seen = "", 0
			rows, err := tx.QueryContext(ctx, list, listArgs(after)...)
			if err != nil {
				return err
			}
			byProject := map[string][]any{}
			for rows.Next() {
				var id, project string
				if err = rows.Scan(&id, &project); err != nil {
					rows.Close()
					return err
				}
				byProject[project] = append(byProject[project], id)
				last = id
				seen++
			}
			if err = errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			for project, ids := range byProject {
				marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
				args := append([]any{project}, ids...)
				for _, d := range deletes {
					where := strings.ReplaceAll(d.where, "@IDS", marks)
					var n int64
					if dryRun {
						if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.table+` WHERE `+where, args...).Scan(&n); err != nil {
							return err
						}
					} else {
						res, err := tx.ExecContext(ctx, `DELETE FROM `+d.table+` WHERE `+where, args...)
						if err != nil {
							return err
						}
						if n, err = res.RowsAffected(); err != nil {
							return err
						}
					}
					batch[d.table] += n
				}
			}
			return nil
		}
		var err error
		if dryRun {
			err = readTx(ctx, store, run)
		} else {
			err = store.BackgroundWrite(ctx, run)
		}
		if err != nil {
			return err
		}
		for table, n := range batch {
			report[table] += n
		}
		if seen < internalsPruneBatch {
			return nil
		}
		after = last
	}
}

// PruneCheckpointRevisions deletes the intermediate revisions of published
// checkpoint publications on PRs closed before the cutoff, with their
// reviews.checkpoint_publication events. The reader needs only revision one
// and the current revision, which stay, as does the publication itself.
func PruneCheckpointRevisions(ctx context.Context, store *core.Store, cutoff time.Time, dryRun bool, report InternalsPruneReport) error {
	at := cutoff.UTC().Format(time.RFC3339Nano)
	list := `SELECT p.id,p.project_id FROM review_checkpoint_publications p
JOIN review_execution_evidence e ON e.id=p.evidence_id
JOIN review_execution_attempts a ON a.id=e.attempt_id
JOIN review_operations o ON o.id=a.operation_id
WHERE p.id>?1 AND p.state='published' AND p.revision>2
AND EXISTS(SELECT 1 FROM review_checkpoint_revisions r WHERE r.publication_id=p.id AND r.revision>1 AND r.revision<p.revision)
AND julianday(p.created_at)<julianday(?2) AND ` + pullClosedBefore("o.project_id", "o.pull_number", "?2") + `
ORDER BY p.id LIMIT ?3`
	return pruneKeyed(ctx, store, dryRun, report, list, func(after string) []any { return []any{after, at, internalsPruneBatch} }, []struct{ table, where string }{
		{"events", `project_id=? AND event_type='reviews.checkpoint_publication' AND resource_id IN (@IDS) AND revision>1 AND revision<(SELECT p.revision FROM review_checkpoint_publications p WHERE p.id=events.resource_id)`},
		{"review_checkpoint_revisions", `publication_id IN (SELECT id FROM review_checkpoint_publications WHERE project_id=? AND id IN (@IDS)) AND revision>1 AND revision<(SELECT p.revision FROM review_checkpoint_publications p WHERE p.id=review_checkpoint_revisions.publication_id)`},
	})
}

// PruneSourceRefreshes deletes finished source refreshes of PRs closed before
// the cutoff, with their review.source_refresh_* events, except each PR's
// latest completed refresh, which source CI and readiness reads use.
func PruneSourceRefreshes(ctx context.Context, store *core.Store, cutoff time.Time, dryRun bool, report InternalsPruneReport) error {
	at := cutoff.UTC().Format(time.RFC3339Nano)
	list := `SELECT q.id,q.project_id FROM review_source_refreshes q
WHERE q.id>?1 AND q.state IN ('completed','held') AND julianday(q.updated_at)<julianday(?2)
AND q.id<>COALESCE((SELECT l.id FROM review_source_refreshes l WHERE l.project_id=q.project_id AND l.pull_number=q.pull_number AND l.state='completed' ORDER BY l.created_at DESC,l.id DESC LIMIT 1),'')
AND ` + pullClosedBefore("q.project_id", "q.pull_number", "?2") + `
ORDER BY q.id LIMIT ?3`
	return pruneKeyed(ctx, store, dryRun, report, list, func(after string) []any { return []any{after, at, internalsPruneBatch} }, []struct{ table, where string }{
		{"events", `project_id=? AND event_type IN ('review.source_refresh_requested','review.source_refresh_updated') AND resource_id IN (@IDS)`},
		{"review_source_refreshes", `project_id=? AND id IN (@IDS)`},
	})
}
