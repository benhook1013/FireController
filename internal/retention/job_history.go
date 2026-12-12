package retention

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/jobs"
)

const retainedJobHistoryRevisions = 20

type jobHistoryPolicy struct {
	table, owner, revision, timestamp string
}

var jobHistoryPolicies = []jobHistoryPolicy{
	{"job_history", "job_id", "revision", "created_at"},
	{"job_progress_history", "job_id", "job_revision", "created_at"},
	{"job_summary_history", "job_id", "revision", "created_at"},
	{"note_revisions", "note_id", "revision", "recorded_at"},
}

func pruneJobHistory(ctx context.Context, p *pass, cutoff time.Time) error {
	// Older/partial schemas can have no public-site domain. Once present, its
	// live selection is read by every deletion batch on the same connection.
	var publications bool
	if err := p.store.DB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_publications')").Scan(&publications); err != nil {
		return err
	}
	var failures []error
	for _, spec := range jobHistoryPolicies {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		if spec.table == "job_progress_history" {
			if err := pruneProgressHistory(ctx, p, cutoff); err != nil {
				failures = append(failures, fmt.Errorf("prune %s: %w", spec.table, err))
			}
			continue
		}
		where := spec.where()
		var proofArgs []any
		if spec.table == "job_history" {
			boundary, err := core.ReadAssignmentEventBoundary(ctx, p.store.DB())
			if err != nil {
				failures = append(failures, fmt.Errorf("prune %s: %w", spec.table, err))
				continue
			}
			// The installed cutover cannot move. Before it is installed,
			// treating all events as legacy is conservative.
			legacyThrough := int64(math.MaxInt64)
			if boundary.Installed {
				legacyThrough = boundary.LegacyThrough
			}
			if legacyThrough > 0 {
				where += legacyAssignmentHistoryGuard
				proofArgs = append(proofArgs, legacyThrough)
			}
		}
		if publications && spec.table == "job_summary_history" {
			where += publicationSummaryGuard
		}
		if err := pruneArchiveHistory(ctx, p, spec.table, where, cutoff, proofArgs...); err != nil {
			failures = append(failures, fmt.Errorf("prune %s: %w", spec.table, err))
		}
	}
	return errors.Join(failures...)
}

// Page by physical row ID before evaluating age, revision and live-publication
// policy. A sparse or entirely protected page still advances, and foreground
// appends cannot move the end of this pass.
func pruneArchiveHistory(ctx context.Context, p *pass, table, where string, cutoff time.Time, proofArgs ...any) error {
	quoted := ident(table)
	var end sql.NullInt64
	if err := p.store.DB().QueryRowContext(ctx, "SELECT max(rowid) FROM "+quoted).Scan(&end); err != nil {
		return err
	}
	page := "WITH page AS MATERIALIZED (SELECT rowid AS id FROM " + quoted +
		" WHERE rowid BETWEEN ? AND ? ORDER BY rowid LIMIT ?) SELECT page.id, CASE WHEN " + where +
		" THEN 1 ELSE 0 END FROM page CROSS JOIN " + quoted + " ON " + quoted + ".rowid=page.id ORDER BY page.id"
	if !end.Valid {
		p.deleted[table] += 0
		return nil
	}
	for start := int64(math.MinInt64); ; {
		var last sql.NullInt64
		var count int64
		scan := func(ctx context.Context, q progressRetentionReader) ([]int64, error) {
			args := append([]any{start, end.Int64, BatchRows, cutoff.Unix(), cutoff.Nanosecond()}, proofArgs...)
			rows, err := q.QueryContext(ctx, page, args...)
			if err != nil {
				return nil, err
			}
			var keys []int64
			for rows.Next() {
				var id int64
				var eligible bool
				if err = rows.Scan(&id, &eligible); err != nil {
					break
				}
				last = sql.NullInt64{Int64: id, Valid: true}
				if eligible {
					keys = append(keys, id)
				}
			}
			return keys, errors.Join(err, rows.Err(), rows.Close())
		}

		var err error
		if p.dryRun {
			var keys []int64
			keys, err = scan(ctx, p.store.DB())
			count = int64(len(keys))
		} else {
			err = p.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				keys, err := scan(ctx, tx)
				if err != nil || len(keys) == 0 {
					return err
				}
				encoded, err := json.Marshal(keys)
				if err != nil {
					return err
				}
				result, err := tx.ExecContext(ctx, "DELETE FROM "+quoted+" WHERE rowid IN (SELECT value FROM json_each(?))", string(encoded))
				if err != nil {
					return err
				}
				count, err = result.RowsAffected()
				return err
			})
		}
		if err != nil {
			return err
		}
		p.deleted[table] += count
		if !last.Valid || last.Int64 == end.Int64 {
			return nil
		}
		start = last.Int64 + 1
		if err = wait(ctx, p.yield); err != nil {
			return err
		}
	}
}

