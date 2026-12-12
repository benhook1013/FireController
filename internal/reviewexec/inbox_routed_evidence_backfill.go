package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

const routedEvidenceAttentionBackfillKey = "inbox_attention:routed_evidence_v3"
const routedEvidenceAttentionBatch = 32

// Revisit existing source notices without reopening their original delivery or
// moving any finding. The marker commits together with each projection batch.
func backfillRoutedEvidenceAttention(ctx context.Context, store *core.Store) error {
	var marker string
	err := store.DB().QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", routedEvidenceAttentionBackfillKey).Scan(&marker)
	if err == nil && marker == "done" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for marker != "done" {
		if err := store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			err := tx.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key=?", routedEvidenceAttentionBackfillKey).Scan(&marker)
			var cursor int64
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return err
			case marker == "done":
				return nil
			default:
				cursor, err = strconv.ParseInt(marker, 10, 64)
				if err != nil || cursor < 0 {
					return core.Fail("storage_unavailable", "Stored routed evidence migration progress is invalid.", 500)
				}
			}

			rows, err := tx.QueryContext(ctx, `SELECT m.sequence,a.project_id,a.evidence_id
 FROM inbox_messages m JOIN inbox_attention a ON a.project_id=m.project_id AND a.message_id=m.id
 WHERE m.sequence>? AND a.kind='evidence' AND a.inactive=0 AND EXISTS (
  SELECT 1 FROM review_finding_routes r
  WHERE r.project_id=a.project_id AND r.source_evidence_id=a.evidence_id AND r.state='active')
 ORDER BY m.sequence LIMIT ?`, cursor, routedEvidenceAttentionBatch)
			if err != nil {
				return err
			}
			subjects := make(map[legacyEvidenceSubject]struct{})
			var count int
			for rows.Next() {
				var subject legacyEvidenceSubject
				if err := rows.Scan(&cursor, &subject.project, &subject.evidence); err != nil {
					rows.Close()
					return err
				}
				subjects[subject] = struct{}{}
				count++
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for subject := range subjects {
				if err := inbox.RefreshEvidenceAttention(ctx, tx, subject.project, subject.evidence); err != nil {
					return err
				}
			}
			marker = "done"
			if count == routedEvidenceAttentionBatch {
				marker = strconv.FormatInt(cursor, 10)
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, routedEvidenceAttentionBackfillKey, marker)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}
