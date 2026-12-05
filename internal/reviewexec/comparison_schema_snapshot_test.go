package reviewexec

import (
	"context"
	"database/sql"
	"testing"
)

type comparisonSnapshotQuery struct {
	db    *sql.DB
	calls int
}

func (q *comparisonSnapshotQuery) QueryRowContext(ctx context.Context, sql string, args ...any) *sql.Row {
	q.calls++
	return q.db.QueryRowContext(ctx, sql, args...)
}

func TestRetainedComparisonSchemaUsesOneSnapshotStatement(t *testing.T) {
	f := newAttemptFixture(t)
	q := &comparisonSnapshotQuery{db: f.store.DB()}
	installed, err := retainedComparisonSchema(t.Context(), q)
	if err != nil || !installed || q.calls != 1 {
		t.Fatalf("schema facts not one snapshot: %v %v %d", installed, err, q.calls)
	}
	admissionSQL(t, f, `DELETE FROM metadata WHERE key='schema:review_comparison'`)
	q.calls = 0
	_, err = retainedComparisonSchema(t.Context(), q)
	attemptCode(t, err, "schema_invalid")
	if q.calls != 1 {
		t.Fatalf("damaged schema used %d snapshots", q.calls)
	}
}
