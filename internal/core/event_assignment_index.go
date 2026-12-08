package core

import (
	"context"
	"database/sql"
)

const eventAssignmentIndexDomain = "event_assignment_index"

// EventAssignmentIndexSchemaVersion is the current assignment index domain.
const EventAssignmentIndexSchemaVersion = 1

// EventAssignmentIndexName is the reserved physical assignment index.
const EventAssignmentIndexName = "events_assignment_recipient_sequence"

// EventAssignmentIndexSchemaSQL supplies the canonical shared startup and
// backup definition. Only authorized assignment kinds evaluate the recipient.
func EventAssignmentIndexSchemaSQL() string {
	return `CREATE INDEX ` + EventAssignmentIndexName + ` ON events(project_id,json_extract(payload_json,'$.recipient_worker_id'),sequence) WHERE event_type IN (` + assignmentEventKinds + `)`
}

func (s *Store) ensureEventAssignmentIndex(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, eventAssignmentIndexDomain,
		[][]string{{EventAssignmentIndexSchemaSQL()}},
		func(ctx context.Context, conn *sql.Conn, version int) error {
			return ValidateEventAssignmentIndex(ctx, conn, version == EventAssignmentIndexSchemaVersion)
		},
		func(ctx context.Context, conn *sql.Conn) error {
			return ValidateEventAssignmentIndex(ctx, conn, true)
		})
}

// ValidateEventAssignmentIndex checks the complete owner and definition, not
// merely its presence under a potentially colliding SQLite identifier.
func ValidateEventAssignmentIndex(ctx context.Context, q workerSchemaReader, required bool) error {
	var names, exact int
	err := q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(CASE
		WHEN type='index' AND name=? AND tbl_name='events'
		AND octet_length(sql)<=16384 AND sql=? THEN 1 ELSE 0 END),0)
		FROM sqlite_schema WHERE name=? COLLATE NOCASE`,
		EventAssignmentIndexName, EventAssignmentIndexSchemaSQL(), EventAssignmentIndexName).Scan(&names, &exact)
	if err != nil {
		return storageError(err)
	}
	if (required && (names != 1 || exact != 1)) || (!required && names != 0) {
		return Fail("schema_invalid", "The assignment event index layout is invalid.", 500)
	}
	return nil
}
