package inbox

import (
	"context"
	"database/sql"
	"errors"
	"math"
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
		return normalizeInboxSchemaReadError(err)
	}
	expected := SchemaSQL(version)[1]
	if version >= WorkerCreationSchemaVersion {
		var asciiBytes int
		if err := q.QueryRowContext(ctx, "SELECT octet_length('a')").Scan(&asciiBytes); err != nil {
			return normalizeInboxSchemaReadError(err)
		}
		if asciiBytes == 2 {
			expected = utf16MessageTableSQL(expected)
		}
	}
	if !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(expected) {
		return core.Fail("schema_invalid", "Inbox message table is unavailable.", 500)
	}
	if version >= WorkerCreationSchemaVersion {
		var restricted bool
		err := q.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pragma_index_list('inbox_messages') WHERE origin='c' AND "unique"=1
		)`).Scan(&restricted)
		if err != nil {
			return normalizeInboxSchemaReadError(err)
		}
		if restricted {
			return core.Fail("schema_invalid", "Inbox message table is unavailable.", 500)
		}
	}
	return nil
}

// The conversation writer inserts the root message after its conversation in
// the same transaction. The current layout must defer that foreign key.
func validateConversationTable(ctx context.Context, q queryer) error {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
		FROM sqlite_schema WHERE type='table' AND name='inbox_conversations'`).Scan(&ddl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return normalizeInboxSchemaReadError(err)
	}
	if !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(schemaOne[0]) {
		return core.Fail("schema_invalid", "Inbox conversation table is unavailable.", 500)
	}
	return nil
}

// The receipt table has the same canonical layout in every Inbox version.
func validateRecipientStateTable(ctx context.Context, q queryer) error {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
    FROM sqlite_schema WHERE type='table' AND name='inbox_recipient_state'`).Scan(&ddl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return normalizeInboxSchemaReadError(err)
	}
	if !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(schemaOne[2]) {
		return core.Fail("schema_invalid", "Inbox recipient state table is unavailable.", 500)
	}
	return nil
}

func validateRootCountIndex(ctx context.Context, q queryer) error {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE type='index' AND name='inbox_conversation_roots' AND tbl_name='inbox_messages'`).Scan(&ddl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return normalizeInboxSchemaReadError(err)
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
		return normalizeInboxSchemaReadError(err)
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
		return normalizeInboxSchemaReadError(err)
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
	if version >= WorkerCreationSchemaVersion {
		out = append(out, workerCreationTableSQL)
	}
	return out
}

// NativeWorkerHandlingSchemaVersion introduces a durable event allocator
// boundary. It does not rewrite old receipts/events or expose a wire field.
const NativeWorkerHandlingSchemaVersion = 8

const NativeWorkerHandlingCutoverKey = "inbox:native_worker_handling_through_sequence"

// ValidateCurrentPhysicalSchema checks the physical Inbox objects required by
// current readers and writes before a current-schema restore can be activated.
// It does not evaluate migration namespaces or authorize any older schema.
func ValidateCurrentPhysicalSchema(ctx context.Context, q queryer) error {
	if err := validateConversationTable(ctx, q); err != nil {
		return err
	}
	if err := validateMessageTable(ctx, q, WorkerCreationSchemaVersion); err != nil {
		return err
	}
	if err := validateRecipientStateTable(ctx, q); err != nil {
		return err
	}
	if err := validateCurrentInboxBase(ctx, q); err != nil {
		return err
	}
	for _, ddl := range SchemaSQL(WorkerCreationSchemaVersion)[len(schemaOne):] {
		if err := validateInboxSchemaObject(ctx, q, ddl); err != nil {
			return err
		}
	}
	return validateWorkerCreationTable(ctx, q)
}

