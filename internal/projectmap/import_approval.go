package projectmap

import (
	"context"
	"database/sql"
	"errors"
)

// ImportApprovalSchemaSQL is the canonical v5 latest approval inventory. It is
// derived independently from the immutable source history, not the mutable
// pointer it protects. Omission from one revision does not erase an approval.
func ImportApprovalSchemaSQL() string {
	return `CREATE TABLE project_map_import_approvals (
 project_id TEXT NOT NULL,
 source_key TEXT NOT NULL,
 item_key TEXT NOT NULL,
 entry_id TEXT NOT NULL,
 entry_revision INTEGER NOT NULL CHECK(entry_revision>=1),
 source_revision INTEGER NOT NULL CHECK(source_revision>=1),
 PRIMARY KEY(project_id,source_key,item_key),
 FOREIGN KEY(project_id,source_key,item_key) REFERENCES project_map_import_identities(project_id,source_key,item_key) ON DELETE CASCADE,
 FOREIGN KEY(project_id,entry_id,entry_revision) REFERENCES project_map_entry_history(project_id,entry_id,revision),
 FOREIGN KEY(project_id,source_key,source_revision) REFERENCES project_map_import_history(project_id,source_key,revision)
 );`
}

func readImportApproval(ctx context.Context, q importIdentityReader, project, source, key string) (ImportMapping, bool, error) {
	m := ImportMapping{SourceKey: key}
	err := q.QueryRowContext(ctx, `SELECT entry_id,entry_revision,source_revision FROM project_map_import_approvals WHERE project_id=? AND source_key=? AND item_key=?`, project, source, key).Scan(&m.EntryID, &m.EntryRevision, &m.SourceRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	if !entryID.MatchString(m.EntryID) || m.EntryRevision < 1 || m.SourceRevision < 1 {
		return m, false, unavailable()
	}
	return m, true, nil
}

type importApprovalWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func advanceImportApproval(ctx context.Context, q importApprovalWriter, project, source string, m ImportMapping) error {
	result, err := q.ExecContext(ctx, `INSERT INTO project_map_import_approvals(project_id,source_key,item_key,entry_id,entry_revision,source_revision) VALUES(?,?,?,?,?,?)
 ON CONFLICT(project_id,source_key,item_key) DO UPDATE SET entry_revision=excluded.entry_revision,source_revision=excluded.source_revision
 WHERE entry_id=excluded.entry_id AND source_revision<excluded.source_revision AND entry_revision<=excluded.entry_revision`, project, source, m.SourceKey, m.EntryID, m.EntryRevision, m.SourceRevision)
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

func verifyImportApprovalBackfill(ctx context.Context, c *sql.Conn) error {
	// Require exact coincidence with both retained indexes after rebuilding
	// from history rather than copying potentially stale live bindings.
	var matches bool
	err := c.QueryRowContext(ctx, `SELECT NOT EXISTS (
 SELECT 1 FROM project_map_import_sources s
 LEFT JOIN project_map_import_history h ON h.project_id=s.project_id AND h.source_key=s.source_key AND h.revision=s.revision
 WHERE h.record_json IS NOT s.record_json OR EXISTS (
 SELECT 1 FROM project_map_import_history newer WHERE newer.project_id=s.project_id AND newer.source_key=s.source_key AND newer.revision>s.revision
 )
 ) AND NOT EXISTS (
 SELECT 1 FROM project_map_import_items i LEFT JOIN project_map_import_approvals a USING(project_id,source_key,item_key)
 WHERE a.entry_id IS NOT i.entry_id OR a.entry_revision IS NOT i.entry_revision OR a.source_revision IS NOT i.source_revision
 ) AND NOT EXISTS (
 SELECT 1 FROM project_map_import_approvals a LEFT JOIN project_map_import_items i USING(project_id,source_key,item_key)
 WHERE i.item_key IS NULL
 ) AND NOT EXISTS (
 SELECT 1 FROM project_map_import_identities i LEFT JOIN project_map_import_approvals a USING(project_id,source_key,item_key)
 WHERE a.entry_id IS NOT i.entry_id
 )`).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		return unavailable()
	}
	return nil
}
