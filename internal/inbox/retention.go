package inbox

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// prunableConversations selects conversations whose every message is older
// than the cutoff and acknowledged by its recipient, and that no coordination
// import names.
const prunableConversations = `SELECT c.id,c.project_id FROM inbox_conversations c
WHERE (c.project_id,c.id)>(?1,?2)
AND NOT EXISTS(SELECT 1 FROM inbox_messages m WHERE m.project_id=c.project_id AND m.conversation_id=c.id AND (julianday(m.created_at)>=julianday(?3)
 OR NOT EXISTS(SELECT 1 FROM inbox_recipient_state r WHERE r.project_id=m.project_id AND r.message_id=m.id AND r.worker_id=m.recipient_worker_id AND r.acknowledged=1)))
@IMPORTS
ORDER BY c.project_id,c.id LIMIT ?4`

const conversationPruneBatch = 50

// PruneAcknowledgedConversations deletes whole conversations whose every
// message is acknowledged and older than the cutoff: the messages, their
// recipient state, attention rows and message.* events, and the conversation.
// Whole conversations go so replies never lose their parent, and every
// remaining message.* event still has its message. One transaction per batch.
func PruneAcknowledgedConversations(ctx context.Context, store *core.Store, cutoff time.Time, dryRun bool) (map[string]int64, error) {
	report := map[string]int64{}
	if store == nil {
		return report, core.Fail("validation_failed", "Use a store.", 400)
	}
	// Attention and coordination imports are later, optional schemas.
	var installed, attention, imports bool
	if err := store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='inbox_conversations'),EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='inbox_attention'),EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='coordination_import_messages')`).Scan(&installed, &attention, &imports); err != nil || !installed {
		return report, err
	}
	list := strings.Replace(prunableConversations, "@IMPORTS", "", 1)
	if imports {
		list = strings.Replace(prunableConversations, "@IMPORTS", "AND NOT EXISTS(SELECT 1 FROM coordination_import_messages i WHERE i.project_id=c.project_id AND i.conversation_id=c.id)", 1)
	}
	at := cutoff.UTC().Format(time.RFC3339Nano)
	afterProject, afterID := "", ""
	for {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		batch := map[string]int64{}
		var lastProject, lastID string
		var seen int
		run := func(ctx context.Context, tx *sql.Tx) error {
			clear(batch)
			lastProject, lastID, seen = "", "", 0
			rows, err := tx.QueryContext(ctx, list, afterProject, afterID, at, conversationPruneBatch)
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
				lastProject, lastID = project, id
				seen++
			}
			if err = errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			for project, ids := range byProject {
				marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
				messages := `SELECT id FROM inbox_messages WHERE project_id=?1 AND conversation_id IN (` + marks + `)`
				// Numbered parameters: ?1 is the project, the rest the conversation IDs.
				messages = numberAfterFirst(messages)
				args := append([]any{project}, ids...)
				for _, step := range []struct{ table, where string }{
					{"events", `project_id=?1 AND event_type IN ('message.sent','message.seen','message.acknowledged') AND resource_id IN (` + messages + `)`},
					{"inbox_attention", `project_id=?1 AND message_id IN (` + messages + `)`},
					{"inbox_recipient_state", `project_id=?1 AND message_id IN (` + messages + `)`},
					{"inbox_messages", numberAfterFirst(`project_id=?1 AND conversation_id IN (` + marks + `)`)},
					{"inbox_conversations", numberAfterFirst(`project_id=?1 AND id IN (` + marks + `)`)},
				} {
					if step.table == "inbox_attention" && !attention {
						continue
					}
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
					batch[step.table] += n
				}
			}
			return nil
		}
		var err error
		if dryRun {
			err = func() error {
				tx, err := store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
				if err != nil {
					return err
				}
				defer tx.Rollback()
				return run(ctx, tx)
			}()
		} else {
			err = store.BackgroundWrite(ctx, run)
		}
		if err != nil {
			return report, err
		}
		for table, n := range batch {
			report[table] += n
		}
		if seen < conversationPruneBatch {
			return report, nil
		}
		afterProject, afterID = lastProject, lastID
	}
}

// numberAfterFirst numbers the bare ? placeholders of a clause from ?2 on.
func numberAfterFirst(clause string) string {
	var b strings.Builder
	next := 2
	for i := 0; i < len(clause); i++ {
		if clause[i] == '?' && (i+1 == len(clause) || clause[i+1] < '0' || clause[i+1] > '9') {
			b.WriteString("?" + strconv.Itoa(next))
			next++
			continue
		}
		b.WriteByte(clause[i])
	}
	return b.String()
}
