package inbox

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

var schemaOne = []string{`
CREATE TABLE IF NOT EXISTS inbox_conversations (
 project_id TEXT NOT NULL REFERENCES projects(id),
 id TEXT NOT NULL,
 root_message_id TEXT NOT NULL,
 PRIMARY KEY(project_id,id),
 FOREIGN KEY(project_id,root_message_id) REFERENCES inbox_messages(project_id,id) DEFERRABLE INITIALLY DEFERRED
);`, `
CREATE TABLE IF NOT EXISTS inbox_messages (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT,
 project_id TEXT NOT NULL REFERENCES projects(id),
 id TEXT NOT NULL,
 conversation_id TEXT NOT NULL,
 sender_worker_id TEXT NOT NULL,
 recipient_worker_id TEXT NOT NULL,
 reply_to_message_id TEXT,
 body TEXT NOT NULL CHECK(length(CAST(body AS BLOB)) BETWEEN 1 AND 16384),
 created_at TEXT NOT NULL,
 UNIQUE(project_id,id),
 FOREIGN KEY(project_id,conversation_id) REFERENCES inbox_conversations(project_id,id),
 FOREIGN KEY(project_id,sender_worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY(project_id,recipient_worker_id) REFERENCES workers(project_id,id),
 FOREIGN KEY(project_id,reply_to_message_id) REFERENCES inbox_messages(project_id,id)
);`, `
CREATE TABLE IF NOT EXISTS inbox_recipient_state (
 project_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 worker_id TEXT NOT NULL,
 seen INTEGER NOT NULL DEFAULT 0 CHECK(seen IN (0,1)),
 acknowledged INTEGER NOT NULL DEFAULT 0 CHECK(acknowledged IN (0,1) AND acknowledged <= seen),
 revision INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
 PRIMARY KEY(project_id,message_id,worker_id),
 FOREIGN KEY(project_id,message_id) REFERENCES inbox_messages(project_id,id),
 FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id)
);`,
	`CREATE INDEX IF NOT EXISTS inbox_recipient_page ON inbox_messages(project_id,recipient_worker_id,sequence)`,
	`CREATE INDEX IF NOT EXISTS inbox_conversation_page ON inbox_messages(project_id,conversation_id,sequence)`}

const rootCountIndexSQL = `CREATE INDEX inbox_conversation_roots ON inbox_messages(project_id,conversation_id) WHERE reply_to_message_id IS NULL`

func validateMessageTable(ctx context.Context, q queryer, version int) error {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
		FROM sqlite_schema WHERE type='table' AND name='inbox_messages'`).Scan(&ddl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return core.NormalizeStorageError(err)
	}
	if !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(SchemaSQL(version)[1]) {
		return core.Fail("schema_invalid", "Inbox message table is unavailable.", 500)
	}
	return nil
}

func validateRootCountIndex(ctx context.Context, q queryer) error {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE type='index' AND name='inbox_conversation_roots' AND tbl_name='inbox_messages'`).Scan(&ddl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return core.NormalizeStorageError(err)
	}
	if errors.Is(err, sql.ErrNoRows) || !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(rootCountIndexSQL) {
		return core.Fail("schema_invalid", "Inbox conversation root index is unavailable.", 500)
	}
	return nil
}

const recipientWorkerPageIndexSQL = `CREATE INDEX inbox_recipient_worker_page ON inbox_messages(project_id,recipient_worker_id,sequence) WHERE origin_kind='worker'`

