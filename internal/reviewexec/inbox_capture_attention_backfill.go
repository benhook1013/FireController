package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

const captureAttentionBackfillKey = "inbox_attention:capture_duplicate_v2"
const captureAttentionBackfillBatch = 128

// BackfillCaptureAttention supersedes redundant generic stops in the completed
// v1 projection. Each bounded batch commits its index cursor with its updates.
func BackfillCaptureAttention(ctx context.Context, store *core.Store) error {
	var value string
	err := store.DB().QueryRowContext(ctx, `SELECT value FROM metadata WHERE key=?`, captureAttentionBackfillKey).Scan(&value)
	if err == nil && value == "done" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	done := false
	for !done {
		err = store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var project, message string
			err := tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key=?`, captureAttentionBackfillKey).Scan(&value)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return err
			case value == "done":
				done = true
				return nil
			default:
				var valid bool
				project, message, valid = strings.Cut(value, "/")
				if !valid || !identifier.MatchString(project) || !hostedObservationID(message, "msg_") {
					return core.Fail("storage_unavailable", "Stored inbox capture migration progress is invalid.", 500)
				}
			}

			notices, err := readCaptureDuplicateBatch(ctx, tx, project, message)
			if err != nil {
				return err
			}
			for _, notice := range notices {
				if notice.operation != "" {
					if err = inbox.SupersedeDuplicateCaptureStop(ctx, tx, notice.project, notice.message, notice.recipient, notice.operation); err != nil {
						return err
					}
				}
			}
			if len(notices) < captureAttentionBackfillBatch {
				done = true
				value = "done"
			} else {
				last := notices[len(notices)-1]
				value = last.project + "/" + last.message
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, captureAttentionBackfillKey, value)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

type captureDuplicateCandidate struct{ project, message, recipient, operation string }

func readCaptureDuplicateBatch(ctx context.Context, tx *sql.Tx, project, message string) ([]captureDuplicateCandidate, error) {
	rows, err := tx.QueryContext(ctx, `WITH batch AS MATERIALIZED (
 SELECT project_id,message_id,operation_id,pull_number,kind,lane,inactive
 FROM inbox_attention WHERE (project_id,message_id)>(?,?) ORDER BY project_id,message_id LIMIT ?
 )
 SELECT n.project_id,n.message_id,m.recipient_worker_id,CASE WHEN t.attempt_id IS NOT NULL THEN o.id ELSE '' END
 FROM batch n JOIN inbox_messages m ON m.project_id=n.project_id AND m.id=n.message_id
 LEFT JOIN review_operations o ON o.project_id=n.project_id AND o.id=n.operation_id AND o.pull_number=n.pull_number
  AND o.channel='hosted' AND o.state='failed' AND o.reason=?
  AND n.kind='stop' AND n.lane='hosted' AND n.inactive=0 AND m.origin_kind='controller'
 LEFT JOIN review_execution_attempts a ON a.project_id=o.project_id AND a.operation_id=o.id AND a.id=o.attempt_id
  AND a.state=o.state AND a.external_id<>''
 LEFT JOIN review_execution_transitions t ON t.attempt_id=a.id AND t.revision=a.revision
  AND t.state=o.state AND t.reason=o.reason AND t.external_id=a.external_id
 ORDER BY n.project_id,n.message_id`, project, message, captureAttentionBackfillBatch, HostedFinishedIncompleteReason)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []captureDuplicateCandidate
	for rows.Next() {
		var notice captureDuplicateCandidate
		if err = rows.Scan(&notice.project, &notice.message, &notice.recipient, &notice.operation); err != nil {
			return nil, err
		}
		out = append(out, notice)
	}
	return out, rows.Err()
}
