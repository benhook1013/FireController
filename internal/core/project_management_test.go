package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
		`INSERT INTO projects VALUES('one','One',1,'owner/one'); INSERT INTO project_handles VALUES('one','one')`,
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

func TestAdministrationRejectsIncompatibleUnstampedGrantsBeforeMigration(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, statement := range []string{
		`DELETE FROM metadata WHERE key='schema:project_management'`,
		`ALTER TABLE grants DROP COLUMN can_manage`,
		`ALTER TABLE grants ADD COLUMN unrelated TEXT`,
	} {
		if _, err := s.DB().Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	browserCoreCode(t, s.ensureProjectManagement(t.Context()), "schema_invalid")
	var stamped, added bool
	if err := s.DB().QueryRow(`SELECT EXISTS(SELECT 1 FROM metadata WHERE key='schema:project_management'),
		EXISTS(SELECT 1 FROM pragma_table_xinfo('grants') WHERE name='can_manage')`).Scan(&stamped, &added); err != nil || stamped || added {
		t.Fatalf("refusal changed retained schema or metadata: stamped=%v added=%v err=%v", stamped, added, err)
	}
}

func TestProjectManagementMigrationChecksActualGrantsDefinitionBeforeCommit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		size      int
		fits      bool
		uppercase bool
	}{
		{"space for column", 16000, true, false},
		{"uppercase table with space for column", 16000, true, true},
		{"no space for column", 16384, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "private")
			s, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			legacy := projectLegacyGrantsTable
			if tc.uppercase {
				legacy = strings.Replace(legacy, "CREATE TABLE grants(", `CREATE TABLE "GRANTS"(`, 1)
			}
			legacy = strings.Replace(legacy, "credential_id TEXT", "credential_id "+strings.Repeat(" ", tc.size-len(legacy))+"TEXT", 1)
			for _, statement := range []string{
				`INSERT INTO projects VALUES('one','One',1,'owner/one'); INSERT INTO project_handles VALUES('one','one')`,
				`INSERT INTO credentials VALUES('writer','principal-writer','` + tokenHash("synthetic-writer") + `',0,0)`,
				`DROP TABLE grants`, legacy,
				`INSERT INTO grants VALUES('writer','one',1,1)`,
				`DELETE FROM metadata WHERE key='schema:project_management'`,
			} {
				if _, err := s.DB().ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			var before string
			if err := s.DB().QueryRowContext(ctx, boundedProjectGrantsDefinition).Scan(&before); err != nil ||
				len(before) != tc.size || (tc.uppercase && !strings.HasPrefix(before, `CREATE TABLE "GRANTS"(`)) || !ProjectGrantsDefinitionMatches(before, false) {
				t.Fatalf("fixture normalization or retained size differs: bytes=%d, err=%v", len(before), err)
			}
			err = s.ensureProjectManagement(ctx)
			if tc.fits {
				if err != nil {
					t.Fatal(err)
				}
				var manage int
				if err := s.DB().QueryRowContext(ctx, `SELECT can_manage FROM grants WHERE credential_id='writer'`).Scan(&manage); err != nil || manage != 0 {
					t.Fatalf("existing writer did not retain default management grant: manage=%d, err=%v", manage, err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := Open(ctx, dir)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				return
			}
			browserCoreCode(t, err, "schema_invalid")
			var after string
			var stamped bool
			var count int
			if err := s.DB().QueryRowContext(ctx, `SELECT
				(SELECT sql FROM sqlite_schema WHERE name='grants' AND type='table'),
				EXISTS(SELECT 1 FROM metadata WHERE key='schema:project_management'),
				(SELECT count(*) FROM grants WHERE credential_id='writer' AND can_read=1 AND can_write=1)`).Scan(&after, &stamped, &count); err != nil ||
				after != before || stamped || count != 1 {
				t.Fatalf("refusal changed the schema, version, or existing grant: stamp=%v, rows=%d, err=%v", stamped, count, err)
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
		{"extra explicit retirement index", "CREATE INDEX unexpected_retirement_index ON worker_retirements(project_id)", "schema_invalid"},
		{"extra retirement trigger", "CREATE TRIGGER unexpected_retirement_trigger AFTER INSERT ON worker_retirements BEGIN SELECT 1; END", "schema_invalid"},
		{"unstamped retirement table", "DELETE FROM metadata WHERE key='schema:worker_retirements'", "schema_invalid"},
		{"unstamped management column", "DELETE FROM metadata WHERE key='schema:project_management'", "schema_invalid"},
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

func TestAdministrationStartupRejectsOversizedLegacyGrantBeforeBaseUpgrade(t *testing.T) {
	for _, tc := range []struct {
		version, bytesPerCharacter int
		encoding                   string
	}{
		{2, 1, "UTF-8"},
		{5, 1, "UTF-8"},
		{5, 2, "UTF-16le"},
		{5, 2, "UTF-16be"},
	} {
		t.Run(fmt.Sprintf("v%d-%s", tc.version, tc.encoding), func(t *testing.T) {
			version := tc.version
			ctx := t.Context()
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "firecontroller.sqlite")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			legacy := strings.Replace(projectLegacyGrantsTable, "credential_id TEXT",
				"credential_id "+strings.Repeat(" ", maxProjectGrantsDefinitionBytes/tc.bytesPerCharacter-len(projectLegacyGrantsTable))+"TEXT", 1)
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			exec := func(statement string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, statement, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("PRAGMA encoding='" + tc.encoding + "'")
			for _, statement := range schema {
				switch statement {
				case workersV6NameIndex:
					continue
				case workersV6Table:
					statement = predecessorWorkerTable
				case projectLegacyGrantsTable:
					statement = legacy
				}
				if version == 2 && strings.HasPrefix(statement, "CREATE TABLE receipts(") {
					statement = strings.Replace(statement, ",created_at TEXT NOT NULL DEFAULT ''", "", 1)
				}
				exec(statement)
			}
			if version == 5 {
				for _, statement := range ConnectorCredentialSchemaSQL() {
					exec(statement)
				}
			}
			exec(`INSERT INTO metadata VALUES('instance_id','fixture-instance'),('signing_key',?)`, strings.Repeat("ab", 32))
			exec(`INSERT INTO projects VALUES('fixture-project','Fixture',1,'owner/fixture')`)
			exec(`INSERT INTO workers VALUES('fixture-project','fixture-worker','Fixture')`)
			exec(`INSERT INTO credentials VALUES('fixture-credential','fixture-principal','fixture-token',0,0)`)
			exec(`INSERT INTO grants VALUES('fixture-credential','fixture-project',1,1)`)
			exec(fmt.Sprintf("PRAGMA user_version=%d", version))
			var before, encoding string
			var actualBytes int
			if err := db.QueryRowContext(ctx, `SELECT sql,length(CAST(sql AS BLOB)),(SELECT encoding FROM pragma_encoding)
				FROM sqlite_schema WHERE name='grants'`).Scan(&before, &actualBytes, &encoding); err != nil ||
				actualBytes != maxProjectGrantsDefinitionBytes || !strings.EqualFold(encoding, tc.encoding) || !ProjectGrantsDefinitionMatches(before, false) {
				t.Fatalf("fixture isn't a recognized legacy grant definition at the byte limit: %v", err)
			}

			s, err := Open(ctx, dir)
			if s != nil {
				_ = s.Close()
			}
			browserCoreCode(t, err, "schema_invalid")
			var afterVersion, timestamps, connectors, newWorkerIndexes, domainObjects, stamps, grants int
			var workerSQL, grantSQL string
			if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&afterVersion); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT
				(SELECT count(*) FROM pragma_table_info('receipts') WHERE name='created_at'),
				(SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='connector_credentials'),
				(SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='workers_project_name'),
				(SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('worker_retirements','project_handles')),
				(SELECT count(*) FROM metadata WHERE key LIKE 'schema:%'),
				(SELECT count(*) FROM grants WHERE credential_id='fixture-credential' AND project_id='fixture-project' AND can_read=1 AND can_write=1),
				(SELECT sql FROM sqlite_schema WHERE name='workers' AND type='table'),
				(SELECT sql FROM sqlite_schema WHERE name='grants' AND type='table')`).
				Scan(&timestamps, &connectors, &newWorkerIndexes, &domainObjects, &stamps, &grants, &workerSQL, &grantSQL); err != nil {
				t.Fatal(err)
			}
			wantBaseObjects := 0
			if version == 5 {
				wantBaseObjects = 1
			}
			if afterVersion != version || timestamps != wantBaseObjects || connectors != wantBaseObjects ||
				newWorkerIndexes != 0 || domainObjects != 0 || stamps != 0 || grants != 1 ||
				workerSQL != predecessorWorkerTable || grantSQL != before {
				t.Fatalf("refused startup changed v%d base schema, administration metadata, or grants: version=%d, timestamps=%d, connectors=%d, new worker indexes=%d, domain objects=%d, stamps=%d, grants=%d",
					version, afterVersion, timestamps, connectors, newWorkerIndexes, domainObjects, stamps, grants)
			}
		})
	}
}

func TestProjectHandleStartupBackfillStableAndIdempotent(t *testing.T) {
	registerCleanup := func(store *Store) {
		t.Cleanup(func() { _ = store.Close() })
	}
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	registerCleanup(s)
	if _, err = s.DB().Exec(`DROP TABLE project_handles; DELETE FROM metadata WHERE key='schema:project_handles';
		INSERT INTO projects(id,name,github_repository_id,repository) VALUES
		('project_a','FireMUD',1,'owner/one'),('project_b','FireController',2,'owner/two'),('project_c','FireMUD',3,'owner/three'),('project_d','雪',4,'owner/four');
		CREATE TABLE project_publications(project_id TEXT PRIMARY KEY REFERENCES projects(id),slug TEXT NOT NULL UNIQUE,enabled INTEGER NOT NULL CHECK(enabled IN (0,1)));
		INSERT INTO project_publications(project_id,slug,enabled) VALUES('project_a','firemud',1),('project_d','firecontroller',1)`); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	registerCleanup(s)
	read := func() [][2]string {
		rows, err := s.DB().Query(`SELECT project_id,handle FROM project_handles ORDER BY project_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var values [][2]string
		for rows.Next() {
			var value [2]string
			if err = rows.Scan(&value[0], &value[1]); err != nil {
				t.Fatal(err)
			}
			values = append(values, value)
		}
		return values
	}
	first := read()
	if len(first) != 4 || first[0] != [2]string{"project_a", "firemud"} || first[1] != [2]string{"project_b", "firecontroller-2d894453"} || first[2] != [2]string{"project_c", "firemud-14c85f18"} || first[3] != [2]string{"project_d", "project-756743e9"} {
		t.Fatalf("incorrect deterministic backfill: %#v", first)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if second := read(); !reflect.DeepEqual(first, second) {
		t.Fatalf("restart changed handles: before=%#v after=%#v", first, second)
	}
	var version string
	if err = s.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:project_handles'`).Scan(&version); err != nil || version != "1" {
		t.Fatalf("wrong handle schema version: %q %v", version, err)
	}
}

func TestProjectHandleStartupBackfillPreservesOrderWithLargeRetainedNames(t *testing.T) {
	const firstCollision = 128
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `DROP TABLE project_handles;
		DELETE FROM metadata WHERE key='schema:project_handles';
		WITH RECURSIVE seed(n) AS (VALUES (1) UNION ALL SELECT n+1 FROM seed WHERE n<?)
		INSERT INTO projects(id,name,github_repository_id,repository)
		SELECT printf('id-%04d',n),CASE WHEN n>=? THEN 'Shared Name ' || CASE WHEN n%2=0 THEN printf('%.*c',262144,' ') ELSE '' END ELSE printf('Project %04d',n) END,
			n,printf('owner/project-%04d',n) FROM seed`, firstCollision+2, firstCollision); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var count int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM project_handles`).Scan(&count); err != nil ||
		count != firstCollision+2 {
		t.Fatalf("missing handled projects: got count %d: %v", count, err)
	}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("id-%04d", firstCollision+i)
		want := "shared-name"
		if i != 0 {
			want = suffixedProjectHandle(want, id, 0)
		}
		got, err := s.ProjectHandle(ctx, id)
		if err != nil || got != want {
			t.Fatalf("handle for %q = %q; want %q: %v", id, got, want, err)
		}
	}
}

func TestProjectHandleMigrationFallbackSkipsOrdinaryReservation(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	name := strings.Repeat("long-name-", 30)
	base := derivedProjectHandle(name, "project_second")
	alreadyReserved := migrationFallbackHandle(base, "project_second", 0)
	err = store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO projects(id,name,github_repository_id,repository) VALUES
			('project_first','First',1,'owner/first'),('project_second','Second',2,'owner/second')`); err != nil {
			return err
		}
		if _, err := AssignProjectHandle(ctx, tx, "project_first", "First", alreadyReserved); err != nil {
			return err
		}
		got, err := assignMigrationFallbackHandle(ctx, tx, "project_second", name)
		if err != nil || got != migrationFallbackHandle(base, "project_second", 1) ||
			got == alreadyReserved || len(got) != maxProjectHandleBytes || !ValidProjectHandle(got) {
			t.Fatalf("fallback = %q, %v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err := assignMigrationFallbackHandle(canceled, nil, "project_second", name); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fallback must not query: %v", err)
	}
}

func TestProjectHandleStartupUsesMigrationFallback(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	const id, name = "zzzz-target", "Bounded shared address"
	base := derivedProjectHandle(name, id)
	ids := []string{base}
	for attempt := range 1024 {
		ids = append(ids, suffixedProjectHandle(base, id, attempt))
	}
	// Reserve the first fallback as well. These preexisting, opaque project
	// IDs are addresses even before the handle domain has been installed.
	ids = append(ids, migrationFallbackHandle(base, id, 0))
	want := map[string]string{}
	if err := s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DROP TABLE project_handles; DELETE FROM metadata WHERE key='schema:project_handles'`); err != nil {
			return err
		}
		for i, blocked := range ids {
			if _, duplicate := want[blocked]; duplicate {
				continue
			}
			reservation := fmt.Sprintf("Reservation %04d", i)
			if _, err := tx.ExecContext(ctx, "INSERT INTO projects VALUES(?,?,?,?)", blocked, reservation, i+1, "fixture/"+blocked); err != nil {
				return err
			}
			want[blocked] = derivedProjectHandle(reservation, blocked)
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO projects VALUES(?,?,?,?)", id, name, len(ids)+1, "fixture/target")
		return err
	}); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want[id] = migrationFallbackHandle(base, id, 1)
	for projectID, expected := range want {
		got, err := s.ProjectHandle(ctx, projectID)
		if err != nil || got != expected {
			t.Fatalf("startup assigned %q to %s, want %q: %v", got, projectID, expected, err)
		}
	}
}

func TestProjectHandleAssignmentExplicitAndAutomaticCollisions(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES
		('project_one','Shared Name',1,'owner/one'),('project_two','Shared Name',2,'owner/two'),('project_three','Shared Name',3,'owner/three')`); err != nil {
		t.Fatal(err)
	}
	assignName := func(id, name, explicit string) (string, error) {
		tx, err := s.DB().BeginTx(t.Context(), nil)
		if err != nil {
			return "", err
		}
		handle, err := AssignProjectHandle(t.Context(), tx, id, name, explicit)
		if err != nil {
			_ = tx.Rollback()
			return "", err
		}
		return handle, tx.Commit()
	}
	assign := func(id, explicit string) (string, error) { return assignName(id, "Shared Name", explicit) }
	if handle, err := assign("project_one", "chosen"); err != nil || handle != "chosen" {
		t.Fatalf("explicit handle failed: %q %v", handle, err)
	}
	assertHandleConflict := func(err error) {
		t.Helper()
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "project_handle_conflict" || failure.Status != 409 {
			t.Fatalf("expected project_handle_conflict (409), got %v", err)
		}
	}
	_, err = assign("project_two", "chosen")
	assertHandleConflict(err)
	handle, err := assign("project_two", "")
	if err != nil || handle != "shared-name" {
		t.Fatalf("automatic base handle failed: %q %v", handle, err)
	}
	collision, err := assign("project_three", "")
	if err != nil || collision == handle || !ValidProjectHandle(collision) {
		t.Fatalf("automatic collision suffix failed: %q %v", collision, err)
	}
	if resolved, err := s.ResolveProjectID(t.Context(), collision); err != nil || resolved != "project_three" {
		t.Fatalf("handle did not resolve to canonical ID: %q %v", resolved, err)
	}
	if _, err = s.DB().Exec(`INSERT INTO project_handles(project_id,handle) VALUES('missing','valid')`); err == nil {
		t.Fatal("project handle foreign key accepted missing project")
	}
	if _, err = s.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('reserved','Reserved ID',4,'owner/four'),('project_four','Other',5,'owner/five')`); err != nil {
		t.Fatal(err)
	}
	_, err = assign("project_four", "reserved")
	assertHandleConflict(err)
	if _, err = s.DB().Exec(`CREATE TABLE project_publications(project_id TEXT PRIMARY KEY REFERENCES projects(id),slug TEXT NOT NULL UNIQUE,enabled INTEGER NOT NULL CHECK(enabled IN (0,1)));
		INSERT INTO project_publications(project_id,slug,enabled) VALUES('project_one','reserved-pub',1);
		INSERT INTO projects(id,name,github_repository_id,repository) VALUES('project_five','Reserved Pub',6,'owner/six')`); err != nil {
		t.Fatal(err)
	}
	_, err = assign("project_five", "reserved-pub")
	assertHandleConflict(err)
	if automatic, err := assignName("project_five", "Reserved Pub", ""); err != nil || automatic == "reserved-pub" || !strings.HasPrefix(automatic, "reserved-pub-") {
		t.Fatalf("automatic publication collision did not receive a stable suffix: %q %v", automatic, err)
	}
}

func TestProjectHandleSyntax(t *testing.T) {
	for _, value := range []string{"a", "firemud", "project-123", "a-b"} {
		if !ValidProjectHandle(value) {
			t.Fatalf("valid handle refused: %q", value)
		}
	}
	for _, value := range []string{"", "FireMUD", "-start", "end-", "two words", "under_score", "雪"} {
		if ValidProjectHandle(value) {
			t.Fatalf("invalid handle accepted: %q", value)
		}
	}
}

func TestProjectHandleStartupRejectsIncompleteStampedBindings(t *testing.T) {
	for _, tc := range []struct {
		name, statement string
		remaining       int
	}{
		{"missing project binding", `DELETE FROM project_handles WHERE project_id='project-one'`, 1},
		{"binding without a project", `INSERT INTO project_handles VALUES(NULL,'unbound')`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "private")
			s, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err = s.DB().ExecContext(ctx, `INSERT INTO projects VALUES
				('project-one','One',1,'owner/one'),('project-two','Two',2,'owner/two');
				INSERT INTO project_handles VALUES('project-one','one'),('project-two','canonical-two'); `+tc.statement); err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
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
			var owners, handles int
			var handle, stamp string
			if err = db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM projects),
				(SELECT count(*) FROM project_handles),
				(SELECT handle FROM project_handles WHERE project_id='project-two'),
				(SELECT value FROM metadata WHERE key='schema:project_handles')`).Scan(&owners, &handles, &handle, &stamp); err != nil ||
				owners != 2 || handles != tc.remaining || handle != "canonical-two" || stamp != "1" {
				t.Fatalf("startup rewrote retained identity or handle custody: owners=%d, handles=%d, kept=%q, stamp=%q, err=%v",
					owners, handles, handle, stamp, err)
			}
		})
	}
}