// Current writers rely on the declared keys for receipt and conversation
// uniqueness and on both base pagination indexes. Validate the same final
// shape at startup and backup admission; never repair a predecessor layout here.
func validateCurrentInboxBase(ctx context.Context, q queryer) error {
	// Named receipt triggers are validated separately. No additional schema
	// programs may run on writes to the current Inbox's base tables.
	var unexpectedTrigger bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
		WHERE type='trigger' AND tbl_name COLLATE NOCASE IN ('inbox_messages','inbox_conversations','inbox_recipient_state')
		AND NOT (tbl_name='inbox_recipient_state' AND name IN
			('inbox_outbox_receipt_insert','inbox_outbox_receipt_update','inbox_outbox_receipt_delete')))`).Scan(&unexpectedTrigger); err != nil {
		return normalizeInboxSchemaReadError(err)
	}
	if unexpectedTrigger {
		return core.Fail("schema_invalid", "An Inbox base table has an unsupported trigger.", 500)
	}
	if err := validateCurrentInboxIndexKinds(ctx, q); err != nil {
		return err
	}
	var restrictedReceipt, restrictedConversation bool
	if err := q.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM pragma_index_list('inbox_recipient_state') WHERE origin='c' AND "unique"=1),
		EXISTS(SELECT 1 FROM pragma_index_list('inbox_conversations') WHERE origin='c' AND "unique"=1)
	`).Scan(&restrictedReceipt, &restrictedConversation); err != nil {
		return normalizeInboxSchemaReadError(err)
	}
	if restrictedReceipt {
		return core.Fail("schema_invalid", "Inbox recipient state table has unsupported uniqueness.", 500)
	}
	if restrictedConversation {
		return core.Fail("schema_invalid", "Inbox conversations table has unsupported uniqueness.", 500)
	}
	for _, ddl := range schemaOne[3:] {
		if err := validateInboxSchemaObject(ctx, q, ddl); err != nil {
			return err
		}
	}
	return nil
}

// SQLite evaluates index expressions and partial predicates on writes. Base
// Inbox tables may keep plain nonunique lookups; only the authored message
// partial indexes (whose exact DDL is checked separately) may filter rows.
func validateCurrentInboxIndexKinds(ctx context.Context, q queryer) error {
	var partialNames []any
	for _, ddl := range SchemaSQL(WorkerCreationSchemaVersion) {
		if strings.HasPrefix(ddl, "CREATE INDEX ") && strings.Contains(ddl, " WHERE ") {
			partialNames = append(partialNames, strings.Fields(ddl)[2])
		}
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(partialNames)), ",")
	var restricted bool
	err := q.QueryRowContext(ctx, `WITH base_tables(name) AS (
		VALUES ('inbox_messages'), ('inbox_conversations'), ('inbox_recipient_state')
	)
	SELECT EXISTS(
		SELECT 1 FROM base_tables AS t, pragma_index_list(t.name) AS i
		WHERE (i.partial=1 AND (t.name<>'inbox_messages' OR i.name NOT IN (`+placeholders+`)))
		OR EXISTS (
			SELECT 1 FROM pragma_index_xinfo(i.name) AS k WHERE k."key"=1 AND k.cid<0
		)
	)`, partialNames...).Scan(&restricted)
	if err != nil {
		return normalizeInboxSchemaReadError(err)
	}
	if restricted {
		return core.Fail("schema_invalid", "An Inbox base table has an unsupported computed or partial index.", 500)
	}
	return nil
}

