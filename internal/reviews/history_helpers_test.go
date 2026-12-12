package reviews

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// SQL and data fingerprints use actual persisted rows, not a reconstructed
// response. Comparing them on failure catches partially renamed/dropped tables,
// metadata advancement, data cascades and leaked temporary assertion objects.
func historyMigrationDatabaseDigest(t *testing.T, f *apiFixture) [32]byte {
	t.Helper()
	h := sha256.New()
	rows, err := f.store.DB().QueryContext(t.Context(), `SELECT type,name,tbl_name,sql FROM sqlite_schema ORDER BY type,name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var kind, name, table string
		var ddl sql.NullString
		if err := rows.Scan(&kind, &name, &table, &ddl); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		encoded, _ := json.Marshal([]any{kind, name, table, ddl})
		h.Write(encoded)
		if kind == "table" && !strings.HasPrefix(name, "sqlite_") {
			tables = append(tables, name)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(tables)
	for _, table := range tables {
		rows, err := f.store.DB().QueryContext(t.Context(), `SELECT * FROM "`+table+`"`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		h.Write([]byte(table))
		for rows.Next() {
			values, targets := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				targets[i] = &values[i]
			}
			if err := rows.Scan(targets...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			encoded, err := json.Marshal(values)
			if err != nil {
				rows.Close()
				t.Fatal(err)
			}
			h.Write(encoded)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	var digest [32]byte
	copy(digest[:], h.Sum(nil))
	return digest
}