func TestProjectHandleStartupValidatesRetainedAddresses(t *testing.T) {
	for _, tc := range []struct {
		name, handle string
		valid        bool
	}{
		{"own project identity", "project-one", true},
		{"other project identity", "project-two", false},
		{"noncanonical retained handle", "Not Canonical", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "private")
			s, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			conn, err := s.DB().Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, `INSERT INTO projects VALUES
				('project-one','One',1,'owner/one'),('project-two','Two',2,'owner/two')`); err != nil {
				t.Fatal(err)
			}
			// Model a retained row that cannot be created through normal assignment.
			if _, err := conn.ExecContext(ctx, "PRAGMA ignore_check_constraints=ON"); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(ctx, "INSERT INTO project_handles VALUES('project-one',?),('project-two','two')", tc.handle); err != nil {
				t.Fatal(err)
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(ctx, dir)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				if got, err := reopened.ProjectHandle(ctx, "project-one"); err != nil || got != tc.handle {
					t.Fatalf("own-ID handle rewritten: %q, %v", got, err)
				}
				return
			}
			if reopened != nil {
				reopened.Close()
			}
			browserCoreCode(t, err, "schema_invalid")
			db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var kept string
			if err := db.QueryRowContext(ctx, "SELECT handle FROM project_handles WHERE project_id='project-one'").Scan(&kept); err != nil || kept != tc.handle {
				t.Fatalf("refusal changed retained handle: %q, %v", kept, err)
			}
		})
	}
}