func validateRecipientWorkerPageIndex(ctx context.Context, q queryer) error {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
		FROM sqlite_schema WHERE type='index' AND name='inbox_recipient_worker_page' AND tbl_name='inbox_messages'`).Scan(&ddl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return core.NormalizeStorageError(err)
	}
	if errors.Is(err, sql.ErrNoRows) || !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(recipientWorkerPageIndexSQL) {
		return core.Fail("schema_invalid", "The required worker inbox page index is missing or incompatible.", 500)
	}
	return nil
}

const (
	recipientUnreadWhere     = "outbox_state<2"
	recipientPendingWhere    = "outbox_state<3"
	recipientWorkerOnlyWhere = "origin_kind='worker'"
)

var recipientFilterIndexes = []struct{ name, predicate string }{
	{"inbox_recipient_unread_page", recipientUnreadWhere},
	{"inbox_recipient_pending_page", recipientPendingWhere},
	{"inbox_recipient_worker_unread_page", recipientUnreadWhere + " AND " + recipientWorkerOnlyWhere},
	{"inbox_recipient_worker_pending_page", recipientPendingWhere + " AND " + recipientWorkerOnlyWhere},
}

func recipientFilterIndexSQL() []string {
	ddl := make([]string, 0, len(recipientFilterIndexes))
	for _, index := range recipientFilterIndexes {
		ddl = append(ddl, "CREATE INDEX "+index.name+" ON inbox_messages(project_id,recipient_worker_id,sequence) WHERE "+index.predicate)
	}
	return ddl
}

func validateRecipientFilterIndexes(ctx context.Context, q queryer) error {
	definitions := recipientFilterIndexSQL()
	for i, index := range recipientFilterIndexes {
		var ddl sql.NullString
		err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
			FROM sqlite_schema WHERE type='index' AND name=? AND tbl_name='inbox_messages'`, index.name).Scan(&ddl)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if errors.Is(err, sql.ErrNoRows) || !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(definitions[i]) {
			return core.Fail("schema_invalid", "A required inbox recipient index is missing or incompatible.", 500)
		}
	}
	return nil
}

const senderPageIndexSQL = `CREATE INDEX inbox_sender_page ON inbox_messages(project_id,sender_worker_id,sequence)`

