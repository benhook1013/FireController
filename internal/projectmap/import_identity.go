package projectmap

import (
	"context"
	"database/sql"
	"errors"
)

const insertImportIdentity = `INSERT INTO project_map_import_identities(project_id,source_key,item_key,entry_id) VALUES(?,?,?,?)`

type importIdentityReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readImportIdentity(ctx context.Context, q importIdentityReader, project, source, key string) (string, bool, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT entry_id FROM project_map_import_identities WHERE project_id=? AND source_key=? AND item_key=?`, project, source, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !entryID.MatchString(id) {
		return "", false, unavailable()
	}
	return id, true, nil
}

const insertImportMembership = `INSERT INTO project_map_import_membership(project_id,source_key,item_key,entry_id,source_revision) VALUES(?,?,?,?,?)`

func readImportMembership(ctx context.Context, q importIdentityReader, project, source, key string) (string, int64, bool, error) {
	var id string
	var revision int64
	err := q.QueryRowContext(ctx, `SELECT entry_id,source_revision FROM project_map_import_membership WHERE project_id=? AND source_key=? AND item_key=?`, project, source, key).Scan(&id, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	if !entryID.MatchString(id) || revision < 1 {
		return "", 0, false, unavailable()
	}
	return id, revision, true, nil
}