func historyTimeTuple(at string) string {
	// Compare seconds and nanoseconds separately: RFC3339Nano optional fractions
	// are not lexicographically ordered, and SQLite's date functions round
	// them. Strip the fractional component before converting the whole seconds.
	zoneLength := "CASE WHEN substr(" + at + ",-1)='Z' THEN 1 ELSE 6 END"
	seconds := "unixepoch(substr(" + at + ",1,19)||substr(" + at + ",-(" + zoneLength + ")))"
	fraction := "CASE WHEN substr(" + at + ",20,1)='.' THEN substr(" + at + ",21,length(" + at + ")-20-(" + zoneLength + ")) ELSE '' END"
	nanos := "CAST(substr((" + fraction + ")||'000000000',1,9) AS INTEGER)"
	return "(" + seconds + "," + nanos + ")"
}

func (s jobHistoryPolicy) where() string {
	// The other archives contain a single row per owning revision.
	return fmt.Sprintf(
		"%s<(?,?) AND %s.%s>1 AND EXISTS(SELECT 1 FROM %s recent WHERE recent.project_id=%s.project_id AND recent.%s=%s.%s AND recent.%s>%s.%s ORDER BY recent.%s DESC LIMIT 1 OFFSET %d)",
		historyTimeTuple(s.table+"."+s.timestamp), s.table, s.revision, s.table, s.table, s.owner, s.table, s.owner, s.revision, s.table, s.revision, s.revision, retainedJobHistoryRevisions-1,
	)
}

// Legacy assignment notices need the current and preceding archived job
// revision to prove ownership on backup inspection. Post-cutover notices
// have an independent witness and do not pin history.
const legacyAssignmentHistoryGuard = ` AND NOT EXISTS (
	SELECT 1 FROM events e
	WHERE e.project_id=job_history.project_id AND e.resource_id=job_history.job_id
	AND e.event_type IN ('job.assigned','job.unassigned') AND e.sequence<=?
	AND (e.revision=job_history.revision OR (e.revision>1 AND e.revision-1=job_history.revision))
)`

// An enabled publication pins an exact explicitly approved summary. Preserve it
// regardless of age or position, but do not suppress retention for other
// projects, jobs, revisions, or a withdrawn publication.
const publicationSummaryGuard = ` AND NOT EXISTS(
	SELECT 1 FROM project_publications p, json_each(p.manifest_json, '$.job_refs') ref
	WHERE p.project_id=job_summary_history.project_id AND p.enabled=1
	AND json_extract(ref.value,'$.job_id')=job_summary_history.job_id
	AND json_extract(ref.value,'$.summary_revision')=job_summary_history.revision
)`

