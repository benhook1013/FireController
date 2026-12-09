package core

import (
	"context"
	"database/sql"
)

const eventMessageSendIndexDomain = "event_message_send_index"

// EventMessageSendIndexSchemaVersion is the current message-send index domain.
const EventMessageSendIndexSchemaVersion = 1

// EventMessageSendIndexName is the reserved physical message-send index.
const EventMessageSendIndexName = "events_message_sent_resource"

const eventMessageSendIndexSchemaSQL = `CREATE INDEX ` + EventMessageSendIndexName + ` ON events(project_id,resource_id) WHERE event_type='message.sent'`

func (s *Store) ensureEventMessageSendIndex(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, eventMessageSendIndexDomain,
		[][]string{{eventMessageSendIndexSchemaSQL}},
		func(ctx context.Context, conn *sql.Conn, version int) error {
			return ValidateEventMessageSendIndex(ctx, conn, version == EventMessageSendIndexSchemaVersion)
		},
		func(ctx context.Context, conn *sql.Conn) error {
			return ValidateEventMessageSendIndex(ctx, conn, true)
		})
}

// ValidateEventMessageSendIndex checks the exact stamped owner and definition.
// Before installation the reserved SQLite name must be unused.
func ValidateEventMessageSendIndex(ctx context.Context, q workerSchemaReader, required bool) error {
	var names, exact int
	err := q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(CASE
		WHEN type='index' AND name=? AND tbl_name='events'
		AND octet_length(sql)<=16384 AND sql=? THEN 1 ELSE 0 END),0)
		FROM sqlite_schema WHERE name=? COLLATE NOCASE`,
		EventMessageSendIndexName, eventMessageSendIndexSchemaSQL, EventMessageSendIndexName).Scan(&names, &exact)
	if err != nil {
		return storageError(err)
	}
	if (required && (names != 1 || exact != 1)) || (!required && names != 0) {
		return Fail("schema_invalid", "The message-send event index layout is invalid.", 500)
	}
	return nil
}
