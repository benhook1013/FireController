package projectmap

import (
	"context"
	"database/sql"
	"errors"
)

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

func recordImportApprovalHistory(ctx context.Context, q importApprovalWriter, project, source string, m ImportMapping) error {
	_, err := q.ExecContext(ctx, `INSERT INTO project_map_import_approval_history(project_id,source_key,item_key,source_revision,entry_id,entry_revision) VALUES(?,?,?,?,?,?)`, project, source, m.SourceKey, m.SourceRevision, m.EntryID, m.EntryRevision)
	return err
}

func readImportApprovalHistory(ctx context.Context, q importIdentityReader, project, source, key string, revision int64) (ImportMapping, bool, error) {
	m := ImportMapping{SourceKey: key}
	var err error
	if revision == 0 {
		err = q.QueryRowContext(ctx, `SELECT entry_id,entry_revision,source_revision FROM project_map_import_approval_history WHERE project_id=? AND source_key=? AND item_key=? ORDER BY source_revision DESC LIMIT 1`, project, source, key).Scan(&m.EntryID, &m.EntryRevision, &m.SourceRevision)
	} else {
		err = q.QueryRowContext(ctx, `SELECT entry_id,entry_revision,source_revision FROM project_map_import_approval_history WHERE project_id=? AND source_key=? AND item_key=? AND source_revision=?`, project, source, key, revision).Scan(&m.EntryID, &m.EntryRevision, &m.SourceRevision)
	}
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
