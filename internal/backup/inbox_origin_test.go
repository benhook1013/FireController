package backup

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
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

func TestControllerInboxBackupStillReadsWorkerOnlyVersionOne(t *testing.T) {
	f := newRestoreFixture(t)
	bundle := restoreBundle(t, f)
	old := inbox.SchemaSQL(1)
	ddl := strings.Replace(old[1], "CREATE TABLE IF NOT EXISTS inbox_messages", "CREATE TABLE inbox_messages_old", 1)
	query := removeInboxV4Projection + `PRAGMA defer_foreign_keys=ON;` + ddl + `;INSERT INTO inbox_messages_old(sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at) SELECT sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at FROM inbox_messages;DROP TABLE inbox_messages;ALTER TABLE inbox_messages_old RENAME TO inbox_messages;` + old[3] + `;` + old[4] + `;UPDATE metadata SET value='1' WHERE key='schema:inbox';PRAGMA defer_foreign_keys=OFF`
	path := restoreModifiedBundle(t, bundle, query)
	if _, err := Inspect(t.Context(), path); err != nil {
		t.Fatal("historical inbox1 rejected", err)
	}
	if got := restoreRows(t, f.store.DB(), `SELECT value FROM metadata WHERE key='schema:inbox'`); len(got) != 1 || got[0][0] != "6" {
		t.Fatal("historical read migrated live source", got)
	}
	dest := filepath.Join(t.TempDir(), "old-restored")
	if _, err := Restore(t.Context(), path, dest); err != nil {
		t.Fatal(err)
	}
	if got := generationRead(t, dest, `SELECT value FROM metadata WHERE key='schema:inbox'`); len(got) != 1 || got[0][0] != "1" {
		t.Fatal("historical restore upgraded bundle", got)
	}
}

const removeInboxAttentionObservationIndex = `DROP INDEX inbox_attention_observed_snapshot;`

// attentionV1Layout rebuilds the attention projection with its pre-health table.
var attentionV1Layout = `CREATE TEMP TABLE attention_copy AS SELECT * FROM inbox_attention; DROP TABLE inbox_attention;` + strings.Join(inbox.AttentionSchemaSQL(1), ";") + `; INSERT INTO inbox_attention SELECT * FROM attention_copy; DROP TABLE attention_copy;`

const removeInboxAttentionProjection = removeInboxAttentionObservationIndex + `DROP TABLE inbox_attention; DELETE FROM metadata WHERE key='schema:inbox_attention';`

// Remove the additive v4 and v5 storage in disposable migration fixtures.
const removeInboxV4Projection = removeInboxAttentionProjection + `
DROP INDEX inbox_recipient_worker_page;
DROP INDEX inbox_conversation_roots;
DROP TRIGGER inbox_outbox_receipt_insert;
DROP TRIGGER inbox_outbox_receipt_update;
DROP TRIGGER inbox_outbox_receipt_delete;
DROP INDEX inbox_sender_unread_page;
DROP INDEX inbox_sender_unacknowledged_page;
ALTER TABLE inbox_messages DROP COLUMN outbox_state;
`

