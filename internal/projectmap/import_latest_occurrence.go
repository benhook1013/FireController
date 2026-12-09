package projectmap

import (
	"context"
	"database/sql"
	"errors"
)

// ImportLatestOccurrenceSchemaSQL defines the v12 witness derived from
// canonical source history, independently of live mappings and approvals.
func ImportLatestOccurrenceSchemaSQL() string {
	return `CREATE TABLE project_map_import_latest_occurrences (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 source_revision INTEGER NOT NULL CHECK(typeof(source_revision)='integer' AND source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision) ON DELETE CASCADE
 );`
}

// ImportLatestOccurrenceSourceRevisionIndexSchemaSQL defines the bounded
// source revision seek used to detect retained evidence ahead of a source head.
func ImportLatestOccurrenceSourceRevisionIndexSchemaSQL() string {
	return `CREATE INDEX project_map_import_latest_occurrence_source_revision ON project_map_import_latest_occurrences(project_id,source_key,source_revision)`
}

func readImportLatestOccurrence(ctx context.Context, q importIdentityReader, project, source, item string) (int64, bool, error) {
	var revision sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN typeof(source_revision)='integer' AND source_revision>=1 THEN source_revision END
 FROM project_map_import_latest_occurrences WHERE project_id=? AND source_key=? AND item_key=?`, project, source, item).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !revision.Valid {
		return 0, false, unavailable()
	}
	return revision.Int64, true, nil
}

// The new owning history row must already exist in the same transaction.
// A fresh key must not already have a witness; existing keys advance only from
// the exact prior source revision proved by the planner or canonical seed.
func advanceImportLatestOccurrence(ctx context.Context, q importApprovalWriter, project, source, item string, prior, next int64) error {
	if prior < 0 || next <= prior {
		return unavailable()
	}
	var result sql.Result
	var err error
	if prior == 0 {
		result, err = q.ExecContext(ctx, `INSERT INTO project_map_import_latest_occurrences
 (project_id,source_key,item_key,source_revision) VALUES(?,?,?,?)
 ON CONFLICT(project_id,source_key,item_key) DO NOTHING`, project, source, item, next)
	} else {
		result, err = q.ExecContext(ctx, `UPDATE project_map_import_latest_occurrences SET source_revision=?
 WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=?`, next, project, source, item, prior)
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return unavailable()
	}
	return nil
}