func TestProjectHandleMigrationRejectsInvalidStoredIdentityWithoutStamping(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		id         any
	}{
		{"null", "null", nil},
		{"empty text", "text", ""},
		{"blob", "blob", []byte("legacy-id")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, err := Open(ctx, filepath.Join(t.TempDir(), "private"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err = s.DB().ExecContext(ctx, `DROP TABLE project_handles; DELETE FROM metadata WHERE key='schema:project_handles';
				INSERT INTO projects VALUES(?,'Legacy',1,'owner/legacy')`, tc.id); err != nil {
				t.Fatal(err)
			}
			browserCoreCode(t, s.ensureProjectHandles(ctx), "schema_invalid")
			var kind string
			var table, stamp bool
			if err = s.DB().QueryRowContext(ctx, `SELECT (SELECT typeof(id) FROM projects),
				EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_handles'),
				EXISTS(SELECT 1 FROM metadata WHERE key='schema:project_handles')`).Scan(&kind, &table, &stamp); err != nil ||
				kind != tc.kind || table || stamp {
				t.Fatalf("refused handle migration changed retained identity or stamped a layout: type=%q, table=%t, stamp=%t, err=%v", kind, table, stamp, err)
			}
		})
	}
}

func TestProjectHandleMigrationRejectsUnstampedNamespace(t *testing.T) {
	for _, tc := range []struct {
		kind      string
		statement string
	}{
		{"table", "CREATE TABLE project_handles(previous TEXT)"},
		{"index", "CREATE INDEX PROJECT_HANDLES ON projects(name)"},
		{"view", "CREATE VIEW Project_Handles AS SELECT id FROM projects"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := t.Context()
			s, err := Open(ctx, filepath.Join(t.TempDir(), "private"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err = s.DB().ExecContext(ctx, `DROP TABLE project_handles;
				DELETE FROM metadata WHERE key='schema:project_handles'`); err != nil {
				t.Fatal(err)
			}
			if _, err = s.DB().ExecContext(ctx, tc.statement); err != nil {
				t.Fatal(err)
			}
			browserCoreCode(t, s.ensureProjectHandles(ctx), "schema_invalid")
			var kind string
			var stamp bool
			if err = s.DB().QueryRowContext(ctx, `SELECT type,
				EXISTS(SELECT 1 FROM metadata WHERE key='schema:project_handles')
				FROM sqlite_schema WHERE name='project_handles' COLLATE NOCASE`).Scan(&kind, &stamp); err != nil ||
				kind != tc.kind || stamp {
				t.Fatalf("refused handle migration changed the retained object or stamp: type=%q, stamp=%t, err=%v", kind, stamp, err)
			}
		})
	}
}

func TestProjectHandlesRejectIncompatibleStampedStartup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		recreate   string
		sideEffect string
	}{
		{name: "missing"},
		{name: "wrong layout", recreate: "CREATE TABLE project_handles(project_id TEXT, handle TEXT)"},
		{name: "extra explicit index", sideEffect: "CREATE INDEX unexpected_handle_index ON project_handles(handle)"},
		{name: "extra trigger", sideEffect: "CREATE TRIGGER unexpected_handle_trigger AFTER INSERT ON PROJECT_HANDLES BEGIN SELECT 1; END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			s, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.ensureProjectHandles(t.Context()); err != nil {
				t.Fatal("canonical schema was not accepted", err)
			}
			if tc.sideEffect != "" {
				if _, err := s.DB().Exec(tc.sideEffect); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := s.DB().Exec("DROP TABLE project_handles"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.recreate != "" {
				if _, err := s.DB().Exec(tc.recreate); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(t.Context(), dir)
			if reopened != nil {
				reopened.Close()
				t.Fatal("startup accepted an incompatible layout")
			}
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != "schema_invalid" {
				t.Fatalf("startup error = %v, want schema_invalid", err)
			}
		})
	}
}