func TestInboxV5BackupPreservesProjectionAndPredecessorsWithoutMigration(t *testing.T) {
	f := newRestoreFixture(t)
	message := f.request(t, "POST", "/api/v1/projects/"+f.project+"/messages", map[string]any{"recipient_worker_id": f.worker, "body": "Message retained for acknowledgement"})
	f.request(t, "POST", "/api/v1/projects/"+f.project+"/messages/"+message["id"].(string)+"/ack", map[string]any{})
	const query = `SELECT m.sequence,m.body,m.outbox_state FROM inbox_messages m ORDER BY m.sequence`
	expected := restoreRows(t, f.store.DB(), query)
	if len(expected) != 2 || expected[0][2] != int64(1) || expected[1][2] != int64(3) {
		t.Fatalf("fixture did not preserve distinct genuine receipt states: %v", expected)
	}
	bundle := restoreBundle(t, f)
	legacy := restoreModifiedBundle(t, bundle, removeInboxV4Projection+`UPDATE metadata SET value='3' WHERE key='schema:inbox'`)
	legacyBefore := restoreTree(t, legacy)
	if _, err := Inspect(t.Context(), legacy); err != nil {
		t.Fatal("inspect populated Inbox v3", err)
	}
	oldDst := filepath.Join(t.TempDir(), "inactive-v3")
	if _, err := Restore(t.Context(), legacy, oldDst); err != nil {
		t.Fatal("restore populated Inbox v3", err)
	}
	if version := generationRead(t, oldDst, `SELECT value FROM metadata WHERE key='schema:inbox'`); !reflect.DeepEqual(version, [][]any{{"3"}}) {
		t.Fatal("inspection or inactive restore migrated Inbox v3", version)
	}
	if !reflect.DeepEqual(restoreTree(t, legacy), legacyBefore) {
		t.Fatal("legacy bundle was changed")
	}
	newDst := filepath.Join(t.TempDir(), "inactive-v6")
	if _, err := Restore(t.Context(), bundle.Path, newDst); err != nil {
		t.Fatal("restore populated Inbox v6", err)
	}
	if got := generationRead(t, newDst, query); !reflect.DeepEqual(got, expected) {
		t.Fatal("inactive Inbox v6 changed the retained projection", got)
	}
	t.Run("inspect and restore populated v4 without adding root index", func(t *testing.T) {
		predecessor := restoreModifiedBundle(t, bundle, removeInboxAttentionProjection+`DROP INDEX inbox_recipient_worker_page;
DROP INDEX inbox_conversation_roots; UPDATE metadata SET value='4' WHERE key='schema:inbox'`)
		before := restoreTree(t, predecessor)
		if _, err := Inspect(t.Context(), predecessor); err != nil {
			t.Fatal("inspect populated Inbox v4", err)
		}
		dst := filepath.Join(t.TempDir(), "inactive-v4")
		if _, err := Restore(t.Context(), predecessor, dst); err != nil {
			t.Fatal("restore populated Inbox v4", err)
		}
		if version := generationRead(t, dst, `SELECT value FROM metadata WHERE key='schema:inbox'`); !reflect.DeepEqual(version, [][]any{{"4"}}) {
			t.Fatal("inactive restore migrated Inbox v4", version)
		}
		if roots := generationRead(t, dst, `SELECT name FROM sqlite_schema WHERE name='inbox_conversation_roots'`); len(roots) != 0 {
			t.Fatal("inactive restore added v5 root index", roots)
		}
		if !reflect.DeepEqual(restoreTree(t, predecessor), before) {
			t.Fatal("legacy v4 bundle was changed")
		}
	})
	t.Run("restore inbox v5 before attention projection", func(t *testing.T) {
		predecessor := restoreModifiedBundle(t, bundle, removeInboxAttentionProjection)
		dst := filepath.Join(t.TempDir(), "inactive-before-attention")
		if _, err := Restore(t.Context(), predecessor, dst); err != nil {
			t.Fatal("restore inbox v5 without attention projection", err)
		}
		if objects := generationRead(t, dst, `SELECT name FROM sqlite_schema WHERE name='inbox_attention'`); len(objects) != 0 {
			t.Fatal("inactive restore installed attention projection", objects)
		}
	})
	t.Run("restore attention v1 without observation index", func(t *testing.T) {
		predecessor := restoreModifiedBundle(t, bundle, removeInboxAttentionObservationIndex+attentionV1Layout+`UPDATE metadata SET value='1' WHERE key='schema:inbox_attention';`)
		dst := filepath.Join(t.TempDir(), "inactive-attention-v1")
		if _, err := Restore(t.Context(), predecessor, dst); err != nil {
			t.Fatal("restore attention v1", err)
		}
		if objects := generationRead(t, dst, `SELECT name FROM sqlite_schema WHERE name='inbox_attention_observed_snapshot'`); len(objects) != 0 {
			t.Fatal("inactive restore installed a new observation index", objects)
		}
	})
	t.Run("preserve populated predecessor v5 without adding worker inbox index", func(t *testing.T) {
		prior := restoreModifiedBundle(t, bundle, `DROP INDEX inbox_recipient_worker_page; UPDATE metadata SET value='5' WHERE key='schema:inbox'`)
		before := restoreTree(t, prior)
		dst := filepath.Join(t.TempDir(), "inactive-v5")
		if _, err := Inspect(t.Context(), prior); err != nil {
			t.Fatal("inspect populated Inbox v5", err)
		}
		if _, err := Restore(t.Context(), prior, dst); err != nil {
			t.Fatal("restore populated Inbox v5", err)
		}
		if version := generationRead(t, dst, `SELECT value FROM metadata WHERE key='schema:inbox'`); !reflect.DeepEqual(version, [][]any{{"5"}}) {
			t.Fatal("inactive restore migrated Inbox v5", version)
		}
		if indexes := generationRead(t, dst, `SELECT name FROM sqlite_schema WHERE name='inbox_recipient_worker_page'`); len(indexes) != 0 {
			t.Fatal("inactive Inbox v5 restore added worker inbox index", indexes)
		}
		if !reflect.DeepEqual(restoreTree(t, prior), before) {
			t.Fatal("legacy Inbox v5 bundle was changed")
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
