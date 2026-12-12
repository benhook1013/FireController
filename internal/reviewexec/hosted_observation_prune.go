package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// HostedObservationPruneDomain records, per attempt, the leading observation
// positions that retention deleted. Readers start each attempt's journal after
// pruned_through; the remaining positions stay contiguous up to the latest.
const HostedObservationPruneDomain = "review_hosted_observation_prunes"

// HostedObservationPruneSchemaSQL is the exact retained schema, shared with
// backup validation.
func HostedObservationPruneSchemaSQL() []string {
	return []string{`CREATE TABLE review_hosted_observation_prunes (attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),pruned_through INTEGER NOT NULL CHECK(pruned_through BETWEEN 1 AND 199),pruned_at TEXT NOT NULL)`}
}

func hostedObservationPruneSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, HostedObservationPruneDomain, HostedObservationPruneSchemaSQL())
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// hostedObservationsPrunedThrough returns the last deleted position of an
// attempt's observation journal, or zero when nothing was pruned.
func hostedObservationsPrunedThrough(ctx context.Context, q rowQuerier, attemptID string) (int64, error) {
	var through int64
	err := q.QueryRowContext(ctx, `SELECT pruned_through FROM review_hosted_observation_prunes WHERE attempt_id=?`, attemptID).Scan(&through)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if through < 1 || through >= hostedObservationLimit {
		return 0, hostedObservationUnavailable()
	}
	return through, nil
}

// HostedObservationPruneValidSQL is true for a marker p of attempt a that
// retention could have written: a finished attempt whose deleted prefix is
// gone and whose journal continues at the next position.
const HostedObservationPruneValidSQL = `(a.state IN ` + hostedTerminalAttemptStates + `
AND NOT EXISTS(SELECT 1 FROM review_hosted_observations h WHERE h.attempt_id=p.attempt_id AND h.position<=p.pruned_through)
AND EXISTS(SELECT 1 FROM review_hosted_observations h WHERE h.attempt_id=p.attempt_id AND h.position=p.pruned_through+1)
AND julianday(p.pruned_at) IS NOT NULL)`

// prunableHostedAttempts selects finished attempts past the cutoff whose PR is
// closed or merged since before the cutoff, with an observation below the
// latest, and no Hosted continuation still waiting to start its child.
const prunableHostedAttempts = `SELECT a.id,a.project_id FROM review_execution_attempts a
JOIN review_operations o ON o.id=a.operation_id
WHERE a.id>? AND a.state IN ` + hostedTerminalAttemptStates + `
AND EXISTS(SELECT 1 FROM review_hosted_observations h WHERE h.attempt_id=a.id AND h.position<(SELECT max(position) FROM review_hosted_observations l WHERE l.attempt_id=a.id))
AND (SELECT max(julianday(t.created_at)) FROM review_execution_transitions t WHERE t.attempt_id=a.id)<julianday(?)
AND EXISTS(SELECT 1 FROM review_current_pulls p
 JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision
 JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=v.version_revision
 WHERE p.project_id=o.project_id AND p.number=o.pull_number AND v.state IN ('closed','merged') AND julianday(s.recorded_at)<julianday(?))
AND NOT EXISTS(SELECT 1 FROM review_hosted_continuations c WHERE c.root_attempt=a.id AND c.child_operation IS NULL)
ORDER BY a.id LIMIT ?`

// hostedObservationKeep is the first position an attempt must keep: its
// latest observation, the capture its evidence came from, or a capture a
// Hosted continuation points at, whichever is earliest.
const hostedObservationKeep = `SELECT min(position) FROM (
SELECT max(position) AS position FROM review_hosted_observations WHERE attempt_id=?1
UNION ALL SELECT h.position FROM review_execution_evidence e JOIN review_hosted_observations h ON h.attempt_id=e.attempt_id AND h.capture_sha256=json_extract(e.body_json,'$.capture.capture_sha256') WHERE e.attempt_id=?1
UNION ALL SELECT h.position FROM review_hosted_continuations c JOIN review_hosted_observations h ON h.attempt_id=c.root_attempt AND h.capture_sha256=c.capture_sha256 WHERE c.root_attempt=?1)`

// HostedObservationPruneReport counts deleted (or, in a dry run, eligible) rows.
type HostedObservationPruneReport struct {
	Attempts, Observations, Releases, Events int64
}

const hostedObservationPruneBatch = 50