func validateInboxSchemaObject(ctx context.Context, q queryer, ddl string) error {
	definition := inboxDefinition(ddl)
	words := strings.Fields(definition)
	kind, name := strings.ToLower(words[1]), words[2]
	if kind == "table" { // worker-creation has its own physical contract.
		return nil
	}
	var raw sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END
FROM sqlite_schema WHERE name=? AND type=?`, name, kind).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return normalizeInboxSchemaReadError(err)
	}
	if !raw.Valid || inboxDefinition(raw.String) != definition {
		return core.Fail("schema_invalid", "A required Inbox schema object is unavailable.", 500)
	}
	return nil
}

// WorkerCreationSchemaVersion records explicit creation proof only for new
// worker messages. The predecessor prepared importer could write unread rows
// without a send event, so absence of that event cannot identify a lost native
// send. Predecessor rows are neither classified nor required to acquire v9 proof.
const WorkerCreationSchemaVersion = 9

const WorkerCreationCutoverKey = "inbox:worker_creation_through_message_sequence"

const workerCreationTableSQL = `CREATE TABLE inbox_worker_creation (
 message_sequence INTEGER PRIMARY KEY REFERENCES inbox_messages(sequence),
 sent_sequence INTEGER NOT NULL CHECK(typeof(sent_sequence)='integer' AND sent_sequence>=0)
)`

func workerCreationInvalid() error {
	return core.Fail("schema_invalid", "The Inbox worker creation boundary or proof is unavailable.", 500)
}

func validateWorkerCreationTable(ctx context.Context, q queryer) error {
	var ddl sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema
	 WHERE type='table' AND name='inbox_worker_creation'`).Scan(&ddl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return normalizeInboxSchemaReadError(err)
	}
	if !ddl.Valid || inboxDefinition(ddl.String) != workerCreationTableSQL {
		return workerCreationInvalid()
	}
	// Accept plain lookup indexes. Ignore the implicit rowid stored as an
	// auxiliary column, but do not admit expression keys or partial indexes.
	// The creation proof table has no authored trigger programs.
	var restricted bool
	err = q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM pragma_index_list('inbox_worker_creation') AS i
		WHERE i."unique"=1 OR i.partial=1 OR EXISTS (
			SELECT 1 FROM pragma_index_xinfo(i.name) AS k WHERE k."key"=1 AND k.cid<0
		)
	) OR EXISTS (
		SELECT 1 FROM sqlite_schema
		WHERE type='trigger' AND tbl_name='inbox_worker_creation' COLLATE NOCASE
	)`).Scan(&restricted)
	if err != nil {
		return normalizeInboxSchemaReadError(err)
	}
	if restricted {
		return workerCreationInvalid()
	}
	return nil
}

// ValidateWorkerCreationPredecessor checks the physical namespace of a
// database stamped before Inbox 9, including an uninstalled Inbox domain.
func ValidateWorkerCreationPredecessor(ctx context.Context, q queryer) error {
	var occupied bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM sqlite_schema WHERE type IN ('table','index','view')
		 AND name COLLATE NOCASE='inbox_worker_creation'
	) OR EXISTS(SELECT 1 FROM metadata WHERE key=?)`, WorkerCreationCutoverKey).Scan(&occupied)
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	if occupied {
		return workerCreationInvalid()
	}
	return nil
}

// Limit the allocator scan to two rows, and use the INTEGER PRIMARY KEY to
// find the largest retained message sequence without scanning messages.
func inboxMessageHighWater(ctx context.Context, q queryer) (int64, error) {
	var allocators, valid, highest, retained int64
	err := q.QueryRowContext(ctx, `SELECT count(*), count(CASE WHEN typeof(seq)='integer' AND seq>=0 THEN seq END),
	 COALESCE(MAX(CASE WHEN typeof(seq)='integer' AND seq>=0 THEN seq END),0),
	 (SELECT COALESCE(MAX(sequence),0) FROM inbox_messages)
	 FROM (SELECT seq FROM sqlite_sequence WHERE name='inbox_messages' LIMIT 2)`).Scan(&allocators, &valid, &highest, &retained)
	if err != nil {
		return 0, err
	}
	if allocators > 1 || allocators != valid || retained < 0 || highest < retained || highest == math.MaxInt64 {
		return 0, workerCreationInvalid()
	}
	return highest, nil
}

// ValidateWorkerCreationBoundary verifies the v9 boundary before activation,
// or the exact allocator that Inbox 2 through 8 retains across the upgrade.
func ValidateWorkerCreationBoundary(ctx context.Context, q queryer, version int) error {
	if version >= WorkerCreationSchemaVersion {
		_, err := readWorkerCreationCutover(ctx, q)
		return err
	}
	// V1 is rebuilt and normalizes the allocator before the cutover;
	// the v2+ layouts preserve it as-is.
	if version >= 2 {
		_, err := inboxMessageHighWater(ctx, q)
		return err
	}
	return nil
}

