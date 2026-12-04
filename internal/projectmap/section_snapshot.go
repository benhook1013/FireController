package projectmap

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// The v3 CHECK and expression index are required for restored section writes
// and bounded editorial reads. Keep their authority with the migration DDL;
// the backup inventory independently validates columns, keys and foreign keys.
func validateSectionSchema(ctx context.Context, tx *sql.Tx) error {
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:project_map'`).Scan(&version); err != nil {
		return err
	}
	if version == "1" || version == "2" {
		return nil
	}
	if version != "3" && version != "4" && version != "5" && version != "6" && version != "7" && version != "8" {
		return unavailable()
	}
	normalize := func(sql string) string {
		return strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(sql), ";")), " ")
	}
	index := editorialLegacyIndexDDL
	if version == "8" {
		index = editorialIndexDDL
	}
	for _, object := range []struct{ name, kind, sql string }{
		{"project_map_entries", "table", mapEntriesSectionDDL()},
		{"project_map_entries_editorial_order", "index", index},
	} {
		var kind, table string
		var definition sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT type,tbl_name,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE name=?`, object.name).Scan(&kind, &table, &definition)
		if errors.Is(err, sql.ErrNoRows) {
			return unavailable()
		}
		if err != nil {
			return err
		}
		if !definition.Valid || kind != object.kind || table != "project_map_entries" || normalize(definition.String) != normalize(object.sql) {
			return unavailable()
		}
	}
	return nil
}
