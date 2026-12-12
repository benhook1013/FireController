package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// prunableHeldSelections selects held selections that never started an
// operation, last updated before the cutoff. It skips each channel's newest
// selection (automatic dedupe, source retry and supersession read it), any
// selection a Hosted continuation names, every selection of a project with a
// continuation still waiting for its child, and any selection bound to a PR
// that is not closed or merged since before the cutoff.
const prunableHeldSelections = `SELECT s.id,s.project_id FROM review_selections s
LEFT JOIN review_automatic_selections a ON a.selection_id=s.id
WHERE s.id>?1 AND s.operation_id IS NULL AND s.state IN ('held','empty')
AND julianday(s.updated_at)<julianday(?2)
AND s.id NOT IN (SELECT value FROM json_each(?3))
AND NOT EXISTS(SELECT 1 FROM review_hosted_continuations c WHERE c.child_selection=s.id OR (c.project_id=s.project_id AND c.child_operation IS NULL))
AND (a.selection_id IS NULL OR a.pull_number=0 OR EXISTS(SELECT 1 FROM review_current_pulls p
 JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision
 JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
 JOIN review_snapshots n ON n.project_id=v.project_id AND n.revision=v.version_revision
 WHERE p.project_id=a.project_id AND p.number=a.pull_number AND v.state IN ('closed','merged') AND julianday(n.recorded_at)<julianday(?2)))
ORDER BY s.id LIMIT ?4`

// SelectionPruneReport counts deleted (or, in a dry run, eligible) rows.
type SelectionPruneReport struct {
	Selections, Automatic, Events int64
}

const selectionPruneBatch = 200

// PruneHeldSelections deletes held selections that never started an operation
// with their automatic-selection rows and review.selection_* events, one
// transaction per batch. Selections that started an operation stay as its
// anchor, as do each channel's newest selection and continuation children.
func PruneHeldSelections(ctx context.Context, store *core.Store, cutoff time.Time, dryRun bool) (SelectionPruneReport, error) {
	var total SelectionPruneReport
	if store == nil {
		return total, core.Fail("validation_failed", "Use a store.", 400)
	}
	var installed bool
	if err := store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_automatic_selections') AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_hosted_continuations')`).Scan(&installed); err != nil || !installed {
		return total, err
	}
	at := cutoff.UTC().Format(time.RFC3339Nano)
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		var batch SelectionPruneReport
		var last string
		var seen int
		run := func(ctx context.Context, tx *sql.Tx) error {
			batch, last, seen = SelectionPruneReport{}, "", 0
			newest, err := newestChannelSelections(ctx, tx)
			if err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, prunableHeldSelections, after, at, newest, selectionPruneBatch)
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
				for _, step := range []struct {
					table, where string
					count        *int64
				}{
					{"events", `project_id=? AND event_type IN ('review.selection_requested','review.selection_updated') AND resource_id IN (` + marks + `)`, &batch.Events},
					{"review_automatic_selections", `project_id=? AND selection_id IN (` + marks + `)`, &batch.Automatic},
					{"review_selections", `project_id=? AND id IN (` + marks + `)`, &batch.Selections},
				} {
					var n int64
					if dryRun {
						if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM `+step.table+` WHERE `+step.where, args...).Scan(&n); err != nil {
							return err
						}
					} else {
						res, err := tx.ExecContext(ctx, `DELETE FROM `+step.table+` WHERE `+step.where, args...)
						if err != nil {
							return err
						}
						if n, err = res.RowsAffected(); err != nil {
							return err
						}
					}
					*step.count += n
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
			return total, err
		}
		total.Selections += batch.Selections
		total.Automatic += batch.Automatic
		total.Events += batch.Events
		if seen < selectionPruneBatch {
			return total, nil
		}
		after = last
	}
}

// newestChannelSelections returns, as a JSON array, the newest selection of
// every project and channel.
func newestChannelSelections(ctx context.Context, tx *sql.Tx) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT (SELECT n.id FROM review_selections n WHERE n.project_id=k.project_id AND n.channel=k.channel ORDER BY julianday(n.created_at) DESC,`+subMillisecondOrderSQL("n.created_at")+` DESC,n.id DESC LIMIT 1) FROM (SELECT DISTINCT project_id,channel FROM review_selections) k`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(ids)
	return string(raw), err
}