func TestProjectGrantsDefinitionRequiresHeadroomOnlyForPredecessor(t *testing.T) {
	legacyLimit := maxProjectGrantsDefinitionBytes - len(", "+projectManageGrantColumnV1)
	for _, tc := range []struct {
		name, definition string
		size             int
		stamped, valid   bool
	}{
		{"legacy exact headroom", projectLegacyGrantsTable, legacyLimit, false, true},
		{"legacy one byte short", projectLegacyGrantsTable, legacyLimit + 1, false, false},
		{"stamped exact stored limit", projectManageGrantsTableV1, maxProjectGrantsDefinitionBytes, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create only normal canonical SQL with equivalent whitespace.
			// Validate through SQLite: a decoded string supplied directly
			// to the tokenizer has no authoritative database encoding.
			definition := strings.Replace(tc.definition, "credential_id TEXT",
				"credential_id "+strings.Repeat(" ", tc.size-len(tc.definition))+"TEXT", 1)
			ctx := t.Context()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "grants.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err = db.ExecContext(ctx, definition); err != nil {
				t.Fatal(err)
			}
			var stored int
			if err = db.QueryRowContext(ctx, "SELECT length(CAST(sql AS BLOB)) FROM sqlite_schema WHERE name='grants'").Scan(&stored); err != nil || stored != tc.size {
				t.Fatalf("fixture stored %d bytes, want %d: %v", stored, tc.size, err)
			}
			err = ValidateProjectGrantsDefinition(ctx, db, tc.stamped)
			if tc.valid {
				if err != nil {
					t.Fatal("supported layout refused", err)
				}
				return
			}
			browserCoreCode(t, err, "schema_invalid")
		})
	}
	t.Run("stored SQL withheld by catalog byte limit", func(t *testing.T) {
		// The bounded catalog reader substitutes NULL for an over-limit
		// definition. Do not model it as a valid decoded input.
		browserCoreCode(t, checkProjectGrantsDefinition(sql.NullString{}, true), "schema_invalid")
	})
}

