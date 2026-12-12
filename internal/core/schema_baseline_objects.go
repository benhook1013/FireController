package core

import (
	"context"
	"database/sql"
	"maps"
	"sync"
)

// SchemaObject is one row of sqlite_schema, without its storage page.
type SchemaObject struct {
	Type, Name, Table string
	SQL               sql.NullString
}

var baselineObjects = sync.OnceValues(func() (map[string]SchemaObject, error) {
	db, err := sql.Open("sqlite", "file:baseline?mode=memory")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if _, err = db.ExecContext(ctx, "PRAGMA auto_vacuum=INCREMENTAL"); err != nil {
		return nil, err
	}
	for _, statement := range baselineSchema {
		if _, err = db.ExecContext(ctx, statement); err != nil {
			return nil, err
		}
	}
	return ReadSchemaObjects(ctx, db)
})

// ReadSchemaObjects returns every schema object of a database by name.
func ReadSchemaObjects(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (map[string]SchemaObject, error) {
	rows, err := q.QueryContext(ctx, `SELECT type,name,tbl_name,sql FROM sqlite_schema LIMIT 4097`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	objects := map[string]SchemaObject{}
	for rows.Next() {
		var o SchemaObject
		if err = rows.Scan(&o.Type, &o.Name, &o.Table, &o.SQL); err != nil {
			return nil, err
		}
		objects[o.Name] = o
	}
	return objects, rows.Err()
}

// RestoreHistorySchema is the one table added after creation: a restore
// creates it to keep the chain of instances it replaced.
const RestoreHistorySchema = `CREATE TABLE restore_history(instance_id TEXT PRIMARY KEY,body_json TEXT NOT NULL)`

// RestoreHistoryDomain is the schema domain a restore stamps with its table.
const RestoreHistoryDomain = "recovery_history"

// MatchesBaselineSchema reports whether a database has exactly the schema a
// new database gets: every table, index, view and trigger, with the same SQL.
// A restored database also has restore_history, exactly as created.
func MatchesBaselineSchema(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (bool, error) {
	want, err := baselineObjects()
	if err != nil {
		return false, err
	}
	got, err := ReadSchemaObjects(ctx, q)
	if err != nil {
		return false, err
	}
	if history, ok := got["restore_history"]; ok {
		if history.Type != "table" || history.SQL.String != RestoreHistorySchema {
			return false, nil
		}
		delete(got, "restore_history")
		delete(got, "sqlite_autoindex_restore_history_1")
	}
	return maps.Equal(want, got), nil
}

// BaselineDomainVersions returns the schema version each storage domain has.
func BaselineDomainVersions() map[string]int {
	return maps.Clone(baselineDomainVersions)
}
