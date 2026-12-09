package core

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const predecessorWorkerTable = `CREATE TABLE "workers"` + predecessorWorkerColumns

const predecessorWorkerColumns = `(project_id TEXT NOT NULL REFERENCES projects(id),id TEXT NOT NULL,name TEXT NOT NULL,PRIMARY KEY(project_id,id),UNIQUE(project_id,name))`

func TestWorkerNameMigrationPreservesReferences(t *testing.T) {
	for _, tc := range []struct {
		name, corrupt, want, code, message string
		predecessor                        string
		compatibleDefinition               bool
		workerTrigger                      bool
		preservedColumn, preservedIndex    string
		retiredIndexDependency             string
		caseView, rowIDView                bool
	}{
		{name: "preserves history"},
		{name: "preserves retained rowid view", rowIDView: true},
		{
			name: "retained trigger needs predecessor name index",
			corrupt: `CREATE TRIGGER retained_index_reader AFTER INSERT ON worker_reference
				BEGIN SELECT 1 FROM workers INDEXED /* legacy plan */ BY "SQLITE_AUTOINDEX_WORKERS_2"; END`,
			retiredIndexDependency: "retained_index_reader",
			message:                "Worker name migration would remove an index required by retained schema.",
		},
		{
			name:                   "retained view needs predecessor name index",
			corrupt:                `CREATE VIEW retained_index_reader AS SELECT id FROM workers INDEXED BY [sqlite_autoindex_workers_2]`,
			retiredIndexDependency: "retained_index_reader",
			message:                "Worker name migration would remove an index required by retained schema.",
		},
		{
			name:        "retained view depends on NOCASE name comparisons",
			predecessor: strings.NewReplacer("name TEXT NOT NULL", "name TEXT COLLATE NOCASE NOT NULL", "UNIQUE(project_id,name)", "UNIQUE(project_id,name COLLATE BINARY)").Replace(predecessorWorkerTable),
			corrupt:     `CREATE VIEW retained_name_reader AS SELECT id FROM "Workers" WHERE name='gameplay'`,
			message:     "Worker name migration would change comparisons used by retained schema.",
			caseView:    true,
		},
		{name: "predecessor identity collation ahead of not null", compatibleDefinition: true, predecessor: strings.Replace(predecessorWorkerTable, ",id TEXT NOT NULL", ",id TEXT COLLATE BINARY NOT NULL", 1)},
		{name: "case equivalent ordinary columns without name uniqueness", compatibleDefinition: true, predecessor: strings.NewReplacer("project_id TEXT", "PROJECT_ID TEXT", "id TEXT NOT NULL,name TEXT", "ID TEXT NOT NULL,NAME TEXT", ",UNIQUE(project_id,name)", "").Replace(predecessorWorkerTable)},
		{name: "lowercase binary collation", compatibleDefinition: true, predecessor: strings.Replace(predecessorWorkerTable, "id TEXT NOT NULL,name", "id TEXT NOT NULL COLLATE binary,name", 1)},
		{
			name:        "duplicate active names without legacy name uniqueness",
			predecessor: strings.Replace(predecessorWorkerTable, ",UNIQUE(project_id,name)", "", 1),
			corrupt:     "INSERT INTO workers VALUES('project-a','worker-duplicate','Gameplay')",
			message:     "Active worker names are not unique within a project.",
		},
		{
			name:    "newer project handle stamp",
			corrupt: `INSERT INTO metadata VALUES('schema:project_handles','2')`,
			code:    "schema_unsupported",
			message: "A domain schema is newer than this service; use a compatible binary.",
		},
		{
			name:    "unstamped project handle name is occupied",
			corrupt: "CREATE INDEX PROJECT_HANDLES ON projects(name)",
			message: "The unstamped project handle namespace is already in use.",
		},
		{
			name:    "stamped project handles are missing",
			corrupt: "INSERT INTO metadata VALUES('schema:project_handles','1')",
			message: "The installed project handle schema is missing or incompatible.",
		},
		{
			name:    "unrecognized worker uniqueness",
			corrupt: "CREATE UNIQUE INDEX retained_worker_uniqueness ON workers(id)",
			message: "The worker schema layout is invalid.",
		},
		{
			name:           "unsupported non-unique worker index",
			corrupt:        "CREATE INDEX retained_worker_lookup ON workers(id)",
			preservedIndex: "retained_worker_lookup",
			message:        "The worker schema layout is invalid.",
		},
		{
			name:        "non-binary predecessor identity",
			predecessor: strings.Replace(predecessorWorkerTable, "id TEXT NOT NULL,name", "id TEXT COLLATE NOCASE NOT NULL,name", 1),
			message:     "The worker schema layout is invalid.",
		},
		{
			name:    "non-text retained worker name",
			corrupt: `INSERT INTO workers VALUES('project-a','worker-other',CAST('Other' AS BLOB))`,
			message: "The retained worker identities or names are not text.",
		},
		{
			name:          "unexpected worker-owned trigger",
			corrupt:       `CREATE TRIGGER unrecognized_worker_trigger AFTER INSERT ON WORKERS BEGIN SELECT 1; END`,
			workerTrigger: true,
		},
		{
			name: "populated unknown worker column",
			corrupt: `ALTER TABLE workers ADD COLUMN external_label TEXT;
				UPDATE workers SET external_label='retained-field' WHERE id='worker-old'`,
			preservedColumn: "external_label",
		},
		{
			name:            "generated unknown worker column",
			corrupt:         `ALTER TABLE workers ADD COLUMN external_label TEXT GENERATED ALWAYS AS ('retained-field') VIRTUAL`,
			preservedColumn: "external_label",
		},
		{
			name: "retained foreign key to worker name",
			corrupt: `CREATE TABLE retained_name_reference(project_id TEXT, worker_name TEXT,
				FOREIGN KEY(project_id,worker_name) REFERENCES "WORKERS"(project_id,"NAME"));
				INSERT INTO retained_name_reference VALUES('project-a','Gameplay')`,
			message: "Worker name migration would remove the key of a retained worker-name reference.",
		},
		{
			name: "known relationship",
			corrupt: workerRetirementsV1Table + `; INSERT INTO metadata VALUES('schema:worker_retirements','1');
				INSERT INTO worker_retirements
				VALUES('project-a','private-missing-worker','2026-12-01T00:00:00Z','fixture-actor')`,
			want: "table=worker_retirements, parent=workers",
		},
		{
			name: "unknown relationship",
			corrupt: `ALTER TABLE worker_reference RENAME TO "private fixture table";
				UPDATE "private fixture table" SET worker_id='private-missing-worker'`,
			want: "table=unknown, parent=workers",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "firecontroller.sqlite")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			// Build an actual v5 worker table with the old autoindex. The
			// test-only dependent table exercises the SQLite cascade hazard.
			uri := databaseURL(path)
			uri.RawQuery = "mode=rw"
			db, err := sql.Open("sqlite", uri.String())
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range schema {
				if statement == workersV6NameIndex {
					continue
				}
				if statement == workersV6Table {
					statement = predecessorWorkerTable
					if tc.predecessor != "" {
						statement = tc.predecessor
					}
				}
				if _, err := db.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			for _, statement := range ConnectorCredentialSchemaSQL() {
				if _, err := db.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(`INSERT INTO metadata VALUES ('instance_id','instance-test'),('signing_key',?);
				INSERT INTO projects VALUES('project-a','A',1,'owner/a');
				INSERT INTO workers(rowid,project_id,id,name) VALUES(42,'project-a','worker-old','Gameplay');
				INSERT INTO credentials VALUES('connector-old','principal-old','fixture-token-hash',0,0);
				INSERT INTO grants VALUES('connector-old','project-a',1,0);
				INSERT INTO connector_credentials VALUES('connector-old','project-a','worker-old');
				CREATE TABLE worker_reference(project_id TEXT, worker_id TEXT, FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id) ON DELETE CASCADE);
				INSERT INTO worker_reference VALUES('project-a','worker-old');
				PRAGMA user_version=5`, strings.Repeat("ab", 32)); err != nil {
				t.Fatal(err)
			}
			// In the NOCASE case the view must be the only worker-reading
			// dependency. Other cases still exercise trigger preservation.
			if !tc.caseView {
				if _, err := db.Exec(`CREATE TRIGGER verify_worker_reference BEFORE INSERT ON worker_reference
					WHEN NOT EXISTS (SELECT 1 FROM workers WHERE id=NEW.worker_id)
					BEGIN
						SELECT 'INDEXED BY sqlite_autoindex_workers_2'; /* INDEXED BY sqlite_autoindex_workers_2 */
						SELECT RAISE(ABORT,'missing worker');
					END`); err != nil {
					t.Fatal(err)
				}
			}
			if tc.rowIDView {
				if _, err := db.Exec(`CREATE VIEW retained_rowid_reader AS
					SELECT rowid AS worker_rowid, id FROM workers WHERE rowid=42`); err != nil {
					t.Fatal(err)
				}
			}
			if tc.corrupt != "" {
				if _, err := db.Exec(tc.corrupt); err != nil {
					t.Fatal(err)
				}
			}
			if tc.caseView {
				var id string
				if err := db.QueryRow(`SELECT id FROM retained_name_reader`).Scan(&id); err != nil || id != "worker-old" {
					t.Fatalf("fixture did not depend on the predecessor comparison: %q %v", id, err)
				}
			}
			if tc.retiredIndexDependency != "" {
				var schemaErr *Error
				if err := ValidatePredecessorWorkerIndexes(t.Context(), db); !errors.As(err, &schemaErr) || schemaErr.Message != tc.message {
					t.Fatalf("shared predecessor check did not refuse the dependency: %v", err)
				}
			}
			var predecessorDefinition string
			if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='workers'`).Scan(&predecessorDefinition); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := Open(t.Context(), dir)
			if tc.corrupt != "" || (tc.predecessor != "" && !tc.compatibleDefinition) {
				if err == nil {
					store.Close()
					t.Fatal("migration accepted an unsupported predecessor")
				}
				var schemaErr *Error
				expected := "Worker name migration would leave an invalid retained reference. (" + tc.want + ")"
				if tc.workerTrigger || tc.preservedColumn != "" {
					expected = "The worker schema layout is invalid."
				}
				if tc.message != "" {
					expected = tc.message
				}
				code := tc.code
				if code == "" {
					code = "schema_invalid"
				}
				if !errors.As(err, &schemaErr) || schemaErr.Code != code || schemaErr.Status != 500 ||
					schemaErr.Message != expected {
					t.Fatalf("expected worker migration schema refusal, got %v", err)
				}
				db, err = sql.Open("sqlite", uri.String())
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				var version int
				var name string
				if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 5 {
					t.Fatalf("failed migration changed schema version: %d %v", version, err)
				}
				if err := db.QueryRow(`SELECT name FROM workers WHERE id='worker-old'`).Scan(&name); err != nil || name != "Gameplay" {
					t.Fatalf("failed migration changed original worker: %q %v", name, err)
				}
				var definition string
				if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='workers'`).Scan(&definition); err != nil || definition != predecessorDefinition {
					t.Fatalf("failed migration changed original v5 schema: %q %v", definition, err)
				}
				if tc.name == "duplicate active names without legacy name uniqueness" {
					var total, transient int
					if err := db.QueryRow(`SELECT
						(SELECT count(*) FROM workers WHERE project_id='project-a' AND name='Gameplay'),
						(SELECT count(*) FROM sqlite_schema WHERE name IN ('workers_v6','workers_project_name'))`).Scan(&total, &transient); err != nil || total != 2 || transient != 0 {
						t.Fatal("failed duplicate-name migration changed the retained rows or left rebuild objects", total, transient, err)
					}
				}
				if tc.caseView {
					var id string
					if err := db.QueryRow(`SELECT id FROM retained_name_reader`).Scan(&id); err != nil || id != "worker-old" {
						t.Fatalf("refused migration did not preserve the view comparison: %q %v", id, err)
					}
				}
				if tc.retiredIndexDependency != "" {
					var exists bool
					if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=?)`, tc.retiredIndexDependency).Scan(&exists); err != nil || !exists {
						t.Fatalf("failed migration lost the original schema dependency: %v %v", exists, err)
					}
				}
				if tc.preservedColumn != "" {
					var value string
					if err := db.QueryRow(`SELECT external_label FROM workers WHERE id='worker-old'`).Scan(&value); err != nil || value != "retained-field" {
						t.Fatalf("refused migration did not preserve the old field: %q %v", value, err)
					}
				}
				if tc.preservedIndex != "" {
					var exists bool
					if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='index' AND tbl_name='workers' AND name=?)`, tc.preservedIndex).Scan(&exists); err != nil || !exists {
						t.Fatal("refused migration lost the retained index", exists, err)
					}
				}
				if tc.workerTrigger {
					var exists bool
					if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='trigger' AND tbl_name='workers' COLLATE NOCASE)`).Scan(&exists); err != nil || !exists {
						t.Fatal("refused migration lost the original trigger", exists, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			var id, name string
			if err := store.DB().QueryRow(`SELECT r.worker_id,w.name FROM worker_reference r JOIN workers w ON (w.project_id,w.id)=(r.project_id,r.worker_id)`).Scan(&id, &name); err != nil || id != "worker-old" || name != "Gameplay" {
				t.Fatalf("retained worker or reference changed: %q %q %v", id, name, err)
			}
			if err := store.DB().QueryRow(`SELECT c.worker_id,w.name FROM connector_credentials c JOIN workers w ON (w.project_id,w.id)=(c.project_id,c.worker_id) WHERE c.credential_id='connector-old'`).Scan(&id, &name); err != nil || id != "worker-old" || name != "Gameplay" {
				t.Fatalf("existing v5 connector binding no longer resolves: %q %q %v", id, name, err)
			}
			assertRetainedRowID := func(db *sql.DB) {
				t.Helper()
				if !tc.rowIDView {
					return
				}
				var rowID int64
				if err := db.QueryRow(`SELECT worker_rowid,id FROM retained_rowid_reader`).Scan(&rowID, &id); err != nil || rowID != 42 || id != "worker-old" {
					t.Fatalf("retained view lost its worker rowid: %d %q %v", rowID, id, err)
				}
			}
			assertRetainedRowID(store.DB())
			var version, foreignKeys int
			if err := store.writer.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 6 {
				t.Fatalf("wrong upgraded schema version: %d %v", version, err)
			}
			if err := store.writer.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
				t.Fatalf("writer foreign keys were not restored: %d %v", foreignKeys, err)
			}
			if _, err := store.writer.Exec(`INSERT INTO worker_retirements VALUES('project-a','worker-old','2026-11-01T00:00:00Z','synthetic-actor')`); err != nil {
				t.Fatal(err)
			}
			if _, err := store.writer.Exec(`INSERT INTO workers VALUES('project-a','worker-new','Gameplay')`); err != nil {
				t.Fatalf("obsolete worker name uniqueness survived migration: %v", err)
			}
			if _, err := store.writer.Exec(`INSERT INTO worker_reference VALUES('project-a','missing')`); err == nil || !strings.Contains(err.Error(), "missing worker") {
				t.Fatalf("dependent trigger stopped referencing workers: %v", err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			assertRetainedRowID(reopened.DB())
			var retained int
			if err := reopened.DB().QueryRow(`SELECT count(*) FROM workers WHERE project_id='project-a' AND name='Gameplay' AND id IN ('worker-old','worker-new')`).Scan(&retained); err != nil || retained != 2 {
				t.Fatalf("restart did not preserve both worker identities: %d %v", retained, err)
			}
		})
	}
}

func TestWorkerSchemaV6RejectsUnexpectedWriteConstraintsOnStartup(t *testing.T) {
	for _, tc := range []struct{ name, statement string }{
		{"obsolete unique name index", "CREATE UNIQUE INDEX obsolete_worker_names ON workers(project_id,name)"},
		{"nonunique expression index", "CREATE INDEX worker_name_length ON workers(length(name))"},
		{"partial index", "CREATE INDEX worker_named_lookup ON workers(name) WHERE name<>''"},
		{"same-name altered display expression", "CREATE INDEX workers_project_display_name ON workers(project_id,upper(name),id)"},
		{"same-name partial display lookup", PresentationWorkerDisplayNameIndexSQL + " WHERE name<>''"},
		{"same-name plain display lookup", "CREATE INDEX workers_project_display_name ON workers(project_id,name,id)"},
		{"same-name unique display index", "CREATE UNIQUE INDEX workers_project_display_name ON workers(project_id,lower(name),id)"},
		{"unexpected worker trigger", "CREATE TRIGGER unexpected_worker_trigger AFTER INSERT ON WORKERS BEGIN SELECT 1; END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			store, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(tc.statement, "workers_project_display_name") {
				if _, err := store.DB().Exec(`DROP INDEX workers_project_display_name; DELETE FROM metadata WHERE key='schema:worker_display_order'`); err != nil {
					store.Close()
					t.Fatal(err)
				}
			}
			if _, err := store.DB().Exec(tc.statement); err != nil {
				store.Close()
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(t.Context(), dir)
			if reopened != nil {
				reopened.Close()
			}
			browserCoreCode(t, err, "schema_invalid")
		})
	}
}

func TestWorkerSchemaV6RetainsOrdinaryNonUniqueLookupIndex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	store, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`CREATE INDEX worker_id_lookup ON workers(id COLLATE BINARY); CREATE INDEX worker_name_nocase_lookup ON workers(name COLLATE NOCASE); CREATE INDEX worker_name_rtrim_lookup ON workers(name COLLATE RTRIM)`); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var retained int
	if err := reopened.DB().QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('worker_id_lookup','worker_name_nocase_lookup','worker_name_rtrim_lookup')`).Scan(&retained); err != nil || retained != 3 {
		t.Fatalf("ordinary lookup indexes were not retained: %d %v", retained, err)
	}
}

