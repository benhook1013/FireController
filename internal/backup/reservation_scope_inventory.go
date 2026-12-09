package backup

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// A schema reader's original error is available to trusted callers through
// errors.Is/As, but its text must not escape the public backup classification.
type schemaInventoryReadFailure struct {
	classification error
	cause          error
}

func (e *schemaInventoryReadFailure) Error() string { return e.classification.Error() }
func (e *schemaInventoryReadFailure) Unwrap() []error {
	return []error{e.classification, e.cause}
}

func classifySchemaInventoryRead(ctx context.Context, cause error) error {
	classification := invalid()
	if ctx != nil && ctx.Err() != nil {
		classification = unavailable()
		if !errors.Is(cause, ctx.Err()) {
			cause = errors.Join(cause, ctx.Err())
		}
	} else if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		classification = unavailable()
	}
	return &schemaInventoryReadFailure{classification: classification, cause: cause}
}

// These guards preserve the reservation policy through backup and inactive
// restore. Uniqueness must remain account-wide for CLI and repository-scoped
// for Hosted, alongside the exact-target and attempt identities.
func validateReservationScopeSchema(ctx context.Context, db sqlReader, version int) error {
	type index struct {
		name, origin string
		partial      int
	}
	rows, err := db.QueryContext(ctx, `SELECT name,origin,partial FROM pragma_index_list('review_execution_reservations') WHERE "unique"=1`)
	if err != nil {
		return classifySchemaInventoryRead(ctx, err)
	}
	var indexes []index
	for rows.Next() {
		var x index
		if err = rows.Scan(&x.name, &x.origin, &x.partial); err != nil {
			rows.Close()
			return classifySchemaInventoryRead(ctx, err)
		}
		indexes = append(indexes, x)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return classifySchemaInventoryRead(ctx, err)
	}
	// Schema twelve drops the one-live-CLI-run account guard.
	if want := 4 - min(1, max(0, version-11)); len(indexes) != want {
		return invalid()
	}
	seen := map[string]bool{}
	for _, x := range indexes {
		var want, identity string
		switch {
		case x.origin == "pk" && x.partial == 0:
			want, identity = "provider repository_id pull_number action_class", "target"
		case x.origin == "u" && x.partial == 0:
			want, identity = "attempt_id", "attempt"
		case x.origin == "c" && x.partial == 1 && x.name == "review_reservations_cli_account" && version < 12:
			want, identity = "provider account action_class", "cli"
		case x.origin == "c" && x.partial == 1 && x.name == "review_reservations_hosted_account_repository":
			want, identity = "provider account repository_id action_class", "hosted"
		default:
			return invalid()
		}
		if seen[identity] {
			return invalid()
		}
		seen[identity] = true
		columns, err := db.QueryContext(ctx, `SELECT name,coll,cid FROM pragma_index_xinfo(?) WHERE key=1 ORDER BY seqno`, x.name)
		if err != nil {
			return classifySchemaInventoryRead(ctx, err)
		}
		var names []string
		for columns.Next() {
			var name, coll sql.NullString
			var cid int
			if err = columns.Scan(&name, &coll, &cid); err != nil {
				columns.Close()
				return classifySchemaInventoryRead(ctx, err)
			}
			if !name.Valid || !coll.Valid || coll.String != "BINARY" || cid < 0 {
				columns.Close()
				return invalid()
			}
			names = append(names, name.String)
		}
		err = columns.Err()
		columns.Close()
		if err != nil {
			return classifySchemaInventoryRead(ctx, err)
		}
		if strings.Join(names, " ") != want {
			return invalid()
		}
		if x.partial == 1 {
			var definition sql.NullString
			if err = db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql END FROM sqlite_schema WHERE type='index' AND name=? AND tbl_name='review_execution_reservations'`, x.name).Scan(&definition); err != nil {
				return classifySchemaInventoryRead(ctx, err)
			}
			expected := "CREATE UNIQUE INDEX " + x.name + " ON review_execution_reservations(" + strings.ReplaceAll(want, " ", ",") + ") WHERE action_class='" + identity + "'"
			if version >= 11 && identity == "cli" {
				expected += " AND execution_ended_at=''"
			}
			if !definition.Valid || strings.Join(strings.Fields(definition.String), " ") != expected {
				return invalid()
			}
		}
	}
	if version >= 11 {
		var typ, def string
		var required int
		if err := db.QueryRowContext(ctx, `SELECT type,"notnull",dflt_value FROM pragma_table_info('review_execution_reservations') WHERE name='execution_ended_at'`).Scan(&typ, &required, &def); err != nil {
			return classifySchemaInventoryRead(ctx, err)
		}
		if typ != "TEXT" || required != 1 || def != "''" {
			return invalid()
		}
		rows, err := db.QueryContext(ctx, `SELECT CASE WHEN length(CAST(r.execution_ended_at AS BLOB))<=64 THEN r.execution_ended_at END,r.action_class,a.state FROM review_execution_reservations r JOIN review_execution_attempts a ON a.id=r.attempt_id WHERE r.execution_ended_at<>''`)
		if err != nil {
			return classifySchemaInventoryRead(ctx, err)
		}
		defer rows.Close()
		for rows.Next() {
			var at, channel, state string
			if err := rows.Scan(&at, &channel, &state); err != nil {
				return classifySchemaInventoryRead(ctx, err)
			}
			if channel != "cli" || (state != "active" && state != "uncertain") {
				return invalid()
			}
			if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
				return invalid()
			}
		}
		if err := rows.Err(); err != nil {
			return classifySchemaInventoryRead(ctx, err)
		}
	}
	return nil
}

// Schema nine replaces the one-attempt-per-operation table constraint with
// historical attempts and a partial guard for live work. Both indexes must
// survive backup and inactive restore, even when existing rows are consistent.
func validateAttemptIndexSchema(ctx context.Context, db sqlReader) error {
	readError := func() error {
		if checkContext(ctx) != nil {
			return unavailable()
		}
		return invalid()
	}
	var uniqueCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_index_list('review_execution_attempts') WHERE "unique"=1`).Scan(&uniqueCount); err != nil {
		return readError()
	}
	// Schema nine has only the primary key on id and the partial live-operation
	// guard. A leftover operation_id UNIQUE constraint would still prevent
	// historical attempts even when both named indexes below are canonical.
	if uniqueCount != 2 {
		return invalid()
	}
	// A rowid INTEGER primary key has no unique index of its own, so a
	// leftover operation UNIQUE constraint can otherwise impersonate the
	// expected count. Require the canonical text identity and its actual PK
	// index, not merely two arbitrary unique indexes.
	var identityColumns, primaryColumns int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE name='id' AND type='TEXT' AND pk=1),count(*) FILTER (WHERE pk>0) FROM pragma_table_info('review_execution_attempts')`).Scan(&identityColumns, &primaryColumns); err != nil {
		return readError()
	}
	if identityColumns != 1 || primaryColumns != 1 {
		return invalid()
	}
	var primaryIndex string
	if err := db.QueryRowContext(ctx, `SELECT name FROM pragma_index_list('review_execution_attempts') WHERE origin='pk' AND "unique"=1 AND partial=0`).Scan(&primaryIndex); err != nil {
		return readError()
	}
	var keyColumns, canonicalKeys int
	if err := db.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE name='id' AND coll='BINARY' AND cid>=0) FROM pragma_index_xinfo(?) WHERE key=1`, primaryIndex).Scan(&keyColumns, &canonicalKeys); err != nil {
		return readError()
	}
	if keyColumns != 1 || canonicalKeys != 1 {
		return invalid()
	}
	for _, index := range []struct {
		name, definition string
		unique, partial  int
	}{
		{"review_attempts_operation", "CREATE INDEX review_attempts_operation ON review_execution_attempts(operation_id,id)", 0, 0},
		{"review_attempts_live_operation", "CREATE UNIQUE INDEX review_attempts_live_operation ON review_execution_attempts(operation_id) WHERE state IN ('preparing','posting','active','uncertain')", 1, 1},
	} {
		var origin string
		var unique, partial int
		if err := db.QueryRowContext(ctx, `SELECT origin,"unique",partial FROM pragma_index_list('review_execution_attempts') WHERE name=?`, index.name).Scan(&origin, &unique, &partial); err != nil {
			return readError()
		}
		if origin != "c" || unique != index.unique || partial != index.partial {
			return invalid()
		}
		var definition sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(sql AS BLOB))<=4096 THEN sql END FROM sqlite_schema WHERE type='index' AND name=? AND tbl_name='review_execution_attempts'`, index.name).Scan(&definition); err != nil {
			return readError()
		}
		// As with the reservation guards, require the canonical definition. This
		// also rejects changed column order, expressions, collations or predicates.
		if !definition.Valid || strings.Join(strings.Fields(definition.String), " ") != index.definition {
			return invalid()
		}
	}
	return nil
}
