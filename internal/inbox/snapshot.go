package inbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/strictjson"
	sqlite3 "modernc.org/sqlite/lib"
)

const controllerAckReceiptMismatch = `e.event_type='message.acknowledged' AND (r.acknowledged IS NOT 1 OR e.revision NOT IN (2,3) OR e.revision<>r.revision)`

const invalidInboxReceiptState = `typeof(r.revision)<>'integer' OR r.revision NOT BETWEEN 1 AND 3 OR (r.seen=0 AND r.revision<>1) OR (r.acknowledged=0 AND r.revision>2)`

// Delivery of a replayable native send after the durable cutover proves
// the initial unread state. Require only the events needed to reach today's
// receipt; a direct ACK at revision two never enacted a separate seen event.
// A post-cutover seen event also proves any following ACK must be native,
// even if the send itself came from the predecessor.
const missingNativeWorkerHandling = `(send_seq > ?1 AND (
   (((r.revision=2 AND r.acknowledged=0) OR r.revision=3) AND seen_seq IS NULL)
   OR (r.acknowledged=1 AND ack_seq IS NULL)
)) OR (seen_seq > ?1 AND r.acknowledged=1 AND ack_seq IS NULL)`

func inboxDefinition(sql string) string {
	sql = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(sql), ";"))
	// SQLite strips IF NOT EXISTS when storing CREATE statements and quotes
	// a table name after ALTER TABLE RENAME. Canonicalize these header forms
	// only: the exact body (including defaults) is part of the backup format.
	for _, header := range []string{"CREATE TABLE ", "CREATE INDEX "} {
		if rest, ok := strings.CutPrefix(sql, header); ok {
			rest = strings.TrimPrefix(rest, "IF NOT EXISTS ")
			if header == "CREATE TABLE " && strings.HasPrefix(rest, `"inbox_messages" (`) {
				rest = "inbox_messages" + rest[len(`"inbox_messages"`):]
			}
			return header + rest
		}
	}
	return sql
}

// ErrSnapshotReadUnavailable identifies a current snapshot whose schema or
// content read could not complete because SQLite reported an operational error. It
// carries no driver diagnostics or snapshot data.
var ErrSnapshotReadUnavailable = errors.New("Inbox snapshot read could not complete.")

// IsSnapshotReadUnavailable recognizes both the sanitized snapshot marker and
// an operational driver error from a direct SQLite read.
func IsSnapshotReadUnavailable(err error) bool {
	if errors.Is(err, ErrSnapshotReadUnavailable) {
		return true
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		// Match the operational errors retained by the shared assignment proof reader.
		switch coded.Code() & 0xff {
		case sqlite3.SQLITE_IOERR, sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED,
			sqlite3.SQLITE_INTERRUPT, sqlite3.SQLITE_NOMEM, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_FULL:
			return true
		}
	}
	return false
}

type inboxSchemaReadUnavailable struct{ error }

func (e inboxSchemaReadUnavailable) Unwrap() []error {
	return []error{e.error, ErrSnapshotReadUnavailable}
}

// Retain the operational-read classification without exposing the driver error or
// replacing the normalized storage error to which startup callers already map.
func normalizeInboxSchemaReadError(err error) error {
	normalized := core.NormalizeStorageError(err)
	if IsSnapshotReadUnavailable(err) {
		return inboxSchemaReadUnavailable{normalized}
	}
	return normalized
}

