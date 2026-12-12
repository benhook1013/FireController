package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

const routineStopBackfillKey = "inbox_attention:routine_stop_v2"

func backfillRoutineStopAttention(ctx context.Context, store *core.Store) error {
	var checkpoint string
	err := store.DB().QueryRowContext(ctx, `SELECT value FROM metadata WHERE key=?`, routineStopBackfillKey).Scan(&checkpoint)
	if err == nil && checkpoint == "done" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for {
		var done bool
		err := store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var value string
			var cursor int64
			err := tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key=?`, routineStopBackfillKey).Scan(&value)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return err
			case value == "done":
				done = true
				return nil
			default:
				cursor, err = strconv.ParseInt(value, 10, 64)
				if err != nil || cursor < 0 {
					return core.Fail("storage_unavailable", "Stored inbox stop migration progress is invalid.", 500)
				}
			}
			rows, err := tx.QueryContext(ctx, `SELECT m.sequence,a.project_id,a.message_id,a.operation_id
 FROM inbox_messages m JOIN inbox_attention a ON a.project_id=m.project_id AND a.message_id=m.id
 JOIN review_operations o ON o.project_id=a.project_id AND o.id=a.operation_id
 WHERE m.sequence>? AND a.inactive=0 AND a.kind='stop' AND o.reason IN ('source_changed','standing_baseline_unproven')
 ORDER BY m.sequence LIMIT 48`, cursor)
			if err != nil {
				return err
			}
			type candidate struct {
				sequence                    int64
				project, message, operation string
			}
			var candidates []candidate
			for rows.Next() {
				var item candidate
				if err := rows.Scan(&item.sequence, &item.project, &item.message, &item.operation); err != nil {
					rows.Close()
					return err
				}
				candidates = append(candidates, item)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for _, item := range candidates {
				subject, known, err := readLegacyReviewAttention(ctx, tx, item.project, item.operation, inbox.AttentionStop, "")
				if err != nil {
					return err
				}
				if known && subject.Kind == inbox.AttentionAutomaticStop {
					if _, err = tx.ExecContext(ctx, `UPDATE inbox_attention SET kind=?,inactive=? WHERE project_id=? AND message_id=?`,
						subject.Kind, subject.Inactive, item.project, item.message); err != nil {
						return err
					}
				}
				cursor = item.sequence
			}
			value = strconv.FormatInt(cursor, 10)
			if len(candidates) < 48 {
				if err := inbox.RankLegacyAttention(ctx, tx); err != nil {
					return err
				}
				done = true
				value = "done"
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, routineStopBackfillKey, value)
			return err
		})
		if err != nil || done {
			return err
		}
	}
}