func TestWorkerSchemaV6RetainsCanonicalPresentationLookupIndex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	store, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`DELETE FROM metadata WHERE key='schema:worker_display_order'; DROP INDEX workers_project_display_name`); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var ddl, stamp string
	if err := reopened.DB().QueryRow(`SELECT sql,(SELECT value FROM metadata WHERE key='schema:worker_display_order') FROM sqlite_schema WHERE name='workers_project_display_name'`).Scan(&ddl, &stamp); err != nil || ddl != PresentationWorkerDisplayNameIndexSQL || stamp != "1" {
		t.Fatalf("canonical presentation lookup index was not installed: ddl=%q stamp=%q err=%v", ddl, stamp, err)
	}
	if _, err := reopened.DB().Exec(`DROP INDEX workers_project_display_name`); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	stamped, err := Open(t.Context(), dir)
	if stamped != nil {
		stamped.Close()
	}
	browserCoreCode(t, err, "schema_invalid")
}

func TestWorkerSchemaV6RefusesMalformedStampedDisplayIndex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	store, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.DB().ExecContext(t.Context(), `DROP INDEX workers_project_display_name;
		CREATE INDEX workers_project_display_name ON workers(project_id,upper(name),id)`); err != nil {
		t.Fatal(err)
	}
	var stamp string
	if err := store.DB().QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key='schema:worker_display_order'`).Scan(&stamp); err != nil || stamp != "1" {
		t.Fatalf("malformed index fixture must retain the installed stamp: %q %v", stamp, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), dir)
	if reopened != nil {
		reopened.Close()
	}
	browserCoreCode(t, err, "schema_invalid")
}

func TestPredecessorWorkerDefinitionOnlyAllowsSupportedConstraints(t *testing.T) {
	for _, definition := range []string{
		predecessorWorkerTable,
		workersV6Table,
		strings.Replace(predecessorWorkerTable, "name TEXT NOT NULL", "name TEXT", 1),
		strings.Replace(predecessorWorkerTable, "id TEXT NOT NULL,name", "id TEXT NOT NULL COLLATE BINARY,name", 1),
		strings.NewReplacer("name TEXT NOT NULL", "name TEXT COLLATE NOCASE NOT NULL", "UNIQUE(project_id,name)", "UNIQUE(project_id,name COLLATE BINARY)").Replace(predecessorWorkerTable),
		strings.Replace(predecessorWorkerTable, `"workers"(`, "[workers] (", 1),
	} {
		if !predecessorWorkerDefinitionMatches(definition) {
			t.Fatal("supported predecessor declined")
		}
	}
	// Classify definitions as text only; nothing is installed or evaluated.
	for _, extra := range []string{"CHECK(name IS NOT NULL)", "FOREIGN KEY(name) REFERENCES name_catalog(name)"} {
		definition := strings.TrimSuffix(predecessorWorkerTable, ")") + "," + extra + ")"
		if predecessorWorkerDefinitionMatches(definition) {
			t.Fatal("unpreserved constraint accepted")
		}
	}
}