// ValidateSnapshot checks retained origin/receipt/conversation authority without
// migrating old bundles or manufacturing delivery events for imported workers.
func ValidateSnapshot(ctx context.Context, q queryer, version int) error {
	invalid := func(cause error) error {
		if version == WorkerCreationSchemaVersion && IsSnapshotReadUnavailable(cause) {
			return ErrSnapshotReadUnavailable
		}
		return core.Fail("storage_unavailable", "Stored inbox origins or conversation references are unavailable.", 500)
	}
	if version < 1 || version > WorkerCreationSchemaVersion {
		return invalid(nil)
	}
	if err := validateRecipientStateTable(ctx, q); err != nil {
		return invalid(err)
	}
	if version >= WorkerCreationSchemaVersion {
		if err := validateConversationTable(ctx, q); err != nil {
			return invalid(err)
		}
	}
	legacyThrough := int64(math.MaxInt64)
	if version >= NativeWorkerHandlingSchemaVersion {
		var err error
		legacyThrough, err = readNativeWorkerHandlingCutover(ctx, q)
		if err != nil {
			return invalid(err)
		}
	}
	if err := validateMessageTable(ctx, q, version); err != nil {
		return invalid(err)
	}
	if version >= 3 {
		if err := validateSenderPageIndex(ctx, q); err != nil {
			return invalid(err)
		}
	}
	if version >= 4 {
		if err := validateOutboxProjection(ctx, q); err != nil {
			return invalid(err)
		}
	}
	if version >= 5 {
		if err := validateRootCountIndex(ctx, q); err != nil {
			return invalid(err)
		}
	}
	if version >= 6 {
		if err := validateRecipientWorkerPageIndex(ctx, q); err != nil {
			return invalid(err)
		}
	}

	if version >= 7 {
		if err := validateRecipientFilterIndexes(ctx, q); err != nil {
			return invalid(err)
		}
	}

	if version >= WorkerCreationSchemaVersion {
		if err := validateWorkerCreationTable(ctx, q); err != nil {
			return invalid(err)
		}
		creationThrough, err := readWorkerCreationCutover(ctx, q)
		if err != nil {
			return invalid(err)
		}
		// The two joins are exact INTEGER PRIMARY KEY probes. Above the
		// message allocator fence, every worker writer must distinguish
		// native sends from explicitly imported history. An ACK's own event
		// sequence cannot make that distinction.
		var bad bool
		if err = q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM inbox_messages m LEFT JOIN inbox_worker_creation c ON c.message_sequence=m.sequence
  WHERE m.sequence>?1 AND m.origin_kind='worker' AND c.message_sequence IS NULL)
 OR EXISTS(
 SELECT 1 FROM inbox_worker_creation c
 LEFT JOIN inbox_messages m ON m.sequence=c.message_sequence
 LEFT JOIN events e ON e.sequence=c.sent_sequence
  WHERE c.message_sequence<=?1 OR m.origin_kind IS NOT 'worker'
   OR typeof(c.sent_sequence)<>'integer' OR c.sent_sequence<0
   OR (c.sent_sequence>0 AND (c.sent_sequence<=?2 OR e.project_id IS NOT m.project_id
        OR e.resource_id IS NOT m.id OR e.event_type IS NOT 'message.sent' OR e.revision IS NOT 1)))`,
			creationThrough, legacyThrough).Scan(&bad); err != nil || bad {
			return invalid(err)
		}
		if err := validatePreparedParticipantAncestry(ctx, q); err != nil {
			return invalid(err)
		}
	}

	// Check canonical JSON before asking SQLite to compare members. The
	// producer emits bounded, unique-key objects; replay decodes them in Go.
	// An ambiguous document cannot supply integrity evidence in either view.
	assignmentBoundary, err := core.ReadAssignmentEventBoundary(ctx, q)
	if err != nil {
		return invalid(err)
	}
	if err := validateRetainedInboxEventJSON(ctx, q, assignmentBoundary); err != nil {
		return invalid(err)
	}
	if err := validateRetainedConversationIDs(ctx, q); err != nil {
		return invalid(err)
	}
	if err := validateRetainedAssignmentHistory(ctx, q, assignmentBoundary); err != nil {
		return invalid(err)
	}
	origin := "'worker'"
	if version >= 2 {
		origin = "m.origin_kind"
	}
	// The feed selects events by a retained recipient, even in Inbox 1.
	// Recipient-less legacy worker events are intentionally not replayable;
	// native sends and handling after the event cutover must be replayable,
	// including new handling of a predecessor message.
	// A replayable native send proves an unread initial receipt. Prepared
	// imports may retain seen revision-one receipts but do not mint sent events.
	// Drive the receipt and event-order checks from events. Pin the join
	// order so each row probes the message and receipt keys, rather than
	// scanning a project's events for every retained message.
	creationJoin, importedSend := "", ""
	if version >= WorkerCreationSchemaVersion {
		creationJoin = " LEFT JOIN inbox_worker_creation wc ON wc.message_sequence=m.sequence"
		importedSend = " OR (max(wc.sent_sequence)=0 AND send_seq IS NOT NULL)"
	}
	query := `SELECT EXISTS(SELECT 1 FROM inbox_conversations c LEFT JOIN inbox_messages r ON r.project_id=c.project_id AND r.id=c.root_message_id WHERE r.id IS NULL OR r.conversation_id<>c.id OR r.reply_to_message_id IS NOT NULL)
 OR EXISTS(SELECT 1 FROM inbox_recipient_state r WHERE ` + invalidInboxReceiptState + `)
 OR EXISTS(SELECT 1 FROM inbox_messages m LEFT JOIN inbox_conversations c ON c.project_id=m.project_id AND c.id=m.conversation_id WHERE typeof(m.sequence)<>'integer' OR m.sequence<1 OR c.id IS NULL OR NOT EXISTS(SELECT 1 FROM inbox_recipient_state s WHERE s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=m.recipient_worker_id)
 OR EXISTS(SELECT 1 FROM inbox_recipient_state s WHERE s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id<>m.recipient_worker_id)
 OR (` + origin + `='worker' AND m.sender_worker_id IS NULL)
 OR (` + origin + `='controller' AND (m.sender_worker_id IS NOT NULL OR m.reply_to_message_id IS NOT NULL OR c.root_message_id<>m.id OR EXISTS(SELECT 1 FROM inbox_messages x WHERE x.project_id=m.project_id AND x.conversation_id=m.conversation_id AND x.id<>m.id)))
 OR (` + origin + ` NOT IN ('worker','controller'))
 OR (m.reply_to_message_id IS NULL AND m.id<>c.root_message_id)
 OR (m.reply_to_message_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM inbox_messages p WHERE p.project_id=m.project_id AND p.id=m.reply_to_message_id AND p.conversation_id=m.conversation_id AND p.sequence<m.sequence)))
 OR EXISTS(SELECT 1 FROM events e LEFT JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
 WHERE e.event_type IN ('message.sent','message.seen','message.acknowledged')
  AND (json_extract(e.payload_json,'$.recipient_worker_id') IS NOT NULL OR e.sequence > ?1)
  AND (typeof(e.revision)<>'integer' OR e.revision < 1 OR (e.event_type='message.sent' AND e.revision<>1) OR m.id IS NULL
   OR json_type(e.payload_json,'$.recipient_worker_id') IS NOT 'text'
   OR json_type(e.payload_json,'$.conversation_id') IS NOT 'text' OR (` + origin + `='worker'
   AND (json_extract(e.payload_json,'$.recipient_worker_id') IS NOT m.recipient_worker_id
    OR json_extract(e.payload_json,'$.conversation_id') IS NOT m.conversation_id
    OR json_type(e.payload_json,'$.origin_kind') IS NOT NULL
    OR (e.event_type='message.sent' AND (json_type(e.payload_json,'$.sender_worker_id') IS NOT 'text' OR json_extract(e.payload_json,'$.sender_worker_id') IS NOT m.sender_worker_id))
    OR (e.event_type<>'message.sent' AND json_extract(e.payload_json,'$.sender_worker_id') IS NOT NULL)))))
 OR EXISTS(SELECT 1 FROM events e JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  JOIN inbox_recipient_state r ON r.project_id=m.project_id AND r.message_id=m.id AND r.worker_id=m.recipient_worker_id
  WHERE e.event_type='message.sent' AND ` + origin + `='worker'
  AND json_extract(e.payload_json,'$.recipient_worker_id') IS NOT NULL AND r.revision=1 AND r.seen=1)
 OR EXISTS(SELECT 1 FROM events e JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  WHERE e.event_type IN ('message.sent','message.seen','message.acknowledged')
    AND json_extract(e.payload_json,'$.recipient_worker_id') IS NOT NULL
  GROUP BY e.project_id,e.resource_id,e.event_type HAVING count(*)>1)
 OR EXISTS(SELECT 1 FROM events e CROSS JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  CROSS JOIN inbox_recipient_state r ON r.project_id=m.project_id AND r.message_id=m.id AND r.worker_id=m.recipient_worker_id
  WHERE e.event_type IN ('message.seen','message.acknowledged') AND ` + origin + `='worker'
  AND json_extract(e.payload_json,'$.recipient_worker_id') IS NOT NULL
  AND (r.revision<e.revision OR r.seen IS NOT 1 OR (e.event_type='message.seen' AND (e.revision<>2 OR (r.acknowledged=1 AND r.revision<=e.revision)))
   OR (e.event_type='message.acknowledged' AND (r.acknowledged IS NOT 1 OR e.revision NOT IN (2,3) OR e.revision<>r.revision))))
 OR EXISTS(SELECT max(CASE WHEN e.event_type='message.sent' THEN e.sequence END) AS send_seq,
  max(CASE WHEN e.event_type='message.seen' THEN e.sequence END) AS seen_seq,
  max(CASE WHEN e.event_type='message.acknowledged' THEN e.sequence END) AS ack_seq
  FROM events e CROSS JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  CROSS JOIN inbox_recipient_state r ON r.project_id=m.project_id AND r.message_id=m.id AND r.worker_id=m.recipient_worker_id` + creationJoin + `
  WHERE e.event_type IN ('message.sent','message.seen','message.acknowledged') AND ` + origin + `='worker'
  AND json_extract(e.payload_json,'$.recipient_worker_id') IS NOT NULL
  GROUP BY e.project_id,e.resource_id,r.revision,r.acknowledged
  HAVING send_seq >= min(CASE WHEN e.event_type<>'message.sent' THEN e.sequence END)
      OR seen_seq >= ack_seq
      OR max(CASE WHEN e.event_type='message.seen' THEN e.revision END) >= max(CASE WHEN e.event_type='message.acknowledged' THEN e.revision END)
      OR (` + missingNativeWorkerHandling + `)` + importedSend + `)`
	var bad bool
	if err := q.QueryRowContext(ctx, query, legacyThrough).Scan(&bad); err != nil || bad {
		return invalid(err)
	}
	if version >= WorkerCreationSchemaVersion {
		// Prepared imports may carry handled flags at revision one. Later
		// revisions are native actions and need their own replay evidence.
		// Drive this check from recorded creation and receipt rows so even
		// an import without any matching events cannot disappear.
		err := q.QueryRowContext(ctx, `WITH handling AS MATERIALIZED (
 SELECT project_id,resource_id,
  max(CASE WHEN event_type='message.seen' THEN sequence END) AS seen_seq,
  max(CASE WHEN event_type='message.acknowledged' THEN sequence END) AS ack_seq
 FROM events
 WHERE sequence > ? AND event_type IN ('message.seen','message.acknowledged')
   AND json_extract(payload_json,'$.recipient_worker_id') IS NOT NULL
 GROUP BY project_id,resource_id)
 SELECT EXISTS(
  SELECT 1 FROM inbox_worker_creation wc
  JOIN inbox_messages m ON m.sequence=wc.message_sequence
  JOIN inbox_recipient_state r ON r.project_id=m.project_id AND r.message_id=m.id AND r.worker_id=m.recipient_worker_id
  LEFT JOIN handling h ON h.project_id=m.project_id AND h.resource_id=m.id
  WHERE wc.sent_sequence=0 AND r.revision>1 AND
   (((r.revision=2 AND r.acknowledged=0) OR r.revision=3) AND h.seen_seq IS NULL
    OR (r.acknowledged=1 AND h.ack_seq IS NULL)))`, legacyThrough).Scan(&bad)
		if err != nil || bad {
			return invalid(err)
		}
	}
	if err := validateRetainedMessages(ctx, q); err != nil {
		return invalid(err)
	}
	if version >= 2 {
		// Controller-origin messages and explicit origin markers first
		// appeared in Inbox 2. Their own proof is additional to worker replay.
		// Retained handling events imply monotonic receipt flags. Do not
		// demand new handling history for imported worker receipts.
		err := q.QueryRowContext(ctx, `WITH sent AS MATERIALIZED (
 SELECT e.project_id,e.resource_id,count(*) AS total,
 sum(CASE WHEN e.actor_id<>'' AND json_extract(e.payload_json,'$.origin_kind')='controller' AND json_extract(e.payload_json,'$.sender_worker_id')='' AND json_extract(e.payload_json,'$.recipient_worker_id')=m.recipient_worker_id AND json_extract(e.payload_json,'$.conversation_id')=m.conversation_id THEN 1 ELSE 0 END) AS valid,
 max(e.sequence) AS sent_seq
 FROM events e CROSS JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
 WHERE e.event_type='message.sent' AND m.origin_kind='controller' GROUP BY e.project_id,e.resource_id),
 handling AS MATERIALIZED (
 SELECT e.project_id,e.resource_id,
  max(CASE WHEN e.event_type='message.seen' THEN e.sequence END) AS seen_seq,
  max(CASE WHEN e.event_type='message.acknowledged' THEN e.sequence END) AS ack_seq
 FROM events e JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
 WHERE m.origin_kind='controller' AND e.event_type IN ('message.seen','message.acknowledged')
 GROUP BY e.project_id,e.resource_id)
 SELECT EXISTS(SELECT 1 FROM inbox_messages m LEFT JOIN sent s ON s.project_id=m.project_id AND s.resource_id=m.id WHERE m.origin_kind='controller' AND (coalesce(s.total,0)<>1 OR coalesce(s.valid,0)<>1))
 OR EXISTS(SELECT 1 FROM inbox_messages m JOIN inbox_recipient_state r ON r.project_id=m.project_id AND r.message_id=m.id AND r.worker_id=m.recipient_worker_id
  LEFT JOIN handling h ON h.project_id=m.project_id AND h.resource_id=m.id
  LEFT JOIN sent s ON s.project_id=m.project_id AND s.resource_id=m.id
  WHERE m.origin_kind='controller' AND (
   (r.acknowledged IS NOT 0 AND r.seen IS NOT 1)
   OR (r.seen=1 AND r.revision=1)
   OR (r.revision=2 AND r.acknowledged=0 AND h.seen_seq IS NULL)
   OR (r.acknowledged=1 AND h.ack_seq IS NULL)
   OR h.seen_seq<=s.sent_seq OR h.ack_seq<=s.sent_seq
   OR (r.revision=3 AND (h.seen_seq IS NULL OR h.ack_seq<=h.seen_seq))))
 OR EXISTS(SELECT 1 FROM events e LEFT JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  WHERE e.event_type IN ('message.sent','message.seen','message.acknowledged') AND json_extract(e.payload_json,'$.origin_kind')='controller' AND m.origin_kind IS NOT 'controller')
 OR EXISTS(SELECT 1 FROM events e JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  WHERE e.event_type IN ('message.sent','message.seen','message.acknowledged')
  AND m.origin_kind='worker' AND json_type(e.payload_json,'$.origin_kind') IS NOT NULL)
 OR EXISTS(SELECT 1 FROM events e JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  WHERE e.event_type IN ('message.seen','message.acknowledged') AND m.origin_kind='controller'
  AND (json_extract(e.payload_json,'$.origin_kind') IS NOT 'controller'
   OR json_extract(e.payload_json,'$.sender_worker_id') IS NOT NULL
   OR json_extract(e.payload_json,'$.recipient_worker_id') IS NOT m.recipient_worker_id
   OR json_extract(e.payload_json,'$.conversation_id') IS NOT m.conversation_id))
 OR EXISTS(SELECT 1 FROM events e JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  JOIN inbox_recipient_state r ON r.project_id=m.project_id AND r.message_id=m.id AND r.worker_id=m.recipient_worker_id
  WHERE e.event_type IN ('message.seen','message.acknowledged') AND m.origin_kind='controller'
  AND (r.revision<e.revision OR r.seen IS NOT 1 OR (e.event_type='message.seen' AND e.revision<>2)
   OR (`+controllerAckReceiptMismatch+`)))
 OR EXISTS(SELECT 1 FROM events e JOIN inbox_messages m ON m.project_id=e.project_id AND m.id=e.resource_id
  WHERE m.origin_kind='controller' AND e.event_type IN ('message.seen','message.acknowledged')
  GROUP BY e.project_id,e.resource_id,e.revision HAVING count(*)>1)
 OR EXISTS(SELECT 1 FROM inbox_messages x JOIN inbox_messages p ON p.project_id=x.project_id AND p.id=x.reply_to_message_id WHERE p.origin_kind='controller')`).Scan(&bad)
		if err != nil || bad {
			return invalid(err)
		}
	}
	return nil
}

// Only retained prepared replies seed this proof. Follow predecessor edges
// regardless of their creation provenance, without imposing this narrower
// participant contract on unrelated historical conversations. UNION memoizes
// by INTEGER PRIMARY KEY so shared ancestor chains are expanded only once.
func validatePreparedParticipantAncestry(ctx context.Context, q queryer) error {
	var bad bool
	err := q.QueryRowContext(ctx, `WITH RECURSIVE ancestry(sequence) AS (
 SELECT m.sequence FROM inbox_worker_creation c
 JOIN inbox_messages m ON m.sequence=c.message_sequence
 WHERE c.sent_sequence=0 AND m.reply_to_message_id IS NOT NULL
 UNION
 SELECT p.sequence FROM ancestry a
 JOIN inbox_messages m ON m.sequence=a.sequence
 JOIN inbox_messages p ON p.project_id=m.project_id AND p.id=m.reply_to_message_id
  AND p.conversation_id=m.conversation_id AND p.sequence<m.sequence
 WHERE p.reply_to_message_id IS NOT NULL
 )
 SELECT EXISTS(
 SELECT 1 FROM ancestry a
 JOIN inbox_messages m ON m.sequence=a.sequence
 WHERE NOT EXISTS(
 SELECT 1 FROM inbox_messages p
 WHERE p.project_id=m.project_id AND p.id=m.reply_to_message_id
  AND p.conversation_id=m.conversation_id AND p.sequence<m.sequence
  AND ((p.sender_worker_id=m.sender_worker_id AND p.recipient_worker_id=m.recipient_worker_id)
    OR (p.sender_worker_id=m.recipient_worker_id AND p.recipient_worker_id=m.sender_worker_id))
 ))`).Scan(&bad)
	if err == nil && bad {
		err = strictjson.ErrSyntax
	}
	return err
}

func validateRetainedMessages(ctx context.Context, q queryer) error {
	// The SQL projection bounds stored bytes (including UTF-16 databases);
	// preparedMessageTime separately enforces the 64-byte Go wire limit.
	rows, err := q.QueryContext(ctx, `SELECT CASE WHEN typeof(id)='text' AND length(CAST(id AS BLOB)) BETWEEN 1 AND 256 THEN id END,
		CASE WHEN sender_worker_id IS NULL THEN NULL
			WHEN typeof(sender_worker_id)='text' AND octet_length(sender_worker_id) BETWEEN 1 AND 256*octet_length('a') THEN sender_worker_id
			ELSE '' END,
		CASE WHEN typeof(recipient_worker_id)='text' AND octet_length(recipient_worker_id) BETWEEN 1 AND 256*octet_length('a') THEN recipient_worker_id END,
		CASE WHEN typeof(body)='text' AND octet_length(body)<=?*octet_length('a') THEN body END,
		CASE WHEN typeof(created_at)='text' AND length(CAST(created_at AS BLOB))<=128 THEN created_at END
		FROM inbox_messages`, MaxBodyBytes)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, sender, recipient, body, createdAt sql.NullString
		if err := rows.Scan(&id, &sender, &recipient, &body, &createdAt); err != nil {
			return err
		}
		_, validTime := preparedMessageTime(createdAt.String)
		// The browser needs readable IDs even for eventless imported rows,
		// including the message referenced as a conversation root. The stored
		// worker sender uses the reader's older ID contract, not import grammar.
		if !id.Valid || !browserInboxID.MatchString(id.String) ||
			(sender.Valid && !validMessageOrigin("", sender.String)) ||
			!recipient.Valid || !validStoredRecipientID(recipient.String) ||
			!body.Valid || !validStoredBody(body.String) || !createdAt.Valid || !validTime {
			return strictjson.ErrSyntax
		}
	}
	return rows.Err()
}

var browserInboxID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func validateRetainedAssignmentHistory(ctx context.Context, q queryer, boundary core.AssignmentEventBoundary) error {
	if err := boundary.ValidatePostCutoverAssignmentEvents(ctx, q); err != nil {
		return err
	}
	var hasAssignments bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE event_type IN ('job.assigned','job.unassigned'))`).Scan(&hasAssignments); err != nil || !hasAssignments {
		return err
	}
	// Compare immutable job revisions, not today's owner. History keys
	// perform the lookup even when a later worker now owns the job.
	// Legacy notices for the same transfer must agree, including omission.
	// A named third party cannot suppress either half. Owner-initiated
	// and unattributed transfers may have one notice. For native notices,
	// the shared witness establishes the exact transfer obligations.
	var invalid bool
	legacyThrough := int64(math.MaxInt64)
	if boundary.Installed {
		legacyThrough = boundary.LegacyThrough
	}
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM events e
		LEFT JOIN job_history cur ON cur.project_id=e.project_id AND cur.job_id=e.resource_id AND cur.revision=e.revision
		LEFT JOIN job_history prev ON prev.project_id=e.project_id AND prev.job_id=e.resource_id AND prev.revision=e.revision-1
		WHERE e.event_type IN ('job.assigned','job.unassigned') AND e.sequence<=?1 AND (
			cur.revision IS NULL OR cur.actor_id IS NOT e.actor_id OR (e.revision>1 AND prev.revision IS NULL)
			OR (json_type(e.payload_json,'$.sender_worker_id') IS NOT NULL AND NOT EXISTS(
				SELECT 1 FROM workers w WHERE w.project_id=e.project_id
				AND w.id=json_extract(e.payload_json,'$.sender_worker_id')))
			OR (e.event_type='job.assigned' AND (
				json_extract(cur.state_json,'$.worker_id') IS NOT json_extract(e.payload_json,'$.recipient_worker_id')
				OR json_extract(prev.state_json,'$.worker_id') IS json_extract(e.payload_json,'$.recipient_worker_id')))
			OR (e.event_type='job.unassigned' AND (
				json_extract(prev.state_json,'$.worker_id') IS NOT json_extract(e.payload_json,'$.recipient_worker_id')
				OR json_extract(cur.state_json,'$.worker_id') IS json_extract(e.payload_json,'$.recipient_worker_id')))
		)) OR EXISTS (
		SELECT 1 FROM events WHERE event_type IN ('job.assigned','job.unassigned')
		GROUP BY project_id,resource_id,revision,event_type HAVING count(*)>1
	) OR EXISTS (
		SELECT 1 FROM (
			SELECT sequence,project_id,resource_id,revision,event_type,
				lag(revision) OVER job_events AS prior_revision,
				lead(revision) OVER job_events AS next_revision,
				lag(event_type) OVER job_events AS prior_type,
				json_extract(payload_json,'$.sender_worker_id') AS sender,
				lag(json_extract(payload_json,'$.sender_worker_id')) OVER job_events AS prior_sender
			FROM events WHERE event_type IN ('job.assigned','job.unassigned')
			WINDOW job_events AS (PARTITION BY project_id,resource_id ORDER BY sequence)
		) AS attention WHERE revision<prior_revision OR
		    (revision=prior_revision AND (
				(event_type='job.unassigned' AND prior_type='job.assigned')
				OR (sequence<=?1 AND event_type='job.assigned' AND prior_type='job.unassigned' AND sender IS NOT prior_sender)
			)) OR CASE WHEN sequence<=?1 AND sender IS NOT NULL AND prior_revision IS NOT revision AND next_revision IS NOT revision
				THEN EXISTS(SELECT 1 FROM job_history cur
				JOIN job_history prev ON prev.project_id=cur.project_id AND prev.job_id=cur.job_id AND prev.revision=cur.revision-1
				WHERE cur.project_id=attention.project_id AND cur.job_id=attention.resource_id AND cur.revision=attention.revision
					AND json_extract(prev.state_json,'$.worker_id') NOT IN ('',attention.sender)
					AND json_extract(cur.state_json,'$.worker_id') NOT IN ('',attention.sender))
				ELSE 0 END
	)`, legacyThrough).Scan(&invalid)
	if err == nil && invalid {
		err = strictjson.ErrSyntax
	}
	return err
}

func validateRetainedConversationIDs(ctx context.Context, q queryer) error {
	rows, err := q.QueryContext(ctx, `SELECT CASE WHEN typeof(id)='text' AND length(CAST(id AS BLOB)) BETWEEN 1 AND 256
		THEN id END FROM inbox_conversations`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if !id.Valid || !browserInboxID.MatchString(id.String) {
			return strictjson.ErrSyntax
		}
	}
	return rows.Err()
}

func validateOutboxProjection(ctx context.Context, q queryer) error {
	for _, obj := range []struct{ kind, name, table, sql string }{
		{"index", "inbox_sender_unread_page", "inbox_messages", outboxUnreadIndexSQL},
		{"index", "inbox_sender_unacknowledged_page", "inbox_messages", outboxUnacknowledgedIndexSQL},
		{"trigger", "inbox_outbox_receipt_insert", "inbox_recipient_state", outboxInsertTriggerSQL},
		{"trigger", "inbox_outbox_receipt_update", "inbox_recipient_state", outboxUpdateTriggerSQL},
		{"trigger", "inbox_outbox_receipt_delete", "inbox_recipient_state", outboxDeleteTriggerSQL},
	} {
		var ddl sql.NullString
		err := q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE type=? AND name=? AND tbl_name=?`, obj.kind, obj.name, obj.table).Scan(&ddl)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if !ddl.Valid || inboxDefinition(ddl.String) != inboxDefinition(obj.sql) {
			return core.Fail("storage_unavailable", "Stored inbox outbox state is inconsistent with recipient receipts or its schema.", 500)
		}
	}
	var bad bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox_messages m WHERE m.outbox_state IS NOT `+outboxExpectedFromReceipt+`)`).Scan(&bad); err != nil {
		return err
	}
	if bad {
		return core.Fail("storage_unavailable", "Stored inbox outbox state is inconsistent with recipient receipts or its schema.", 500)
	}
	return nil
}

// Each retained payload remains within the event producer's byte bound.
// Read one row at a time, including recipient-less legacy audit records;
// these need not have replay fields but still require unambiguous JSON.
func validateRetainedInboxEventJSON(ctx context.Context, q queryer, boundary core.AssignmentEventBoundary) error {
	// SQLite BLOB length uses the database encoding. A UTF-16 database can
	// use twice the bytes of the UTF-8 JSON accepted by the producer.
	rows, err := q.QueryContext(ctx, `SELECT event_type,typeof(revision)='integer' AND revision>0,CASE WHEN typeof(sequence)='integer' AND sequence>0 THEN sequence ELSE 0 END,CASE WHEN octet_length(payload_json)<=?*octet_length('a') THEN payload_json END,
 CASE WHEN octet_length(payload_json)<=?*octet_length('a') AND json_valid(payload_json) THEN json_extract(payload_json,'$.recipient_worker_id') IS NOT NULL ELSE 0 END,
 CASE WHEN length(CAST(actor_id AS BLOB))<=256 THEN actor_id ELSE '' END,
 CASE WHEN length(CAST(resource_id AS BLOB))<=256 THEN resource_id ELSE '' END,
 CASE WHEN length(CAST(created_at AS BLOB))<=64 THEN created_at ELSE '' END,
 CASE WHEN length(CAST(created_at AS BLOB))<=64 THEN julianday(created_at) IS NOT NULL ELSE 0 END,
 CASE WHEN event_type='inbox.resync' THEN EXISTS(
     SELECT 1 FROM workers w WHERE w.project_id=e.project_id AND w.id=e.resource_id
 ) ELSE 0 END
 FROM events e WHERE event_type IN ('message.sent','message.seen','message.acknowledged','job.assigned','job.unassigned','inbox.resync')`, core.MaxEventPayloadBytes, core.MaxEventPayloadBytes)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var eventType, payload, actor, resource, timestamp string
		var sequence int64
		var revisionValid, replayable, sqliteTimestamp, markerWorkerExists bool
		if err := rows.Scan(&eventType, &revisionValid, &sequence, &payload, &replayable, &actor, &resource, &timestamp, &sqliteTimestamp, &markerWorkerExists); err != nil {
			return err
		}
		if len(payload) > core.MaxEventPayloadBytes {
			return strictjson.ErrSyntax
		}
		object := strings.TrimSpace(payload)
		if len(object) == 0 || object[0] != '{' {
			return strictjson.ErrSyntax
		}
		if err := strictjson.Validate([]byte(payload)); err != nil {
			return err
		}
		if eventType == "inbox.resync" {
			var marker struct {
				Recipient string `json:"recipient_worker_id"`
			}
			// Unlike historical recipient-less audit rows, the only
			// supported resync producer always names a worker in this
			// project. Its retained identity remains valid after retirement.
			if !revisionValid || !replayable || strictjson.Decode([]byte(payload), &marker) != nil ||
				!validReplayActor(marker.Recipient) || marker.Recipient != resource || !markerWorkerExists {
				return strictjson.ErrSyntax
			}
		}
		if eventType == "job.assigned" || eventType == "job.unassigned" {
			var assignment map[string]json.RawMessage
			if !revisionValid || json.Unmarshal([]byte(payload), &assignment) != nil {
				return strictjson.ErrSyntax
			}
			// The recipient is an exact retained owner, not a replay
			// selector. The shared JSON envelope bounds its size; the
			// history check verifies the exact project and owner transition.
			var recipient string
			if json.Unmarshal(assignment["recipient_worker_id"], &recipient) != nil || recipient == "" {
				return strictjson.ErrSyntax
			}
			if _, present := assignment["origin_kind"]; present {
				return strictjson.ErrSyntax
			}
			if raw, present := assignment["sender_worker_id"]; present {
				var sender string
				// Native sender attribution is checked against its exact
				// project-scoped witness in validateRetainedAssignmentHistory.
				// Unwitnessed legacy sender values keep the old grammar.
				if json.Unmarshal(raw, &sender) != nil || (!boundary.PostCutover(sequence) && !validReplayActor(sender)) || sender == recipient {
					return strictjson.ErrSyntax
				}
			}
		}
		if replayable {
			// Replay expiration uses SQLite's julianday; a valid Go
			// timestamp alone does not guarantee SQL can expire the event.
			if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil || sequence == 0 || !sqliteTimestamp || !validReplayActor(actor) || !validReplayActor(resource) {
				return strictjson.ErrSyntax
			}
		}
	}
	return rows.Err()
}

func validReplayActor(value string) bool { return core.ValidMessageReplayID(value) }