// The page is chosen before eligibility. Each candidate uses a latest
// sequence seek, a latest timestamp seek in its owning revision, and at
// most twenty strict predecessor seeks. A revision's peer count does not
// change how much of the index we visit. The rowid cursor advances even
// when the batch consists entirely of protected records.
var progressRetentionPage = fmt.Sprintf(`WITH page AS MATERIALIZED (
	SELECT sequence,project_id,job_id,job_revision FROM job_progress_history
	WHERE sequence>? AND sequence<=? ORDER BY sequence LIMIT ?
)
SELECT row.sequence, CASE WHEN row.job_revision>1
	AND row.job_revision <> (SELECT job_revision FROM job_progress_history INDEXED BY job_progress_history_project_job_sequence
		WHERE project_id=row.project_id AND job_id=row.job_id ORDER BY sequence DESC LIMIT 1)
	AND (SELECT (%s,%s)<(?,?) FROM job_progress_history INDEXED BY job_progress_history_retention
		WHERE project_id=row.project_id AND job_id=row.job_id AND job_revision=row.job_revision
		ORDER BY %s DESC,%s DESC LIMIT 1)
	AND row.job_revision < (
		WITH RECURSIVE latest(n,k) AS (
			VALUES(0,NULL)
			UNION ALL
			SELECT n+1, CASE WHEN n=0 THEN (
				SELECT max(job_revision) FROM job_progress_history INDEXED BY job_progress_history_retention
				WHERE project_id=row.project_id AND job_id=row.job_id
			) ELSE (
				SELECT max(job_revision) FROM job_progress_history INDEXED BY job_progress_history_retention
				WHERE project_id=row.project_id AND job_id=row.job_id AND job_revision<latest.k
			) END
			FROM latest WHERE n<%d AND (n=0 OR k IS NOT NULL)
		)
		SELECT k FROM latest WHERE n=%d
	) THEN 1 ELSE 0 END
FROM page row ORDER BY row.sequence`, jobs.ProgressRetentionSeconds, jobs.ProgressTimestampNanos,
	jobs.ProgressRetentionSeconds, jobs.ProgressTimestampNanos, retainedJobHistoryRevisions, retainedJobHistoryRevisions)

type progressRetentionReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readProgressRetentionPage(ctx context.Context, q progressRetentionReader, cursor, end int64, cutoff time.Time) (int64, []int64, error) {
	rows, err := q.QueryContext(ctx, progressRetentionPage, cursor, end, BatchRows, cutoff.Unix(), cutoff.Nanosecond())
	if err != nil {
		return cursor, nil, err
	}
	var eligible []int64
	for rows.Next() {
		var remove bool
		if err = rows.Scan(&cursor, &remove); err != nil {
			break
		}
		if remove {
			eligible = append(eligible, cursor)
		}
	}
	return cursor, eligible, errors.Join(err, rows.Err(), rows.Close())
}

func pruneProgressHistory(ctx context.Context, p *pass, cutoff time.Time) error {
	var end int64
	// A pass should terminate even if foreground workers are appending.
	if err := p.store.DB().QueryRowContext(ctx, "SELECT COALESCE(max(sequence),0) FROM job_progress_history").Scan(&end); err != nil {
		return err
	}
	var cursor int64
	for cursor < end {
		var next int64
		var deleted int64
		var err error
		if p.dryRun {
			var eligible []int64
			next, eligible, err = readProgressRetentionPage(ctx, p.store.DB(), cursor, end, cutoff)
			deleted = int64(len(eligible))
		} else {
			err = p.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				var eligible []int64
				var readErr error
				next, eligible, readErr = readProgressRetentionPage(ctx, tx, cursor, end, cutoff)
				if readErr != nil {
					return readErr
				}
				if len(eligible) == 0 {
					return nil
				}
				keys, err := json.Marshal(eligible)
				if err != nil {
					return err
				}
				result, err := tx.ExecContext(ctx, "DELETE FROM job_progress_history WHERE sequence IN (SELECT value FROM json_each(?))", string(keys))
				if err != nil {
					return err
				}
				deleted, err = result.RowsAffected()
				return err
			})
		}
		if err != nil {
			return err
		}
		p.deleted["job_progress_history"] += deleted
		if next == cursor {
			break
		}
		cursor = next
		if cursor < end {
			if err = wait(ctx, p.yield); err != nil {
				return err
			}
		}
	}
	return nil
}
