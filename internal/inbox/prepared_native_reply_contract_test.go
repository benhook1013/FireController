package inbox_test

import (
	"database/sql"
	"testing"

	"github.com/benhook1013/FireController/internal/inbox"
)

func TestPreparedReplySnapshotAcrossNativeParent(t *testing.T) {
	f := setup(t)
	ctx, db := t.Context(), f.store.DB()
	const rootID, leafID, conversation = "prepared-mixed-root", "prepared-mixed-leaf", "prepared-mixed-thread"
	root := preparedMessage(f)
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(ctx, tx, f.a, rootID, conversation, "", root)
	}); err != nil {
		t.Fatal(err)
	}
	var witness, revision int64
	if err := db.QueryRowContext(ctx, `SELECT w.sent_sequence,s.revision FROM inbox_messages m
JOIN inbox_worker_creation w ON w.message_sequence=m.sequence
JOIN inbox_recipient_state s ON s.project_id=m.project_id AND s.message_id=m.id
WHERE m.project_id=? AND m.id=?`, f.a, rootID).Scan(&witness, &revision); err != nil || witness != 0 || revision != 1 {
		t.Fatalf("unread imported root lacked its exact historical witness: %d/%d %v", witness, revision, err)
	}
	incoming := f.inbox(f.a, f.clientA, f.recipient, "")
	if len(incoming.Items) != 1 || incoming.Items[0].ID != rootID || incoming.Items[0].Seen {
		t.Fatalf("unread imported root was not delivered: %+v", incoming.Items)
	}

	reply := f.send(f.a, f.clientA, f.recipient, f.sender, "Native reply in a mixed thread", rootID, "send-mixed-native-reply")
	if reply.ConversationID != conversation {
		t.Fatal("native reply did not join the imported thread", reply)
	}
	leaf := root
	leaf.SourceKey, leaf.ReplyToSourceKey = "leaf-source", "native-parent-source"
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(ctx, tx, f.a, leafID, conversation, reply.ID, leaf)
	}); err != nil {
		t.Fatal(err)
	}
	if ack := f.transition(f.a, f.clientA, f.recipient, rootID, "ack", "ack-mixed-root"); ack.Outcome != "acknowledged" {
		t.Fatal("native acknowledgment of retained imported root did not settle", ack)
	}
	var seen, acknowledged int
	if err := db.QueryRowContext(ctx, `SELECT seen,acknowledged,revision FROM inbox_recipient_state
WHERE project_id=? AND message_id=? AND worker_id=?`, f.a, rootID, f.recipient).Scan(&seen, &acknowledged, &revision); err != nil ||
		seen != 1 || acknowledged != 1 || revision != 2 {
		t.Fatalf("imported root receipt after direct ACK: seen=%d acknowledged=%d revision=%d err=%v", seen, acknowledged, revision, err)
	}
	if err := inbox.ValidatePreparedMessageSnapshot(ctx, db, f.a, leafID, conversation, reply.ID, leaf); err != nil {
		t.Fatal("per-message historical validator rejected a native parent", err)
	}
	if err := inbox.ValidateSnapshot(ctx, db, inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("valid prepared reply ancestry through a native parent was rejected", err)
	}
}
