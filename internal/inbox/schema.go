package inbox

import (
	"context"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const (
	outboxUnreadWhere            = "origin_kind='worker' AND outbox_state<2"
	outboxUnacknowledgedWhere    = "origin_kind='worker' AND outbox_state<3"
	outboxUnreadIndexSQL         = "CREATE INDEX inbox_sender_unread_page ON inbox_messages(project_id,sender_worker_id,sequence) WHERE " + outboxUnreadWhere
	outboxUnacknowledgedIndexSQL = "CREATE INDEX inbox_sender_unacknowledged_page ON inbox_messages(project_id,sender_worker_id,sequence) WHERE " + outboxUnacknowledgedWhere
	outboxRefreshNew             = "UPDATE inbox_messages SET outbox_state=CASE WHEN NEW.acknowledged=1 THEN 3 WHEN NEW.seen=1 THEN 2 ELSE 1 END WHERE project_id=NEW.project_id AND id=NEW.message_id AND recipient_worker_id=NEW.worker_id;"
	outboxClearOld               = "UPDATE inbox_messages SET outbox_state=0 WHERE project_id=OLD.project_id AND id=OLD.message_id AND recipient_worker_id=OLD.worker_id"
	outboxInsertTriggerSQL       = "CREATE TRIGGER inbox_outbox_receipt_insert AFTER INSERT ON inbox_recipient_state BEGIN " + outboxRefreshNew + " END"
	outboxUpdateTriggerSQL       = "CREATE TRIGGER inbox_outbox_receipt_update AFTER UPDATE OF project_id,message_id,worker_id,seen,acknowledged ON inbox_recipient_state BEGIN " + outboxClearOld + " AND (OLD.project_id<>NEW.project_id OR OLD.message_id<>NEW.message_id OR OLD.worker_id<>NEW.worker_id); " + outboxRefreshNew + " END"
	outboxDeleteTriggerSQL       = "CREATE TRIGGER inbox_outbox_receipt_delete AFTER DELETE ON inbox_recipient_state BEGIN " + outboxClearOld + "; END"
	outboxExpectedFromReceipt    = "COALESCE((SELECT CASE WHEN s.acknowledged=1 THEN 3 WHEN s.seen=1 THEN 2 ELSE 1 END FROM inbox_recipient_state s WHERE s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=m.recipient_worker_id),0)"
)

func EnsureSchema(ctx context.Context, store *core.Store) error {
	err := store.EnsureSchema(ctx, "inbox")
	if err != nil {
		return err
	}
	if err = store.EnsureSchema(ctx, "inbox_attention"); err != nil {
		return err
	}
	return store.EnsureSchema(ctx, RolesDomain)
}
