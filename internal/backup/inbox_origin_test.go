package backup

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

func TestControllerInboxBackupRetainsOriginsPreferencesAndInactiveRestore(t *testing.T) {
	f := newRestoreFixture(t)
	var id, older string
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		scope := core.Scope{ProjectID: f.project, PrincipalID: "service-lifecycle-sync"}
		subject := inbox.Attention{PullNumber: 2, Kind: inbox.AttentionTerminal}
		var err error
		older, err = inbox.PublishControllerAttention(ctx, tx, scope, "backup-notice-older", f.worker, "PR #2 closed", subject)
		if err != nil {
			return err
		}
		id, err = inbox.PublishControllerAttention(ctx, tx, scope, "backup-notice", f.worker, "PR #2 merged", subject)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.DB().Exec(`INSERT INTO review_pr_followers(project_id,pull_number,worker_id,mode,revision,updated_at) VALUES(?,2,?,'muted',3,'2026-11-02T00:00:00Z')`, f.project, f.worker); err != nil {
		t.Fatal(err)
	}
	bundle := restoreBundle(t, f)
	if _, err = Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	if _, err = Restore(t.Context(), bundle.Path, dest); err != nil {
		t.Fatal(err)
	}
	got := generationRead(t, dest, `SELECT origin_kind,sender_worker_id,body FROM inbox_messages WHERE id='`+id+`'`)
	if len(got) != 1 || got[0][0] != "controller" || got[0][1] != nil || got[0][2] != "PR #2 merged" {
		t.Fatal("restore changed Controller origin", got)
	}
	projection := generationRead(t, dest, `SELECT a.message_id,a.kind,a.inactive,s.seen,s.acknowledged
 FROM inbox_attention a JOIN inbox_messages m ON m.project_id=a.project_id AND m.id=a.message_id
 JOIN inbox_recipient_state s ON s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=m.recipient_worker_id
 ORDER BY m.sequence`)
	want := [][]any{
		{older, inbox.AttentionTerminal, int64(1), int64(0), int64(0)},
		{id, inbox.AttentionTerminal, int64(0), int64(0), int64(0)},
	}
	if !reflect.DeepEqual(projection, want) {
		t.Fatal("restore changed pending attention or explicit worker receipts", projection)
	}
	if got := generationRead(t, dest, `SELECT mode,revision FROM review_pr_followers`); len(got) != 1 || got[0][0] != "muted" || got[0][1] != int64(3) {
		t.Fatal("notification preference not retained", got)
	}
	for name, query := range map[string]string{
		"worker_impersonation":      `PRAGMA ignore_check_constraints=ON;UPDATE inbox_messages SET sender_worker_id=recipient_worker_id WHERE id='` + id + `'`,
		"unknown_origin":            `PRAGMA ignore_check_constraints=ON;UPDATE inbox_messages SET origin_kind='other' WHERE id='` + id + `'`,
		"missing_receipt":           `DELETE FROM inbox_recipient_state WHERE message_id='` + id + `'`,
		"missing_actor":             `UPDATE events SET actor_id='' WHERE event_type='message.sent' AND resource_id='` + id + `'`,
		"invalid_preference":        `PRAGMA ignore_check_constraints=ON;UPDATE review_pr_followers SET mode='other'`,
		"attention_index_missing":   `DROP INDEX inbox_attention_subject`,
		"observation_index_missing": `DROP INDEX inbox_attention_observed_snapshot`,
		"attention_marker_missing":  `DELETE FROM metadata WHERE key='schema:inbox_attention'`,
		"attention_worker_message": `INSERT INTO inbox_attention(project_id,message_id,pull_number,lane,kind,operation_id,evidence_id,inactive)
 SELECT project_id,id,2,'','pull_terminal','','',1 FROM inbox_messages WHERE origin_kind='worker' LIMIT 1`,
		"worker_reply_to_controller": fmt.Sprintf(`INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at) SELECT project_id,'msg_forbidden_reply',conversation_id,recipient_worker_id,recipient_worker_id,id,'reply','2026-11-02T00:00:00Z' FROM inbox_messages WHERE id='%s';INSERT INTO inbox_recipient_state SELECT project_id,id,recipient_worker_id,0,0,1 FROM inbox_messages WHERE id='msg_forbidden_reply'`, id),
	} {
		t.Run(name, func(t *testing.T) {
			path := restoreModifiedBundle(t, bundle, query)
			_, err := Inspect(t.Context(), path)
			backupCode(t, err, "backup_invalid")
		})
	}
}