// A canonical nonnegative int64 fence uses at most 19 decimal digits. The
// physical reads below allow up to 38 bytes for UTF-16, then check canonical text.
func readWorkerCreationCutover(ctx context.Context, q queryer) (int64, error) {
	var raw sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(value)='text' AND length(CAST(value AS BLOB)) BETWEEN 1 AND 38
	 THEN value END FROM metadata WHERE key=?`, WorkerCreationCutoverKey).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	boundary, err := strconv.ParseInt(raw.String, 10, 64)
	if err != nil || !raw.Valid || boundary < 0 || strconv.FormatInt(boundary, 10) != raw.String {
		return 0, workerCreationInvalid()
	}
	highWater, err := inboxMessageHighWater(ctx, q)
	if err != nil {
		return 0, err
	}
	if boundary > highWater {
		return 0, workerCreationInvalid()
	}
	return boundary, nil
}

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
	if allocators > 1 || highest < 0 || retained < 0 || highest < retained || highest == math.MaxInt64 {
		return 0, inboxCutoverInvalid()
	}
	return highest, nil
}

// ValidateNativeWorkerHandlingBoundary shares startup's exact event fence
// admission with backup activation, without rewriting any retained records.
func ValidateNativeWorkerHandlingBoundary(ctx context.Context, q queryer, version int) error {
	if version >= NativeWorkerHandlingSchemaVersion {
		_, err := readNativeWorkerHandlingCutover(ctx, q)
		return err
	}
	var premature bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key=?)`, NativeWorkerHandlingCutoverKey).Scan(&premature); err != nil {
		return err
	}
	if premature {
		return inboxCutoverInvalid()
	}
	return nil
}

