package reviewexec

import (
	"context"
	"database/sql"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// HostedCaptureReleaseDomain names the schema that records Hosted capture
// files whose bytes were deliberately removed after their review completed.
const HostedCaptureReleaseDomain = "review_hosted_capture_releases"

// HostedCaptureReleaseGrace keeps every capture of a completed review for a
// short window after its evidence was recorded.
const HostedCaptureReleaseGrace = 72 * time.Hour

// HostedCaptureReleaseSchemaSQL is the exact retained schema, shared with backup
// validation. A release always names an existing observation row; the row and
// its metadata stay, only the capture file is removed.
func HostedCaptureReleaseSchemaSQL() []string {
	return []string{
		`CREATE TABLE review_hosted_capture_releases (attempt_id TEXT NOT NULL,capture_sha256 TEXT NOT NULL,released_at TEXT NOT NULL,PRIMARY KEY(attempt_id,capture_sha256),FOREIGN KEY(attempt_id,capture_sha256) REFERENCES review_hosted_observations(attempt_id,capture_sha256))`,
	}
}

func hostedCaptureReleaseSchema(ctx context.Context, store *core.Store) error {
	return store.EnsureSchema(ctx, HostedCaptureReleaseDomain, HostedCaptureReleaseSchemaSQL())
}

// ReleasedHostedCapture identifies one capture file that is no longer retained.
type ReleasedHostedCapture struct {
	AttemptID     string
	CaptureSHA256 string
}

// HostedCaptureRetention is how long every remaining capture of a finished
// attempt is kept after its last state change. After it, the files of a
// completed, failed, held, cancelled or rate-limited attempt are all released:
// findings, adjudication and observation metadata stay in the database, but
// late recovery from the raw provider bytes is no longer possible.
const HostedCaptureRetention = 30 * 24 * time.Hour

// HostedTerminalAttemptStates lists attempt states with no further transition.
const hostedTerminalAttemptStates = `('completed','failed','held','cancelled','rate_limited')`

// releasableHostedCaptures selects two kinds of capture.
//
// Superseded polling captures of completed reviews, once the evidence is past
// the grace window. Never selected here: the capture the recorded evidence (and
// its findings) came from, the attempt's latest observation, a capture a Hosted
// continuation points at, and any capture of an attempt that is not completed.
//
// Every capture of a finished attempt whose last transition is older than
// HostedCaptureRetention, except while a Hosted continuation from it has not
// yet started its child. Running and uncertain attempts are never selected.
var releasableHostedCaptures = `SELECT attempt_id,capture_sha256 FROM (
SELECT o.attempt_id,o.capture_sha256 FROM review_hosted_observations o
JOIN review_execution_attempts a ON a.id=o.attempt_id AND a.state='completed'
JOIN review_execution_evidence e ON e.attempt_id=o.attempt_id
WHERE o.position<(SELECT max(position) FROM review_hosted_observations l WHERE l.attempt_id=o.attempt_id)
AND json_extract(e.body_json,'$.capture.hosted') IS NOT NULL
AND o.capture_sha256<>json_extract(e.body_json,'$.capture.capture_sha256')
AND json_extract(e.body_json,'$.recorded_at')<?
AND NOT EXISTS(SELECT 1 FROM review_hosted_continuations c WHERE c.root_attempt=o.attempt_id AND c.capture_sha256=o.capture_sha256)
UNION
SELECT o.attempt_id,o.capture_sha256 FROM review_hosted_observations o
JOIN review_execution_attempts a ON a.id=o.attempt_id AND a.state IN ` + hostedTerminalAttemptStates + `
WHERE (SELECT max(julianday(t.created_at)) FROM review_execution_transitions t WHERE t.attempt_id=o.attempt_id)<julianday(?)
AND NOT EXISTS(SELECT 1 FROM review_hosted_continuations c WHERE c.root_attempt=o.attempt_id AND c.child_operation IS NULL)
AND NOT EXISTS(SELECT 1 FROM review_operations u WHERE u.id=o.operation_id AND ` + hostedUnreadUndecidedFor("u") + ` AND NOT ` + hostedPullClosedFor("u") + `)
) x WHERE NOT EXISTS(SELECT 1 FROM review_hosted_capture_releases r WHERE r.attempt_id=x.attempt_id AND r.capture_sha256=x.capture_sha256)
ORDER BY attempt_id,capture_sha256 LIMIT ?`

// HostedCaptureReleaseValidSQL is true for a release row r that one of the two
// rules above allows, judged only from stored rows so backup validation can
// check it without a clock: a completed attempt's superseded non-evidence poll,
// or any capture of a finished attempt released at least HostedCaptureRetention
// after its last transition.
const HostedCaptureReleaseValidSQL = `(a.state IN ` + hostedTerminalAttemptStates + ` AND julianday(r.released_at)-(SELECT max(julianday(t.created_at)) FROM review_execution_transitions t WHERE t.attempt_id=r.attempt_id)>=30)
OR (a.state='completed' AND e.id IS NOT NULL AND o.capture_sha256<>json_extract(e.body_json,'$.capture.capture_sha256')
AND o.position<(SELECT max(position) FROM review_hosted_observations l WHERE l.attempt_id=r.attempt_id))`

// ReleaseHostedCaptures durably records up to limit newly releasable captures
// and returns them. Callers remove the files only after this commits; a crash
// in between leaves a released file that a later sweep removes.
func ReleaseHostedCaptures(ctx context.Context, store *core.Store, now time.Time, limit int) ([]ReleasedHostedCapture, error) {
	var released []ReleasedHostedCapture
	if store == nil || limit <= 0 {
		return nil, core.Fail("validation_failed", "Use a positive release batch.", 400)
	}
	cutoff := now.Add(-HostedCaptureReleaseGrace).UTC().Format(time.RFC3339Nano)
	aged := now.Add(-HostedCaptureRetention).UTC().Format(time.RFC3339Nano)
	stamp := now.UTC().Format(time.RFC3339Nano)
	err := store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		released = released[:0]
		rows, err := tx.QueryContext(ctx, releasableHostedCaptures, cutoff, aged, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var r ReleasedHostedCapture
			if err := rows.Scan(&r.AttemptID, &r.CaptureSHA256); err != nil {
				rows.Close()
				return err
			}
			released = append(released, r)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range released {
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_hosted_capture_releases(attempt_id,capture_sha256,released_at) VALUES(?,?,?)`, r.AttemptID, r.CaptureSHA256, stamp); err != nil {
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

// ReleasedHostedCaptures lists every released capture, for idempotent file
// removal after an interrupted pass.
func ReleasedHostedCaptures(ctx context.Context, db *sql.DB) ([]ReleasedHostedCapture, error) {
	rows, err := db.QueryContext(ctx, `SELECT attempt_id,capture_sha256 FROM review_hosted_capture_releases ORDER BY attempt_id,capture_sha256`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReleasedHostedCapture
	for rows.Next() {
		var r ReleasedHostedCapture
		if err := rows.Scan(&r.AttemptID, &r.CaptureSHA256); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
