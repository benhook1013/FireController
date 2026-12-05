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
		name, corrupt, want string
	}{
		{name: "preserves history"},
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
				INSERT INTO workers VALUES('project-a','worker-old','Gameplay');
				INSERT INTO credentials VALUES('connector-old','principal-old','fixture-token-hash',0,0);
				INSERT INTO grants VALUES('connector-old','project-a',1,0);
				INSERT INTO connector_credentials VALUES('connector-old','project-a','worker-old');
				CREATE TABLE worker_reference(project_id TEXT, worker_id TEXT, FOREIGN KEY(project_id,worker_id) REFERENCES workers(project_id,id) ON DELETE CASCADE);
				INSERT INTO worker_reference VALUES('project-a','worker-old');
				CREATE TRIGGER verify_worker_reference BEFORE INSERT ON worker_reference
					WHEN NOT EXISTS (SELECT 1 FROM workers WHERE id=NEW.worker_id)
					BEGIN SELECT RAISE(ABORT,'missing worker'); END;
				PRAGMA user_version=5`, strings.Repeat("ab", 32)); err != nil {
				t.Fatal(err)
			}
			if tc.corrupt != "" {
				if _, err := db.Exec(tc.corrupt); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := Open(t.Context(), dir)
			if tc.corrupt != "" {
				if err == nil {
					store.Close()
					t.Fatal("migration accepted a reference with no worker")
				}
				var schemaErr *Error
				if !errors.As(err, &schemaErr) || schemaErr.Code != "schema_invalid" || schemaErr.Status != 500 ||
					schemaErr.Message != "Worker name migration would leave an invalid retained reference. ("+tc.want+")" {
					t.Fatalf("expected worker migration foreign-key refusal, got %v", err)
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
				if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='workers'`).Scan(&definition); err != nil || definition != predecessorWorkerTable {
					t.Fatalf("failed migration changed original v5 schema: %q %v", definition, err)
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
			var retained int
			if err := reopened.DB().QueryRow(`SELECT count(*) FROM workers WHERE project_id='project-a' AND name='Gameplay' AND id IN ('worker-old','worker-new')`).Scan(&retained); err != nil || retained != 2 {
				t.Fatalf("restart did not preserve both worker identities: %d %v", retained, err)
			}
		})
	}
}

func TestWorkerSchemaV6RejectsObsoleteUniqueNameIndexOnStartup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	store, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec("CREATE UNIQUE INDEX obsolete_worker_names ON workers(project_id,name)"); err != nil {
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
}
