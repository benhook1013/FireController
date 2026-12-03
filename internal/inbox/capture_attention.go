package inbox

import (
	"context"
	"database/sql"
)

// SupersedeDuplicateCaptureStop removes a generic released-request notice
// from pending if the exact recipient already received the more specific
// capture notice. It leaves that notice, both receipts, and history intact.
func SupersedeDuplicateCaptureStop(ctx context.Context, tx *sql.Tx, project, stopID, recipient, operation string) error {
	id, _ := controllerMessageIdentifiers(project, recipient, "review-stopped:"+operation)
	if id != stopID {
		return nil
	}
	captureID, _ := controllerMessageIdentifiers(project, recipient, "review-capture-attention:"+operation+":hosted_finished_inventory_unproven")
	_, err := tx.ExecContext(ctx, `UPDATE inbox_attention AS stop SET inactive=1
 WHERE stop.project_id=?1 AND stop.message_id=?2 AND stop.operation_id=?3 AND stop.kind='stop' AND stop.lane='hosted' AND stop.inactive=0
 AND EXISTS (
  SELECT 1 FROM inbox_attention capture
  JOIN inbox_messages m ON m.project_id=capture.project_id AND m.id=capture.message_id
  WHERE capture.project_id=?1 AND capture.message_id=?4 AND capture.operation_id=?3
   AND capture.pull_number=stop.pull_number AND capture.kind='capture' AND capture.lane='hosted'
   AND m.recipient_worker_id=?5 AND m.origin_kind='controller'
 )`, project, stopID, operation, captureID, recipient)
	return err
}