func readNativeWorkerHandlingCutover(ctx context.Context, q queryer) (int64, error) {
	var raw sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(value)='text' AND length(CAST(value AS BLOB)) BETWEEN 1 AND 38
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

// The wire cap is still 16 KiB of UTF-8. Valid text can occupy twice
// that many database bytes in either UTF-16 encoding.
func utf16MessageTableSQL(ddl string) string {
	return strings.Replace(ddl, "BETWEEN 1 AND 16384", "BETWEEN 1 AND 32768", 1)
}

// Refuse unexpected dependencies rather than silently dropping extensions.
// Only replay repository-owned DDL in the migration.
func allowUTF16InboxRebuild(ctx context.Context, conn *sql.Conn, version int) error {
	allowed := make(map[string]bool)
	for _, ddl := range SchemaSQL(version)[3:] {
		allowed[inboxDefinition(ddl)] = true
	}
	rows, err := conn.QueryContext(ctx, `SELECT CASE WHEN octet_length(sql)<=16384 THEN sql END FROM sqlite_schema
WHERE tbl_name='inbox_messages' AND type IN ('index','trigger') AND sql IS NOT NULL LIMIT ?`, len(allowed)+1)
	if err != nil {
		return core.NormalizeStorageError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ddl sql.NullString
		if err := rows.Scan(&ddl); err != nil {
			return core.NormalizeStorageError(err)
		}
		if !ddl.Valid || !allowed[inboxDefinition(ddl.String)] {
			return core.Fail("schema_invalid", "Inbox migration cannot preserve an unexpected message-table dependency.", 500)
		}
	}
	return core.NormalizeStorageError(rows.Err())
}

// workerCreationMigration rebuilds only UTF-16 message tables, before
// creation witnesses are installed. UTF-8 needs no rewrite.
func workerCreationMigration() []string {
	ddl := strings.Replace(utf16MessageTableSQL(SchemaSQL(WorkerCreationSchemaVersion)[1]), "CREATE TABLE IF NOT EXISTS inbox_messages", "CREATE TABLE inbox_messages_next", 1)
	statements := []string{
		"PRAGMA defer_foreign_keys=ON",
		"CREATE TEMP TABLE inbox_sequence_before AS SELECT seq FROM sqlite_sequence WHERE name='inbox_messages'",
		ddl,
		"INSERT INTO inbox_messages_next(sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at,origin_kind,outbox_state) SELECT sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at,origin_kind,outbox_state FROM inbox_messages",
		"CREATE INDEX inbox_migration_root_fk ON inbox_conversations(project_id,root_message_id)",
		"CREATE INDEX inbox_migration_old_reply_fk ON inbox_messages(project_id,reply_to_message_id)",
		"CREATE INDEX inbox_migration_next_reply_fk ON inbox_messages_next(project_id,reply_to_message_id)",
		"DROP TRIGGER inbox_outbox_receipt_insert",
		"DROP TRIGGER inbox_outbox_receipt_update",
		"DROP TRIGGER inbox_outbox_receipt_delete",
		"DROP TABLE inbox_messages",
		"ALTER TABLE inbox_messages_next RENAME TO inbox_messages",
		"INSERT INTO sqlite_sequence(name,seq) SELECT 'inbox_messages',max(seq) FROM inbox_sequence_before HAVING count(*)>0 AND NOT EXISTS(SELECT 1 FROM sqlite_sequence WHERE name='inbox_messages')",
		"UPDATE sqlite_sequence SET seq=max(seq,coalesce((SELECT max(seq) FROM inbox_sequence_before),0)) WHERE name='inbox_messages'",
		"DELETE FROM sqlite_sequence WHERE name='inbox_messages' AND NOT EXISTS(SELECT 1 FROM inbox_sequence_before)",
		"DROP TABLE inbox_sequence_before",
		"DROP INDEX inbox_migration_root_fk",
		"DROP INDEX inbox_migration_next_reply_fk",
	}
	return append(statements, SchemaSQL(WorkerCreationSchemaVersion)[3:]...)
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
	installCreationCutover := false
	migrations := [][]string{schemaOne, migration, {senderPageIndexSQL}, {
		"ALTER TABLE inbox_messages ADD COLUMN " + outboxProjectionColumn,
		"UPDATE inbox_messages AS m SET outbox_state=" + outboxExpectedFromReceipt,
		outboxUnreadIndexSQL, outboxUnacknowledgedIndexSQL,
		outboxInsertTriggerSQL, outboxUpdateTriggerSQL, outboxDeleteTriggerSQL,
	}, {rootCountIndexSQL}, {recipientWorkerPageIndexSQL}, recipientFilterIndexSQL(), nil, {workerCreationTableSQL}}
	return store.EnsureSchemaWithCompatibility(ctx, "inbox", migrations, func(ctx context.Context, conn *sql.Conn, version int) error {
		rebuilt = version < 2
		if version < WorkerCreationSchemaVersion {
			var asciiBytes int
			if err := conn.QueryRowContext(ctx, "SELECT octet_length('a')").Scan(&asciiBytes); err != nil {
				return err
			}
			if asciiBytes == 2 {
				if version > 0 {
					if err := allowUTF16InboxRebuild(ctx, conn, version); err != nil {
						return err
					}
				}
				migrations[WorkerCreationSchemaVersion-1] = workerCreationMigration()
				rebuilt = true
			}
		}
		installHandlingCutover = version < NativeWorkerHandlingSchemaVersion
		installCreationCutover = version < WorkerCreationSchemaVersion
		if installCreationCutover {
			if err := ValidateWorkerCreationPredecessor(ctx, conn); err != nil {
				return err
			}
		} else {
			if err := validateWorkerCreationTable(ctx, conn); err != nil {
				return err
			}
			if _, err := readWorkerCreationCutover(ctx, conn); err != nil {
				return err
			}
		}
		if err := ValidateNativeWorkerHandlingBoundary(ctx, conn, version); err != nil {
			return err
		}
		if version >= WorkerCreationSchemaVersion {
			if err := validateConversationTable(ctx, conn); err != nil {
				return err
			}
			if err := validateCurrentInboxBase(ctx, conn); err != nil {
				return err
			}
		}
		if version >= 1 {
			if err := validateRecipientStateTable(ctx, conn); err != nil {
				return err
			}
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
		if installCreationCutover {
			highWater, err := inboxMessageHighWater(ctx, conn)
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?)`,
				WorkerCreationCutoverKey, strconv.FormatInt(highWater, 10)); err != nil {
				return err
			}
		}
		if err := validateCurrentInboxBase(ctx, conn); err != nil {
			return err
		}
		if !rebuilt {
			return nil
		}
		// DROP/rebuild can leave SQLite's deferred violation counter pending
		// even after all same-ID parents have been restored. Check the actual
		// affected Inbox graph before restoring ordinary FK enforcement and
		// commit; unrelated tables are not part of this rebuild.
		for _, query := range []string{
			"PRAGMA foreign_key_check(inbox_messages)",
			"PRAGMA foreign_key_check(inbox_conversations)",
			"PRAGMA foreign_key_check(inbox_recipient_state)",
			"PRAGMA foreign_key_check(inbox_worker_creation)",
		} {
			rows, err := conn.QueryContext(ctx, query)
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
		}
		_, err := conn.ExecContext(ctx, "PRAGMA defer_foreign_keys=OFF")
		return err
	})
}
