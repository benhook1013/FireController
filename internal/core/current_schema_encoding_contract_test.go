package core

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCurrentSchemaKeepsInBudgetUTF16CatalogDefinitions(t *testing.T) {
	for _, encoding := range []string{"UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "private")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "firecontroller.sqlite")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			uri := databaseURL(path)
			db, err := sql.Open("sqlite", uri.String())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.ExecContext(ctx, "PRAGMA encoding='"+encoding+"'; CREATE TABLE fixture_encoding(x); DROP TABLE fixture_encoding"); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if err = db.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			comment := "/*" + strings.Repeat("雪", 6000) + "*/"
			definitions := make(map[string]string, 5)
			for _, table := range []struct{ name, ddl string }{
				{"grants", projectManageGrantsTableV1},
				{"receipts", receiptCurrentTable},
			} {
				formatted := strings.Replace(table.ddl, "(", "("+comment, 1)
				if _, err = store.DB().ExecContext(ctx, "DROP TABLE "+table.name+"; "+formatted); err != nil {
					t.Fatal(err)
				}
				var stored int
				var definition string
				if err = store.DB().QueryRowContext(ctx, `SELECT length(CAST(sql AS BLOB)),sql FROM sqlite_schema WHERE name=?`, table.name).Scan(&stored, &definition); err != nil ||
					definition != formatted || stored > 16384 || len(definition) <= 16384 {
					t.Fatal("fixture does not distinguish stored/decoded bounds", table.name, stored, len(definition), err)
				}
				definitions[table.name] = definition
			}
			for _, collation := range []string{"binary", "nocase", "rtrim"} {
				name := "receipt_lookup_" + collation
				ddl := "CREATE INDEX " + name + " ON receipts(created_at COLLATE " + collation + ")"
				if _, err := store.DB().ExecContext(ctx, ddl); err != nil {
					t.Fatal(err)
				}
				definitions[name] = ddl
			}
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(ctx, dir)
			if err != nil {
				t.Fatal("current startup refused in-budget SQLite definitions", err)
			}
			defer reopened.Close()
			for name, want := range definitions {
				var got string
				if err := reopened.DB().QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE name=?`, name).Scan(&got); err != nil || got != want {
					t.Fatalf("startup did not preserve the exact definition of %s: %v", name, err)
				}
			}
			if err = ValidateProjectGrantsDefinition(ctx, reopened.DB(), true); err != nil {
				t.Fatal(err)
			}
			if err = ValidateRetainedReceiptSchema(ctx, reopened.DB(), schemaVersion); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetainedProjectBareColumnByteCountsKeepOrdinaryUTF16Chunks(t *testing.T) {
	for _, encoding := range []string{"UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			ctx := t.Context()
			uri := databaseURL(filepath.Join(t.TempDir(), "handles.sqlite"))
			db, err := sql.Open("sqlite", uri.String())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err = db.ExecContext(ctx, "PRAGMA encoding='"+encoding+"'; CREATE TABLE projects(id TEXT PRIMARY KEY,name TEXT)"); err != nil {
				t.Fatal(err)
			}
			name := "One" + strings.Repeat(" ", 2044) + "雪🔥 Branch"
			if _, err = db.ExecContext(ctx, `INSERT INTO projects VALUES('retained',?)`, name); err != nil {
				t.Fatal(err)
			}
			var stored, metadata int
			if err = db.QueryRowContext(ctx, `SELECT length(CAST(name AS BLOB)),octet_length(name) FROM projects`).Scan(&stored, &metadata); err != nil || stored != metadata || stored <= projectHandleChunkBytes {
				t.Fatal("fixture did not exercise equivalent wide byte counts", stored, metadata, err)
			}
			verifyProjectHandleChunkParity(t, db, encoding)
			order := retainedProjectByteOrder(encoding)
			if valid, err := validateRetainedUTF16ProjectIDs(ctx, db, order); err != nil || !valid {
				t.Fatal("ordinary current project validation failed", valid, err)
			}
		})
	}
}
