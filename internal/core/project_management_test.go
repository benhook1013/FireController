package core

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestProjectManagementScopeCannotEscapeOrSurviveDowngrade(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, q := range []string{
		`INSERT INTO projects VALUES('one','One',1,'owner/one'),('two','Two',2,'owner/two')`,
		`INSERT INTO credentials VALUES('manager','principal-manager','` + tokenHash("synthetic-project-manager") + `',0,0)`,
		`INSERT INTO grants(credential_id,project_id,can_read,can_write,can_manage) VALUES('manager','one',1,1,1),('manager','two',1,1,0)`,
	} {
		if _, err := s.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest("POST", "/owned-operation", nil)
	r.SetPathValue("project_id", "one")
	r.Header.Set("Authorization", "Bearer synthetic-project-manager")
	managed, err := s.AdminScope(r)
	if err != nil || !managed.Administrative() {
		t.Fatalf("own management scope: %v", err)
	}
	ordinary, err := s.Scope(r, "write")
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"two", ""} {
		r.SetPathValue("project_id", project)
		if _, err := s.AdminScope(r); err == nil {
			t.Fatal("manager gained another project's or instance administration")
		}
	}
	mutation := Mutation{Operation: "test.project.manage", Target: "settings", Key: "original-key", Request: struct{}{}}
	_, err = s.Mutate(ctx, managed, mutation, func(context.Context, *sql.Tx) (any, error) { return map[string]string{"outcome": "saved"}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE grants SET can_manage=0 WHERE credential_id='manager' AND project_id='one'`); err != nil {
		t.Fatal(err)
	}
	called := false
	err = s.Read(ctx, managed, func(context.Context, *sql.Tx) error { called = true; return nil })
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "forbidden" || called {
		t.Fatal("management read survived downgrade", err)
	}
	if _, _, err := s.Replay(ctx, managed, mutation); !errors.As(err, &failure) || failure.Code != "forbidden" {
		t.Fatal("management receipt leaked after downgrade", err)
	}
	if _, err := s.Mutate(ctx, managed, mutation, func(context.Context, *sql.Tx) (any, error) { called = true; return nil, nil }); !errors.As(err, &failure) || failure.Code != "forbidden" || called {
		t.Fatal("management mutation survived downgrade", err)
	}
	if err := s.Read(ctx, ordinary, func(context.Context, *sql.Tx) error { return nil }); err != nil {
		t.Fatal("ordinary read/write grant changed", err)
	}
	copy := ordinary
	copy.ProjectID = "two"
	copy.admin = true
	if err := s.Read(ctx, copy, func(context.Context, *sql.Tx) error { return nil }); !errors.As(err, &failure) || failure.Code != "forbidden" {
		t.Fatal("copied project scope escaped management boundary", err)
	}
}

func TestProjectManagementMigrationPreservesExistingGrantsWithoutElevation(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO projects VALUES('one','One',1,'owner/one')`,
		`INSERT INTO credentials VALUES('writer','principal-writer','` + tokenHash("synthetic-writer") + `',0,0)`,
		`INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('writer','one',1,1)`,
		`DELETE FROM metadata WHERE key='schema:project_management'`,
		`ALTER TABLE grants DROP COLUMN can_manage`,
	} {
		if _, err = s.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var read, write, manage int
	if err = s.DB().QueryRow(`SELECT can_read,can_write,can_manage FROM grants WHERE credential_id='writer'`).Scan(&read, &write, &manage); err != nil || read != 1 || write != 1 || manage != 0 {
		t.Fatal("existing writer changed or elevated", err)
	}
	if _, err = s.DB().Exec(`UPDATE grants SET can_read=0,can_manage=1 WHERE credential_id='writer'`); err == nil {
		t.Fatal("management without read/write was stored")
	}
}

func TestAdministrationMigrationChecksBothVersionsBeforeChangingSchema(t *testing.T) {
	for _, first := range []string{"project_management", "worker_retirements"} {
		t.Run(first, func(t *testing.T) {
			s, err := Open(t.Context(), filepath.Join(t.TempDir(), "private"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			other, drop, table, ensure := "worker_retirements", "ALTER TABLE grants DROP COLUMN can_manage", "grants", s.ensureProjectManagement
			if first == "worker_retirements" {
				other, drop, table, ensure = "project_management", "DROP TABLE worker_retirements", "worker_retirements", s.ensureWorkerRetirements
			}
			if _, err := s.DB().Exec("DELETE FROM metadata WHERE key=?;"+drop, "schema:"+first); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB().Exec("UPDATE metadata SET value='2' WHERE key=?", "schema:"+other); err != nil {
				t.Fatal(err)
			}
			count := func() int {
				t.Helper()
				var n int
				query := "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?"
				if first == "project_management" {
					query = "SELECT count(*) FROM pragma_table_info(?) WHERE name='can_manage'"
				}
				if err := s.DB().QueryRow(query, table).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if count() != 0 {
				t.Fatal("fixture already has target schema")
			}
			browserCoreCode(t, ensure(t.Context()), "schema_unsupported")
			var versionRows int
			if err := s.DB().QueryRow("SELECT count(*) FROM metadata WHERE key=?", "schema:"+first).Scan(&versionRows); err != nil || versionRows != 0 || count() != 0 {
				t.Fatalf("refusal changed the target schema or metadata: rows=%d err=%v", versionRows, err)
			}
		})
	}
}

func TestCurrentAdministrationMigrationStillChecksCompanionVersion(t *testing.T) {
	for _, target := range []string{"project_management", "worker_retirements"} {
		t.Run(target, func(t *testing.T) {
			s, err := Open(t.Context(), filepath.Join(t.TempDir(), "private"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			companion, ensure := "worker_retirements", s.ensureProjectManagement
			if target == "worker_retirements" {
				companion, ensure = "project_management", s.ensureWorkerRetirements
			}
			if _, err := s.DB().Exec("UPDATE metadata SET value='2' WHERE key=?", "schema:"+companion); err != nil {
				t.Fatal(err)
			}
			browserCoreCode(t, ensure(t.Context()), "schema_unsupported")
		})
	}
}

func TestAdministrationStartupRejectsMissingRetirementTableAtCurrentVersion(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("DROP TABLE worker_retirements"); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), dir)
	if reopened != nil {
		reopened.Close()
	}
	browserCoreCode(t, err, "schema_invalid")
}

func TestAdministrationStartupRejectsIncompatibleStampedGrants(t *testing.T) {
	for _, tt := range []struct {
		name, addColumn string
	}{
		{name: "missing column"},
		{name: "wrong type", addColumn: "can_manage TEXT NOT NULL DEFAULT 'invalid'"},
		{name: "wrong default", addColumn: "can_manage INTEGER NOT NULL DEFAULT 1"},
		{name: "missing constraint", addColumn: "can_manage INTEGER NOT NULL DEFAULT 0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertStartupRejectsStampedGrants(t, tt.addColumn)
		})
	}
}

func assertStartupRejectsStampedGrants(t *testing.T, addColumn string) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	store, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`DROP TABLE worker_retirements`,
		`DELETE FROM metadata WHERE key='schema:worker_retirements'`,
		`ALTER TABLE grants DROP COLUMN can_manage`,
	} {
		if _, err := store.DB().ExecContext(ctx, statement); err != nil {
			_ = store.Close()
			t.Fatalf("prepare malformed retained layout: %s: %v", statement, err)
		}
	}
	if addColumn != "" {
		if _, err := store.DB().ExecContext(ctx, "ALTER TABLE grants ADD COLUMN "+addColumn); err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, dir)
	if reopened != nil {
		reopened.Close()
	}
	browserCoreCode(t, err, "schema_invalid")
	db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM sqlite_schema WHERE name='worker_retirements') +
		(SELECT count(*) FROM metadata WHERE key='schema:worker_retirements')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("companion migration advanced after schema refusal: count=%d, err=%v", count, err)
	}
}

