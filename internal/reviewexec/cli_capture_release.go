package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// CLICaptureReleaseDomain records CLI capture files (review-captures/<attempt>.json)
// deliberately removed by retention. The evidence row and its findings stay.
const CLICaptureReleaseDomain = "review_cli_capture_releases"

// CLICaptureReleaseSchemaSQL is the exact retained schema, shared with backup validation.
func CLICaptureReleaseSchemaSQL() []string {
	return []string{`CREATE TABLE review_cli_capture_releases (attempt_id TEXT PRIMARY KEY REFERENCES review_execution_attempts(id),released_at TEXT NOT NULL)`}
}

func cliCaptureReleaseSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, CLICaptureReleaseDomain, CLICaptureReleaseSchemaSQL())
}

// agedFinishedAttempts selects, from a JSON array of attempt IDs, the ones in a
// finished state whose last transition is older than the cutoff. These are the
// same attempts whose Hosted captures HostedCaptureRetention releases.
const agedFinishedAttempts = `SELECT a.id FROM review_execution_attempts a
WHERE a.id IN (SELECT value FROM json_each(?)) AND a.state IN ` + hostedTerminalAttemptStates + `
AND (SELECT max(julianday(t.created_at)) FROM review_execution_transitions t WHERE t.attempt_id=a.id)<julianday(?)
ORDER BY a.id`

// CLICaptureReleaseValidSQL is true for a CLI release row r of attempt a that
// retention allows: a finished attempt released at least the retention period
// after its last transition.
const CLICaptureReleaseValidSQL = `(a.state IN ` + hostedTerminalAttemptStates + ` AND julianday(r.released_at)-(SELECT max(julianday(t.created_at)) FROM review_execution_transitions t WHERE t.attempt_id=r.attempt_id)>=30)`

// AgedFinishedAttempts returns which of ids are finished attempts past the
// capture retention period. Unknown IDs are not returned.
func AgedFinishedAttempts(ctx context.Context, db *sql.DB, ids []string, now time.Time) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, agedFinishedAttempts, string(list), now.Add(-HostedCaptureRetention).UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ReleaseCLICaptures durably records a release for each of ids that is still an
// aged finished attempt, and returns those. Callers remove the files only after
// this commits; a crash in between leaves a released file a later sweep removes.
func ReleaseCLICaptures(ctx context.Context, store *core.Store, ids []string, now time.Time) ([]string, error) {
	if store == nil {
		return nil, core.Fail("validation_failed", "Use a store.", 400)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	cutoff := now.Add(-HostedCaptureRetention).UTC().Format(time.RFC3339Nano)
	stamp := now.UTC().Format(time.RFC3339Nano)
	var released []string
	err = store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		released = released[:0]
		rows, err := tx.QueryContext(ctx, agedFinishedAttempts, string(list), cutoff)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			released = append(released, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range released {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO review_cli_capture_releases(attempt_id,released_at) VALUES(?,?)`, id, stamp); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return released, nil
}
