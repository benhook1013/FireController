package reviewexec

import (
	"context"
	"database/sql"
	"time"

	"github.com/benhook1013/FireController/internal/core"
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

// releasableHostedCaptures selects superseded polling captures of completed
// reviews. Never selected: the capture the recorded evidence (and its findings)
// came from, the attempt's latest observation, a capture a Hosted continuation
// points at, any capture of an attempt that is not completed, and anything
// within the grace window after the evidence was recorded. Failed, held,
// cancelled and uncertain attempts keep every capture for later recovery.
const releasableHostedCaptures = `SELECT o.attempt_id,o.capture_sha256 FROM review_hosted_observations o
JOIN review_execution_attempts a ON a.id=o.attempt_id AND a.state='completed'
JOIN review_execution_evidence e ON e.attempt_id=o.attempt_id
WHERE o.position<(SELECT max(position) FROM review_hosted_observations l WHERE l.attempt_id=o.attempt_id)
AND json_extract(e.body_json,'$.capture.hosted') IS NOT NULL
AND o.capture_sha256<>json_extract(e.body_json,'$.capture.capture_sha256')
AND json_extract(e.body_json,'$.recorded_at')<?
AND NOT EXISTS(SELECT 1 FROM review_hosted_continuations c WHERE c.root_attempt=o.attempt_id AND c.capture_sha256=o.capture_sha256)
AND NOT EXISTS(SELECT 1 FROM review_hosted_capture_releases r WHERE r.attempt_id=o.attempt_id AND r.capture_sha256=o.capture_sha256)
ORDER BY o.attempt_id,o.position LIMIT ?`

// ReleaseHostedCaptures durably records up to limit newly releasable captures
// and returns them. Callers remove the files only after this commits; a crash
// in between leaves a released file that a later sweep removes.
func ReleaseHostedCaptures(ctx context.Context, store *core.Store, now time.Time, limit int) ([]ReleasedHostedCapture, error) {
	var released []ReleasedHostedCapture
	if store == nil || limit <= 0 {
		return nil, core.Fail("validation_failed", "Use a positive release batch.", 400)
	}
	cutoff := now.Add(-HostedCaptureReleaseGrace).UTC().Format(time.RFC3339Nano)
	stamp := now.UTC().Format(time.RFC3339Nano)
	err := store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		released = released[:0]
		rows, err := tx.QueryContext(ctx, releasableHostedCaptures, cutoff, limit)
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
