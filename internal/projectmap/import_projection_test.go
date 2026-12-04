package projectmap

import (
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

var ValidateImportSnapshotForTest = validateImportSnapshot

func TestImportSQLProjectionsDoNotReturnOversizeBodies(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `
CREATE TABLE project_map_import_sources(project_id,source_key,revision,record_json);
CREATE TABLE project_map_import_history(project_id,source_key,revision,actor_id,worker_id,created_at,record_json);
CREATE TABLE project_map_entry_history(project_id,entry_id,revision,state_json,actor_id,created_at);`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key, importBody, entryBody string
		visible                    bool
	}{
		{"boundary", strings.Repeat("x", MaxImportRecordBytes), strings.Repeat("x", maxEntryBytes), true},
		{"oversize", strings.Repeat("界", MaxImportRecordBytes/3+1), strings.Repeat("界", maxEntryBytes/3+1), false},
	} {
		for _, stmt := range []struct{ query, body string }{
			{`INSERT INTO project_map_import_sources VALUES('p',?,1,?)`, tc.importBody},
			{`INSERT INTO project_map_import_history VALUES('p',?,1,'actor','worker','stamp',?)`, tc.importBody},
			{`INSERT INTO project_map_entry_history VALUES('p',?,1,?,'actor','stamp')`, tc.entryBody},
		} {
			if _, err := tx.ExecContext(ctx, stmt.query, tc.key, stmt.body); err != nil {
				t.Fatal(err)
			}
		}
		for _, rev := range []int64{0, 1} {
			var raw sql.NullString
			var rowRevision int64
			var actor, worker, stamp string
			err := importRecordRow(ctx, tx, "p", tc.key, rev).Scan(&rowRevision, &raw, &actor, &worker, &stamp)
			if err != nil || rowRevision != 1 || raw.Valid != tc.visible || (raw.Valid && raw.String != tc.importBody) {
				t.Fatalf("import projection %s revision %d: row=%d visible=%t bytes=%d err=%v", tc.key, rev, rowRevision, raw.Valid, len(raw.String), err)
			}
		}
		var raw sql.NullString
		var actor, created string
		var revision int64
		err := capturedEntryRevisionRow(ctx, tx, "p", tc.key, 1).Scan(&revision, &actor, &created, &raw)
		if err != nil || revision != 1 || actor != "actor" || created != "stamp" || raw.Valid != tc.visible || (raw.Valid && raw.String != tc.entryBody) {
			t.Fatalf("captured entry projection %s: visible=%t bytes=%d err=%v", tc.key, raw.Valid, len(raw.String), err)
		}
	}
}
