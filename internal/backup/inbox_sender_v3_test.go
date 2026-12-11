package backup

import (
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/inbox"
)

func TestInboxSenderV3BackupPreservesPopulatedPredecessorPage(t *testing.T) {
	f := newRestoreFixture(t)
	f.request(t, "POST", "/api/v1/projects/"+f.project+"/messages", map[string]any{"recipient_worker_id": f.worker, "body": "Second retained worker message"})
	// Reconstruct the populated canonical v2 schema by undoing later Inbox schema changes,
	// including the v4 projection and v3 sender index.
	if _, err := f.store.DB().Exec(removeInboxV4Projection + `DROP INDEX inbox_sender_page; UPDATE metadata SET value='2' WHERE key='schema:inbox'`); err != nil {
		t.Fatal(err)
	}
	query := `SELECT sequence,id,body FROM inbox_messages WHERE project_id='` + f.project + `' AND sender_worker_id='` + f.worker + `' AND sequence<100 ORDER BY sequence DESC LIMIT 20`
	before := restoreRows(t, f.store.DB(), query)
	if len(before) != 2 {
		t.Fatalf("populated predecessor sender page has %d rows", len(before))
	}
	older := restoreBundle(t, f)
	olderDestination := filepath.Join(t.TempDir(), "inactive-v2")
	if _, err := Restore(t.Context(), older.Path, olderDestination); err != nil {
		t.Fatal(err)
	}
	if version := generationRead(t, olderDestination, `SELECT value FROM metadata WHERE key='schema:inbox'`); !reflect.DeepEqual(version, [][]any{{"2"}}) {
		t.Fatal("inactive restore upgraded the Inbox v2 schema", version)
	}
	if err := inbox.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	newer := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), newer.Path); err != nil {
		t.Fatal(err)
	}
	immutable := restoreTree(t, newer.Path)
	newerDestination := filepath.Join(t.TempDir(), "inactive-current")
	if _, err := Restore(t.Context(), newer.Path, newerDestination); err != nil {
		t.Fatal(err)
	}
	if version := generationRead(t, newerDestination, `SELECT value FROM metadata WHERE key='schema:inbox'`); !reflect.DeepEqual(version, [][]any{{strconv.Itoa(inbox.WorkerCreationSchemaVersion)}}) {
		t.Fatal("inactive restore changed the current Inbox schema", version)
	}
	if after := generationRead(t, newerDestination, query); !reflect.DeepEqual(after, before) {
		t.Fatal("inbox migration or inactive restore changed the sender page", after)
	}
	plan := generationRead(t, newerDestination, "EXPLAIN QUERY PLAN "+query)
	if len(plan) != 1 || len(plan[0]) != 4 || !strings.Contains(plan[0][3].(string), "USING INDEX inbox_sender_page") {
		t.Fatal("restored sender page cannot use the sender index", plan)
	}
	if !reflect.DeepEqual(immutable, restoreTree(t, newer.Path)) {
		t.Fatal("restore changed the sealed bundle")
	}
}

// Rewind newer indexes and cutover proof before removing the v4 projection.
const removeInboxV7ToV9 = `
DROP TABLE inbox_worker_creation;
DELETE FROM metadata WHERE key IN ('inbox:worker_creation_through_message_sequence', 'inbox:native_worker_handling_through_sequence');
DROP INDEX inbox_recipient_unread_page;
DROP INDEX inbox_recipient_pending_page;
DROP INDEX inbox_recipient_worker_unread_page;
DROP INDEX inbox_recipient_worker_pending_page;
`

// Leave the canonical v3 layout in a disposable migration fixture.
const removeInboxV4Projection = removeInboxV7ToV9 + `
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
	newDst := filepath.Join(t.TempDir(), "inactive-current")
	if _, err := Restore(t.Context(), bundle.Path, newDst); err != nil {
		t.Fatal("restore populated current Inbox", err)
	}
	if got := generationRead(t, newDst, query); !reflect.DeepEqual(got, expected) {
		t.Fatal("inactive current Inbox changed the retained projection", got)
	}
	t.Run("inspect and restore populated v4 without adding root index", func(t *testing.T) {
		predecessor := restoreModifiedBundle(t, bundle, removeInboxV7ToV9+`DROP INDEX inbox_recipient_worker_page;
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
	t.Run("preserve populated predecessor v5 without adding worker inbox index", func(t *testing.T) {
		prior := restoreModifiedBundle(t, bundle, removeInboxV7ToV9+`DROP INDEX inbox_recipient_worker_page; UPDATE metadata SET value='5' WHERE key='schema:inbox'`)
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
