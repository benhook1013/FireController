package inbox_test

import (
	"database/sql"
	"testing"

	"github.com/benhook1013/FireController/internal/inbox"
)

func TestPreparedReplySnapshotRequiresParentParticipantPair(t *testing.T) {
	f := setup(t)
	ctx, db := t.Context(), f.store.DB()
	const rootID, replyID, conversation = "prepared-root", "prepared-reply", "prepared-thread"
	root := preparedMessage(f)
	reply := root
	reply.SourceKey = "reply-source"
	reply.ReplyToSourceKey = root.SourceKey
	reply.SenderWorkerID, reply.RecipientWorkerID = root.RecipientWorkerID, root.SenderWorkerID
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		if err := inbox.InsertPreparedMessage(ctx, tx, f.a, rootID, conversation, "", root); err != nil {
			return err
		}
		return inbox.InsertPreparedMessage(ctx, tx, f.a, replyID, conversation, rootID, reply)
	}); err != nil {
		t.Fatal(err)
	}
	validate := func() error { return inbox.ValidateSnapshot(ctx, db, inbox.WorkerCreationSchemaVersion) }
	if err := validate(); err != nil {
		t.Fatal("reverse-direction prepared reply should survive validation:", err)
	}
	const third = "third-worker"
	if _, err := db.ExecContext(ctx, `INSERT INTO workers(project_id,id,name) VALUES(?,?,'Third worker')`, f.a, third); err != nil {
		t.Fatal(err)
	}
	// Keep the recipient state aligned with its message. A receipt mismatch
	// must not be the reason malformed prepared ancestry is rejected.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE inbox_messages SET recipient_worker_id=? WHERE project_id=? AND id=?`, third, f.a, replyID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE inbox_recipient_state SET worker_id=? WHERE project_id=? AND message_id=?`, third, f.a, replyID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := validate(); err == nil {
		t.Fatal("snapshot accepted a prepared reply with a different participant pair")
	}
}

func TestPreparedReplySnapshotAcrossNativeReplyAndRoot(t *testing.T) {
	f := setup(t)
	ctx, db := t.Context(), f.store.DB()
	root := f.send(f.a, f.clientA, f.sender, f.recipient, "Native root", "", "deep-native-root")
	reply := f.send(f.a, f.clientA, f.recipient, f.sender, "Native reply", root.ID, "deep-native-reply")
	if reply.ConversationID != root.ConversationID {
		t.Fatal("native reply did not join the original conversation")
	}
	const leafID = "deep-prepared-leaf"
	leaf := preparedMessage(f)
	leaf.SourceKey, leaf.ReplyToSourceKey = "deep-prepared-source", "deep-native-reply-source"
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(ctx, tx, f.a, leafID, root.ConversationID, reply.ID, leaf)
	}); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidatePreparedMessageSnapshot(ctx, db, f.a, leafID, root.ConversationID, reply.ID, leaf); err != nil {
		t.Fatal("prepared reply did not retain its native parent:", err)
	}
	if err := inbox.ValidateSnapshot(ctx, db, inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("valid prepared reply, native reply, and native root were rejected:", err)
	}
}