// PruneHostedObservations deletes the leading observations of finished Hosted
// attempts on PRs closed before cutoff, with their capture release rows and
// review.capture_observed events, and records how far each journal was pruned.
// Only observations whose capture file is already released are deleted, so no
// capture file loses its row. The latest observation, the evidence capture and
// continuation captures stay, as do attempts, operations, evidence, findings
// and adjudication. Each batch is one transaction.
func PruneHostedObservations(ctx context.Context, store *core.Store, cutoff time.Time, dryRun bool) (HostedObservationPruneReport, error) {
	var total HostedObservationPruneReport
	if store == nil {
		return total, core.Fail("validation_failed", "Use a store.", 400)
	}
	// A store without the review execution schema has nothing to prune.
	var installed bool
	if err := store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_hosted_observation_prunes')`).Scan(&installed); err != nil || !installed {
		return total, err
	}
	at := cutoff.UTC().Format(time.RFC3339Nano)
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		var batch HostedObservationPruneReport
		var last string
		var seen int
		run := func(ctx context.Context, tx *sql.Tx) error {
			batch, last, seen = HostedObservationPruneReport{}, "", 0
			rows, err := tx.QueryContext(ctx, prunableHostedAttempts, after, at, at, hostedObservationPruneBatch)
			if err != nil {
				return err
			}
			type candidate struct{ id, project string }
			var candidates []candidate
			for rows.Next() {
				var c candidate
				if err = rows.Scan(&c.id, &c.project); err != nil {
					rows.Close()
					return err
				}
				candidates = append(candidates, c)
			}
			if err = errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			seen = len(candidates)
			var observationIDs []any
			projects := map[string]bool{}
			for _, c := range candidates {
				last = c.id
				var keep sql.NullInt64
				if err = tx.QueryRowContext(ctx, hostedObservationKeep, c.id).Scan(&keep); err != nil {
					return err
				}
				through, err := hostedObservationsPrunedThrough(ctx, tx, c.id)
				if err != nil {
					return err
				}
				if !keep.Valid || keep.Int64-1 <= through {
					continue
				}
				// Every deleted position must already have its capture file released.
				var unreleased bool
				if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_hosted_observations h WHERE h.attempt_id=? AND h.position<? AND NOT EXISTS(SELECT 1 FROM review_hosted_capture_releases r WHERE r.attempt_id=h.attempt_id AND r.capture_sha256=h.capture_sha256))`, c.id, keep.Int64).Scan(&unreleased); err != nil {
					return err
				}
				if unreleased {
					continue
				}
				ids, err := tx.QueryContext(ctx, `SELECT id FROM review_hosted_observations WHERE attempt_id=? AND position<? ORDER BY position`, c.id, keep.Int64)
				if err != nil {
					return err
				}
				var n int64
				for ids.Next() {
					var id string
					if err = ids.Scan(&id); err != nil {
						ids.Close()
						return err
					}
					observationIDs = append(observationIDs, id)
					n++
				}
				if err = errors.Join(ids.Err(), ids.Close()); err != nil {
					return err
				}
				batch.Attempts++
				batch.Observations += n
				batch.Releases += n
				projects[c.project] = true
				if dryRun {
					continue
				}
				if _, err = tx.ExecContext(ctx, `DELETE FROM review_hosted_capture_releases WHERE attempt_id=? AND capture_sha256 IN (SELECT capture_sha256 FROM review_hosted_observations WHERE attempt_id=? AND position<?)`, c.id, c.id, keep.Int64); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `DELETE FROM review_hosted_observations WHERE attempt_id=? AND position<?`, c.id, keep.Int64); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `INSERT INTO review_hosted_observation_prunes(attempt_id,pruned_through,pruned_at) VALUES(?,?,?) ON CONFLICT(attempt_id) DO UPDATE SET pruned_through=excluded.pruned_through,pruned_at=excluded.pruned_at`, c.id, keep.Int64-1, stamp()); err != nil {
					return err
				}
			}
			if len(observationIDs) == 0 {
				return nil
			}
			// One indexed-by-project scan per batch removes the observations' events.
			marks := strings.TrimSuffix(strings.Repeat("?,", len(observationIDs)), ",")
			for project := range projects {
				args := append([]any{project}, observationIDs...)
				if dryRun {
					var n int64
					if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE project_id=? AND event_type='review.capture_observed' AND resource_id IN (`+marks+`)`, args...).Scan(&n); err != nil {
						return err
					}
					batch.Events += n
					continue
				}
				res, err := tx.ExecContext(ctx, `DELETE FROM events WHERE project_id=? AND event_type='review.capture_observed' AND resource_id IN (`+marks+`)`, args...)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				batch.Events += n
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
		total.Attempts += batch.Attempts
		total.Observations += batch.Observations
		total.Releases += batch.Releases
		total.Events += batch.Events
		if seen < hostedObservationPruneBatch {
			return total, nil
		}
		after = last
	}
}

// PruneReviewInternals runs every raw review internals family in order and
// returns rows per table, for the maintenance pass.
func PruneReviewInternals(ctx context.Context, store *core.Store, cutoff time.Time, dryRun bool) (map[string]int64, error) {
	n, err := PruneHostedObservations(ctx, store, cutoff, dryRun)
	counts := map[string]int64{"review_hosted_observations": n.Observations, "review_hosted_capture_releases": n.Releases, "events": n.Events}
	if err != nil {
		return counts, err
	}
	s, err := PruneHeldSelections(ctx, store, cutoff, dryRun)
	counts["review_selections"], counts["review_automatic_selections"] = s.Selections, s.Automatic
	counts["events"] += s.Events
	if err != nil {
		return counts, err
	}
	report := InternalsPruneReport{}
	err = PruneCheckpointRevisions(ctx, store, cutoff, dryRun, report)
	if err == nil {
		err = PruneSourceRefreshes(ctx, store, cutoff, dryRun, report)
	}
	for table, n := range report {
		counts[table] += n
	}
	return counts, err
}

func readTx(ctx context.Context, store *core.Store, run func(context.Context, *sql.Tx) error) error {
	tx, err := store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return run(ctx, tx)
}