func TestAdministrationStartupRefusalLeavesLegacyBaseUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name, change, code string
	}{
		{"newer retirements", "UPDATE metadata SET value='2' WHERE key='schema:worker_retirements'", "schema_unsupported"},
		{"missing stamped retirement table", "DROP TABLE worker_retirements", "schema_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			ctx := t.Context()
			store, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range []string{
				"ALTER TABLE receipts DROP COLUMN created_at",
				"DROP TABLE connector_credentials",
				"PRAGMA user_version=2",
				tc.change,
			} {
				if _, err := store.DB().ExecContext(ctx, statement); err != nil {
					_ = store.Close()
					t.Fatalf("prepare predecessor: %s: %v", statement, err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(ctx, dir)
			if reopened != nil {
				_ = reopened.Close()
			}
			browserCoreCode(t, err, tc.code)

			db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var version, upgradedObjects int
			if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT
       (SELECT count(*) FROM pragma_table_info('receipts') WHERE name='created_at') +
       (SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='connector_credentials')`).Scan(&upgradedObjects); err != nil {
				t.Fatal(err)
			}
			if version != 2 || upgradedObjects != 0 {
				t.Fatalf("refused open changed the base schema: version=%d upgrade objects=%d", version, upgradedObjects)
			}
		})
	}
}