func validateSenderPageIndex(ctx context.Context, q queryer) error {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE type='index' AND name='inbox_sender_page' AND tbl_name='inbox_messages'`).Scan(&ddl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return core.NormalizeStorageError(err)
	}
	if errors.Is(err, sql.ErrNoRows) || !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(senderPageIndexSQL) {
		return core.Fail("schema_invalid", "Inbox sender page index is missing or incompatible.", 500)
	}
	return nil
}

// The retained value is a routing aid, never an independent receipt. Missing
// receipt state stays selectable so a filtered page can refuse it.
const outboxProjectionColumn = "outbox_state INTEGER NOT NULL DEFAULT 0 CHECK(outbox_state BETWEEN 0 AND 3)"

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

// OutboxProjectionTriggerSQL returns a fresh map of canonical v4 definitions for
// independent backup inventory validation.
func OutboxProjectionTriggerSQL() map[string]string {
	return map[string]string{
		"inbox_outbox_receipt_insert": outboxInsertTriggerSQL,
		"inbox_outbox_receipt_update": outboxUpdateTriggerSQL,
		"inbox_outbox_receipt_delete": outboxDeleteTriggerSQL,
	}
}

// SchemaSQL retains the exact supported bundle layouts; reads never upgrade them.
func SchemaSQL(version int) []string {
	out := append([]string(nil), schemaOne...)
	if version >= 2 {
		out[1] = strings.Replace(out[1], "sender_worker_id TEXT NOT NULL,", "sender_worker_id TEXT,\n origin_kind TEXT NOT NULL DEFAULT 'worker' CHECK((origin_kind='worker' AND sender_worker_id IS NOT NULL) OR (origin_kind='controller' AND sender_worker_id IS NULL AND reply_to_message_id IS NULL)),", 1)
	}
	if version >= 3 {
		out = append(out, senderPageIndexSQL)
	}
	if version >= 4 {
		// SQLite inserts the appended column before the first table constraint.
		out[1] = strings.Replace(out[1], "created_at TEXT NOT NULL,", "created_at TEXT NOT NULL, "+outboxProjectionColumn+",", 1)
		out = append(out, outboxUnreadIndexSQL, outboxUnacknowledgedIndexSQL, outboxInsertTriggerSQL, outboxUpdateTriggerSQL, outboxDeleteTriggerSQL)
	}
	if version >= 5 {
		out = append(out, rootCountIndexSQL)
	}
	if version >= 6 {
		out = append(out, recipientWorkerPageIndexSQL)
	}
	if version >= 7 {
		out = append(out, recipientFilterIndexSQL()...)
	}
	return out
}

// NativeWorkerHandlingSchemaVersion introduces a durable event allocator
// boundary. It does not rewrite old receipts/events or expose a wire field.
const NativeWorkerHandlingSchemaVersion = 8

const NativeWorkerHandlingCutoverKey = "inbox:native_worker_handling_through_sequence"

func inboxCutoverInvalid() error {
	return core.Fail("schema_invalid", "The Inbox native handling event boundary is unavailable.", 500)
}

// The events AUTOINCREMENT allocator can be ahead of retained rows after an
// unrelated history prune. The two-row lookahead detects duplicate allocator
// records; the positive INTEGER high-water must cover the retained maximum
// without walking the events table.
func inboxEventHighWater(ctx context.Context, q queryer) (int64, error) {
	var allocators, highest, retained int64
	if err := q.QueryRowContext(ctx, `SELECT count(*),
	COALESCE(MAX(CASE WHEN typeof(seq)='integer' AND seq>0 THEN seq ELSE -1 END),0),
	(SELECT COALESCE(MAX(sequence),0) FROM events)
	FROM (SELECT seq FROM sqlite_sequence WHERE name='events' LIMIT 2)`).Scan(&allocators, &highest, &retained); err != nil {
		return 0, err
	}
	if allocators > 1 || highest < 0 || retained < 0 || highest < retained {
		return 0, inboxCutoverInvalid()
	}
	return highest, nil
}

func readNativeWorkerHandlingCutover(ctx context.Context, q queryer) (int64, error) {
	var raw sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(value)='text' AND length(CAST(value AS BLOB)) BETWEEN 1 AND 19
		THEN value END FROM metadata WHERE key=?`, NativeWorkerHandlingCutoverKey).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, inboxCutoverInvalid()
		}
		return 0, err
	}
	boundary, err := strconv.ParseInt(raw.String, 10, 64)
	if err != nil || !raw.Valid || boundary < 0 || strconv.FormatInt(boundary, 10) != raw.String {
		return 0, inboxCutoverInvalid()
	}
	highWater, err := inboxEventHighWater(ctx, q)
	if err != nil {
		return 0, err
	}
	if boundary > highWater {
		return 0, inboxCutoverInvalid()
	}
	return boundary, nil
}