func TestProjectHandleUTF16StartupKeepsAssignedCanonicalHandle(t *testing.T) {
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
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			// SQLite persists its encoding only after the first schema write.
			if _, err := db.ExecContext(ctx, "PRAGMA encoding='"+encoding+"'; CREATE TABLE fixture_encoding(x); DROP TABLE fixture_encoding"); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			handle := strings.Repeat("h", maxProjectHandleBytes)
			if err := s.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO projects VALUES('opaque/雪 🔥','Legacy',1,'owner/legacy')`); err != nil {
					return err
				}
				_, err := AssignProjectHandle(ctx, tx, "opaque/雪 🔥", "Legacy", handle)
				return err
			}); err != nil {
				s.Close()
				t.Fatal(err)
			}
			var actualBytes int
			if err := s.DB().QueryRowContext(ctx, `SELECT length(CAST(handle AS BLOB)) FROM project_handles`).Scan(&actualBytes); err != nil || actualBytes != 2*maxProjectHandleBytes {
				s.Close()
				t.Fatalf("fixture does not retain the handle in UTF-16: bytes=%d, err=%v", actualBytes, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(ctx, dir)
			if err != nil {
				t.Fatal("startup refused the assigned handle", err)
			}
			defer s.Close()
			if got, err := s.ProjectHandle(ctx, "opaque/雪 🔥"); err != nil || got != handle {
				t.Fatalf("startup changed the handle: %q, %v", got, err)
			}
		})
	}
}

func TestProjectGrantsStartupChecksAdditionalObjects(t *testing.T) {
	for _, tc := range []struct {
		name, constraint string
		valid            bool
	}{
		{"canonical primary key", "", true},
		{"non-unique index", "CREATE INDEX extra_grants ON grants(project_id)", true},
		{"additional unique index", "CREATE UNIQUE INDEX extra_grants ON grants(project_id)", false},
		{"expression index", "CREATE INDEX extra_grants ON grants(lower(project_id))", false},
		{"partial index", "CREATE INDEX extra_grants ON grants(project_id) WHERE can_read=1", false},
		{"additional trigger", "CREATE TRIGGER extra_grants AFTER UPDATE ON GRANTS BEGIN SELECT 1; END", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "private")
			s, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.constraint != "" {
				if _, err := s.DB().ExecContext(ctx, tc.constraint); err != nil {
					s.Close()
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(ctx, dir)
			if s != nil {
				defer s.Close()
			}
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				browserCoreCode(t, err, "schema_invalid")
			}
		})
	}
}

func TestStoredProjectIDsRefuseMalformedUTF16(t *testing.T) {
	for _, codec := range []struct{ name, high, low string }{
		{"UTF-16le", "00d86100", "00dc"}, {"UTF-16be", "d8000061", "dc00"},
	} {
		t.Run(codec.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "private.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, "PRAGMA encoding='"+codec.name+"'; CREATE TABLE projects(id TEXT PRIMARY KEY)"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "INSERT INTO projects VALUES(?)", "opaque/雪 🔥"); err != nil {
				t.Fatal(err)
			}
			if ok, err := StoredProjectIDsValid(ctx, db); err != nil || !ok {
				t.Fatal("valid opaque Unicode refused", ok, err)
			}
			for _, bad := range []string{codec.high, codec.low} {
				if _, err := db.ExecContext(ctx, "INSERT INTO projects VALUES(CAST(x'"+bad+"' AS TEXT))"); err != nil {
					t.Fatal(err)
				}
				if ok, err := StoredProjectIDsValid(ctx, db); err != nil || ok {
					t.Fatal("malformed UTF-16 accepted", ok, err)
				}
				if _, err := db.ExecContext(ctx, "DELETE FROM projects WHERE CAST(id AS BLOB)=x'"+bad+"'"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestConnectorCredentialUpgradeChecksV4Layout(t *testing.T) {
	// Frozen v4 writer definitions: don't build the predecessor using the
	// current validator's expected objects.
	predecessor := `DROP TABLE connector_credentials;
		CREATE TABLE connector_credentials (
		credential_id TEXT NOT NULL PRIMARY KEY REFERENCES credentials(id),
		project_id TEXT NOT NULL CHECK(project_id<>''),
		worker_id TEXT NOT NULL CHECK(worker_id<>''),
		FOREIGN KEY (credential_id,project_id) REFERENCES grants(credential_id,project_id),
		FOREIGN KEY (project_id,worker_id) REFERENCES workers(project_id,id)
	);
		CREATE TRIGGER connector_binding_update BEFORE UPDATE ON connector_credentials
	BEGIN SELECT RAISE(ABORT, 'immutable connector binding'); END;
		CREATE TRIGGER connector_binding_delete BEFORE DELETE ON connector_credentials
	BEGIN SELECT RAISE(ABORT, 'immutable connector binding'); END;
		CREATE TRIGGER connector_binding_insert BEFORE INSERT ON connector_credentials
	WHEN EXISTS (SELECT 1 FROM connector_credentials WHERE credential_id=NEW.credential_id)
	OR NOT EXISTS (SELECT 1 FROM credentials WHERE id=NEW.credential_id AND is_admin=0 AND revoked=0)
	BEGIN SELECT RAISE(ABORT, 'invalid connector binding'); END;`
	for _, change := range []string{
		"",
		"ALTER TABLE connector_credentials ADD COLUMN retained_value TEXT NOT NULL DEFAULT 'retained'",
		"DROP TRIGGER connector_binding_update; CREATE TRIGGER connector_binding_update BEFORE UPDATE ON connector_credentials BEGIN SELECT 1; END",
	} {
		t.Run(fmt.Sprintf("shape_%d", len(change)), func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "private")
			s, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err = s.DB().ExecContext(ctx, predecessor); err != nil {
				t.Fatal(err)
			}
			const revokedToken = "synthetic-v4-revoked-connector"
			if _, err = s.DB().ExecContext(ctx, `INSERT INTO projects VALUES('one','One',1,'owner/one');
				INSERT INTO project_handles VALUES('one','one');
				INSERT INTO workers VALUES('one','worker','Worker');
				INSERT INTO credentials VALUES('connector','principal-connector',?,0,0);
				INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('connector','one',1,1);
				INSERT INTO connector_credentials VALUES('connector','one','worker');
				UPDATE credentials SET revoked=1 WHERE id='connector';
				PRAGMA user_version=4;`+change, tokenHash(revokedToken)); err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(ctx, dir)
			if reopened != nil {
				defer reopened.Close()
			}
			wantVersion := schemaVersion
			if change == "" {
				if err != nil {
					t.Fatal("canonical predecessor rejected", err)
				}
				request := httptest.NewRequest("POST", "/mcp", nil)
				request.Header.Set("Authorization", "Bearer "+revokedToken)
				_, _, authErr := reopened.AuthenticateConnector(request)
				browserCoreCode(t, authErr, "unauthorized")
			} else {
				browserCoreCode(t, err, "schema_invalid")
				wantVersion = 4
			}
			db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var version, count int
			if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != wantVersion {
				t.Fatalf("base version = %d, want %d: %v", version, wantVersion, err)
			}
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM connector_credentials b
				JOIN credentials c ON c.id=b.credential_id WHERE b.credential_id='connector'
				AND b.project_id='one' AND b.worker_id='worker' AND c.revoked=1`).Scan(&count); err != nil || count != 1 {
				t.Fatalf("historical revoked binding not retained: %d: %v", count, err)
			}
			if strings.Contains(change, "retained_value") {
				var retained string
				if err := db.QueryRowContext(ctx, "SELECT retained_value FROM connector_credentials").Scan(&retained); err != nil || retained != "retained" {
					t.Fatalf("refused migration discarded data: %q: %v", retained, err)
				}
			}
		})
	}
}

func TestProjectGrantsDefinitionMatchesEquivalentQuotedIdentifiers(t *testing.T) {
	for _, current := range []bool{false, true} {
		definition := projectLegacyGrantsTable
		if current {
			definition = projectManageGrantsTableV1
		}
		quoted := strings.NewReplacer("credential_id", `"CrEdEnTiAl_Id"`,
			"project_id", "[project_id]", "credentials", "`credentials`").Replace(definition)
		if !ProjectGrantsDefinitionMatches(quoted, current) {
			t.Fatal("equivalent identifier quoting rejected")
		}
		for _, extra := range []string{
			strings.Replace(quoted, "TEXT", `"TEXT"`, 1),
			strings.Replace(quoted, `"CrEdEnTiAl_Id"`, "'credential_id'", 1),
			strings.Replace(quoted, "NOT NULL", "NOTNULL", 1),
			strings.Replace(quoted, "REFERENCES", "COLLATE NOCASE REFERENCES", 1),
		} {
			if ProjectGrantsDefinitionMatches(extra, current) {
				t.Fatal("different token or constraint accepted")
			}
		}
	}
}