const removeInboxAttentionObservationIndex = `DROP INDEX inbox_attention_observed_snapshot;`

const removeInboxAttentionProjection = removeInboxAttentionObservationIndex + `DROP TABLE inbox_attention; DELETE FROM metadata WHERE key='schema:inbox_attention';`

func TestInboxBackupPreservesReceiptProjectionAndOptionalAbsence(t *testing.T) {
	f := newRestoreFixture(t)
	message := f.request(t, "POST", "/api/v1/projects/"+f.project+"/messages", map[string]any{"recipient_worker_id": f.worker, "body": "Message retained for acknowledgement"})
	f.request(t, "POST", "/api/v1/projects/"+f.project+"/messages/"+message["id"].(string)+"/ack", map[string]any{})
	const query = `SELECT m.sequence,m.body,m.outbox_state FROM inbox_messages m ORDER BY m.sequence`
	expected := restoreRows(t, f.store.DB(), query)
	if len(expected) != 2 || expected[0][2] != int64(1) || expected[1][2] != int64(3) {
		t.Fatalf("fixture did not preserve distinct genuine receipt states: %v", expected)
	}
	bundle := restoreBundle(t, f)
	newDst := filepath.Join(t.TempDir(), "inactive-v6")
	if _, err := Restore(t.Context(), bundle.Path, newDst); err != nil {
		t.Fatal("restore populated Inbox v6", err)
	}
	if got := generationRead(t, newDst, query); !reflect.DeepEqual(got, expected) {
		t.Fatal("inactive Inbox v6 changed the retained projection", got)
	}
	t.Run("restore without the optional attention projection", func(t *testing.T) {
		predecessor := restoreModifiedBundle(t, bundle, removeInboxAttentionProjection)
		dst := filepath.Join(t.TempDir(), "inactive-before-attention")
		if _, err := Restore(t.Context(), predecessor, dst); err != nil {
			t.Fatal("restore current inbox without attention projection", err)
		}
		if objects := generationRead(t, dst, `SELECT name FROM sqlite_schema WHERE name='inbox_attention'`); len(objects) != 0 {
			t.Fatal("inactive restore installed attention projection", objects)
		}
	})
	t.Run("refuse missing or changed v6 worker inbox index", func(t *testing.T) {
		for _, ddl := range []string{"", `CREATE INDEX inbox_recipient_worker_page ON inbox_messages(project_id,recipient_worker_id,sequence)`} {
			modified := restoreModifiedBundle(t, bundle, `DROP INDEX inbox_recipient_worker_page;`+ddl)
			_, err := Inspect(t.Context(), modified)
			backupCode(t, err, "backup_invalid")
		}
	})

	t.Run("refuse missing v5 root index", func(t *testing.T) {
		modified := restoreModifiedBundle(t, bundle, `DROP INDEX inbox_conversation_roots`)
		_, err := Inspect(t.Context(), modified)
		backupCode(t, err, "backup_invalid")
	})
	t.Run("refuse projection receipt mismatch", func(t *testing.T) {
		modified := restoreModifiedBundle(t, bundle, `UPDATE inbox_messages SET outbox_state=3 WHERE outbox_state=1`)
		_, err := Inspect(t.Context(), modified)
		backupCode(t, err, "backup_invalid")
	})
	t.Run("refuse incomplete projection inventory", func(t *testing.T) {
		modified := restoreModifiedBundle(t, bundle, `DROP TRIGGER inbox_outbox_receipt_update`)
		_, err := Inspect(t.Context(), modified)
		backupCode(t, err, "backup_invalid")
	})
}