func EnsureSchema(ctx context.Context, store *core.Store) error {
	ddl := strings.Replace(SchemaSQL(2)[1], "CREATE TABLE IF NOT EXISTS inbox_messages", "CREATE TABLE inbox_messages_next", 1)
	migration := []string{
		"PRAGMA defer_foreign_keys=ON",
		"CREATE TEMP TABLE inbox_sequence_before AS SELECT seq FROM sqlite_sequence WHERE name='inbox_messages'",
		ddl,
		"INSERT INTO inbox_messages_next(sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at) SELECT sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at FROM inbox_messages",
		// DROP performs an implicit DELETE and checks every incoming FK. Give
		// those checks complete child-key indexes instead of rescanning each
		// project's conversations/replies for every retained message. The copy
		// still references the old table until the rename, so index it too.
		"CREATE INDEX inbox_migration_root_fk ON inbox_conversations(project_id,root_message_id)",
		"CREATE INDEX inbox_migration_old_reply_fk ON inbox_messages(project_id,reply_to_message_id)",
		"CREATE INDEX inbox_migration_next_reply_fk ON inbox_messages_next(project_id,reply_to_message_id)",
		"DROP TABLE inbox_messages",
		"ALTER TABLE inbox_messages_next RENAME TO inbox_messages",
		"INSERT INTO sqlite_sequence(name,seq) SELECT 'inbox_messages',max(seq) FROM inbox_sequence_before HAVING count(*)>0 AND NOT EXISTS(SELECT 1 FROM sqlite_sequence WHERE name='inbox_messages')",
		"UPDATE sqlite_sequence SET seq=max(seq,coalesce((SELECT max(seq) FROM inbox_sequence_before),0)) WHERE name='inbox_messages'",
		"DELETE FROM sqlite_sequence WHERE name='inbox_messages' AND NOT EXISTS(SELECT 1 FROM inbox_sequence_before)",
		"DROP TABLE inbox_sequence_before",
		SchemaSQL(2)[3], SchemaSQL(2)[4],
		// The old-table index was dropped with that table. Keep the supported
		// Inbox2 schema unchanged by removing the other migration-only indexes.
		"DROP INDEX inbox_migration_root_fk",
		"DROP INDEX inbox_migration_next_reply_fk",
	}
	rebuilt := false
	installHandlingCutover := false
	return store.EnsureSchemaWithCompatibility(ctx, "inbox", [][]string{schemaOne, migration, {senderPageIndexSQL}, {
		"ALTER TABLE inbox_messages ADD COLUMN " + outboxProjectionColumn,
		"UPDATE inbox_messages AS m SET outbox_state=" + outboxExpectedFromReceipt,
		outboxUnreadIndexSQL, outboxUnacknowledgedIndexSQL,
		outboxInsertTriggerSQL, outboxUpdateTriggerSQL, outboxDeleteTriggerSQL,
	}, {rootCountIndexSQL}, {recipientWorkerPageIndexSQL}, recipientFilterIndexSQL(), nil}, func(ctx context.Context, conn *sql.Conn, version int) error {
		rebuilt = version < 2
		installHandlingCutover = version < NativeWorkerHandlingSchemaVersion
		if installHandlingCutover {
			var premature bool
			if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key=?)`, NativeWorkerHandlingCutoverKey).Scan(&premature); err != nil {
				return err
			}
			if premature {
				return inboxCutoverInvalid()
			}
		} else if _, err := readNativeWorkerHandlingCutover(ctx, conn); err != nil {
			return err
		}
		if version >= 2 {
			if err := validateMessageTable(ctx, conn, version); err != nil {
				return err
			}
		}
		if version >= 3 {
			if err := validateSenderPageIndex(ctx, conn); err != nil {
				return err
			}
		}
		if version >= 5 {
			if err := validateRootCountIndex(ctx, conn); err != nil {
				return err
			}
		}
		if version >= 6 {
			if err := validateRecipientWorkerPageIndex(ctx, conn); err != nil {
				return err
			}
		}
		if version >= 7 {
			if err := validateRecipientFilterIndexes(ctx, conn); err != nil {
				return err
			}
		}
		// The partial indexes can hide mismatched rows before any reader sees them.
		// Validate existing projections in the exclusive startup transaction.
		if version >= 4 {
			return validateOutboxProjection(ctx, conn)
		}
		return nil
	}, func(ctx context.Context, conn *sql.Conn) error {
		// This callback shares the exclusive transaction and the version stamp.
		// Already-current startup validates the boundary but never advances it.
		if installHandlingCutover {
			highWater, err := inboxEventHighWater(ctx, conn)
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?)`,
				NativeWorkerHandlingCutoverKey, strconv.FormatInt(highWater, 10)); err != nil {
				return err
			}
		}
		if !rebuilt {
			return nil
		}
		// DROP/rebuild can leave SQLite's deferred violation counter pending
		// even after all same-ID parents have been restored. Check the actual
		// complete graph before restoring ordinary FK enforcement and commit.
		rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check")
		if err != nil {
			return err
		}
		bad := rows.Next()
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		if bad {
			return core.Fail("schema_invalid", "Inbox migration has inconsistent foreign-key references.", 500)
		}
		_, err = conn.ExecContext(ctx, "PRAGMA defer_foreign_keys=OFF")
		return err
	})
}
