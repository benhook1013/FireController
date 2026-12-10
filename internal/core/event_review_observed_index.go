package core

import (
	"context"
	"database/sql"
)

const eventReviewObservedIndexDomain = "event_review_observed_index"

// EventReviewObservedIndexSchemaVersion is the current review-observed index domain.
const EventReviewObservedIndexSchemaVersion = 1

// EventReviewObservedIndexName is the reserved physical review-observed index.
const EventReviewObservedIndexName = "events_review_observed_snapshot"

const eventReviewObservedIndexSchemaSQL = `CREATE INDEX ` + EventReviewObservedIndexName + ` ON events(project_id,resource_id,revision) WHERE event_type='review.observed'`

func (s *Store) ensureEventReviewObservedIndex(ctx context.Context) error {
	return s.EnsureSchemaWithCompatibility(ctx, eventReviewObservedIndexDomain,
		[][]string{{eventReviewObservedIndexSchemaSQL}},
		func(ctx context.Context, conn *sql.Conn, version int) error {
			return ValidateEventReviewObservedIndex(ctx, conn, version == EventReviewObservedIndexSchemaVersion)
		},
		func(ctx context.Context, conn *sql.Conn) error {
			return ValidateEventReviewObservedIndex(ctx, conn, true)
		})
}

// ValidateEventReviewObservedIndex checks the exact stamped owner and definition.
// Before installation the reserved SQLite name must be unused.
func ValidateEventReviewObservedIndex(ctx context.Context, q workerSchemaReader, required bool) error {
	var names, exact int
	err := q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(CASE
		WHEN type='index' AND name=? AND tbl_name='events'
		AND octet_length(sql)<=16384 AND sql=? THEN 1 ELSE 0 END),0)
		FROM sqlite_schema WHERE name=? COLLATE NOCASE`,
		EventReviewObservedIndexName, eventReviewObservedIndexSchemaSQL, EventReviewObservedIndexName).Scan(&names, &exact)
	if err != nil {
		return storageError(err)
	}
	if (required && (names != 1 || exact != 1)) || (!required && names != 0) {
		return Fail("schema_invalid", "The review-observed event index layout is invalid.", 500)
	}
	return nil
}
