package backup

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

const receiptsV1Fixture = `CREATE TABLE receipts(principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL,PRIMARY KEY(principal_id,project_id,operation,target,key))`
const receiptOriginPredecessorWorkerColumns = `(project_id TEXT NOT NULL REFERENCES projects(id),id TEXT NOT NULL,name TEXT NOT NULL,PRIMARY KEY(project_id,id),UNIQUE(project_id,name))`
const receiptsV2Fixture = `CREATE TABLE receipts(instance_id TEXT NOT NULL,principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL,PRIMARY KEY(instance_id,principal_id,project_id,operation,target,key))`

// Reconstruct the authentic predecessor layout after closing its actual owner.
// This never calls core.Open on a historical snapshot or migrates it to inspect.
func receiptOriginSource(t *testing.T, version int) (*restoreFixture, *sql.DB) {
	t.Helper()
	return receiptOriginSourceWithV2Definition(t, version, receiptsV2Fixture)
}

func receiptOriginSourceWithV2Definition(t *testing.T, version int, v2Definition string) (*restoreFixture, *sql.DB) {
	t.Helper()
	f := newRestoreFixture(t)
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	path, err := filepath.Abs(filepath.Join(f.dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=rw"}
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var existing int
	if err = db.QueryRow(`PRAGMA user_version`).Scan(&existing); err != nil {
		t.Fatal(err)
	}
	if version == 3 {
		if _, err = db.Exec(`DROP TABLE connector_credentials; DROP INDEX workers_project_display_name; DELETE FROM metadata WHERE key='schema:worker_display_order'; PRAGMA user_version=3`); err != nil {
			t.Fatal(err)
		}
		return f, db
	}
	if existing != version {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.Exec(`ALTER TABLE receipts RENAME TO previous_receipts`); err != nil {
			t.Fatal(err)
		}
		statement := receiptsV1Fixture
		if version == 2 {
			statement = v2Definition
		}
		if _, err = tx.Exec(statement); err != nil {
			t.Fatal(err)
		}
		columns := "principal_id,project_id,operation,target,key,fingerprint,response_json"
		if version == 2 {
			_, err = tx.Exec(`INSERT INTO receipts(instance_id,`+columns+`) SELECT ?,`+columns+` FROM previous_receipts`, f.store.InstanceID())
		} else {
			_, err = tx.Exec(`INSERT INTO receipts(` + columns + `) SELECT ` + columns + ` FROM previous_receipts`)
		}
		if err != nil {
			t.Fatal(err)
		}
		// Base v1/v2 did not have connector bindings. Validate the synthetic
		// fixture has no such retained rows before removing the later table.
		var bindings int
		if err = tx.QueryRow(`SELECT count(*) FROM connector_credentials`).Scan(&bindings); err != nil || bindings != 0 {
			t.Fatal("legacy receipt fixture unexpectedly contains connector bindings", err)
		}
		// A v1/v2 stamp also predates the v6 nonunique worker-name index.
		// Keep foreign-key and trigger references bound to the original
		// table name while replacing the physical layout.
		for _, statement := range []string{
			"DROP TABLE connector_credentials",
			"CREATE TABLE predecessor_workers" + receiptOriginPredecessorWorkerColumns,
			"INSERT INTO predecessor_workers(project_id,id,name) SELECT project_id,id,name FROM workers",
			"DROP TABLE workers",
			"DELETE FROM metadata WHERE key='schema:worker_display_order'",
			"PRAGMA legacy_alter_table=ON",
			"ALTER TABLE predecessor_workers RENAME TO workers",
			"PRAGMA legacy_alter_table=OFF",
		} {
			if _, err = tx.Exec(statement); err != nil {
				t.Fatalf("construct predecessor workers: %s: %v", statement, err)
			}
		}
		if _, err = tx.Exec(`DROP TABLE previous_receipts; PRAGMA user_version=` + fmt.Sprint(version)); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var workerDDL string
	if err = db.QueryRow(`SELECT sql FROM sqlite_schema WHERE type='table' AND name='workers'`).Scan(&workerDDL); err != nil {
		t.Fatal(err)
	}
	if want := `CREATE TABLE "workers"` + receiptOriginPredecessorWorkerColumns; workerDDL != want {
		t.Fatalf("legacy receipt fixture rebuilt with non-predecessor workers: %s", workerDDL)
	}
	return f, db
}

func TestReceiptOriginUpgradedV2StoreCreatesInspectableBackup(t *testing.T) {
	f, db := receiptOriginSource(t, 2)
	response := " {\n \"retained\":\"<origin> & 雪\"\n } "
	if _, err := db.Exec(`INSERT INTO receipts SELECT ?,principal_id,project_id,operation,target,key,fingerprint,? FROM receipts LIMIT 1`, core.NewID("instance"), response); err != nil {
		t.Fatal(err)
	}
	var origins int
	if err := db.QueryRow(`SELECT COUNT(DISTINCT instance_id) FROM receipts`).Scan(&origins); err != nil || origins != 2 {
		t.Fatal("v2 source must contain two distinct receipt origins", origins, err)
	}
	legacy := restoreRows(t, db, `SELECT * FROM receipts ORDER BY instance_id,principal_id,project_id,operation,target,key`)
	if len(legacy) == 0 {
		t.Fatal("v2 source has no retained receipt")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := core.Open(t.Context(), f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	var version int
	if err := upgraded.DB().QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 6 {
		t.Fatalf("expected base v6, got %d: %v", version, err)
	}
	if err := ValidateSource(t.Context(), f.dir); err != nil {
		t.Fatalf("upgraded backup source rejected: %v", err)
	}
	bundle, err := Create(t.Context(), upgraded, f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatalf("backup from upgraded store cannot be inspected: %v", err)
	}
	const retained = `SELECT instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json FROM receipts ORDER BY instance_id,principal_id,project_id,operation,target,key`
	if got := restoreRows(t, upgraded.DB(), retained); !reflect.DeepEqual(got, legacy) {
		t.Fatal("migration lost retained receipt history")
	}
	snapshot, err := openSnapshot(t.Context(), filepath.Join(bundle.Path, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	if got := restoreRows(t, snapshot, retained); !reflect.DeepEqual(got, legacy) {
		t.Fatal("the inspected bundle lost retained receipt history")
	}
}

func TestReceiptOriginBackupVersionsInspectRestoreWithoutRelabeling(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			f, db := receiptOriginSource(t, version)
			if version >= 2 {
				// Identical old mutation key dimensions may legitimately coexist
				// under two originating installations. Preserve every byte.
				response := " {\n \"literal\":\"<retained> & 雪\", \"revision\":0\n } "
				insert := `INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json`
				selectArgs := `SELECT ?,principal_id,project_id,operation,target,key,fingerprint,?`
				args := []any{core.NewID("instance"), response}
				if version == 3 {
					insert += ",created_at"
					selectArgs += ",?"
					args = append(args, core.ReceiptTimestamp(time.Unix(1_800_000_000, 123)))
				}
				_, err := db.Exec(insert+`) `+selectArgs+` FROM receipts LIMIT 1`, args...)
				if err != nil {
					t.Fatal(err)
				}
			}
			before := restoreRows(t, db, `SELECT * FROM receipts ORDER BY rowid`)
			if len(before) < 2 {
				t.Fatal("fixture lacks genuine mutation receipts")
			}
			var oldKey string
			if err := db.QueryRow(`SELECT value FROM metadata WHERE key='signing_key'`).Scan(&oldKey); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			bundle, err := CreateFromDirectory(t.Context(), f.dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatalf("real v%d source rejected: %v", version, err)
			}
			bundleBefore := restoreTree(t, bundle.Path)
			sourceBefore := restoreTree(t, f.dir)
			if _, err = Inspect(t.Context(), bundle.Path); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(bundleBefore, restoreTree(t, bundle.Path)) || !reflect.DeepEqual(sourceBefore, restoreTree(t, f.dir)) {
				t.Fatal("inspection changed source or bundle")
			}
			destination := filepath.Join(t.TempDir(), "inactive")
			restored, err := Restore(t.Context(), bundle.Path, destination)
			if err != nil {
				t.Fatal(err)
			}
			if restored.State != "inactive" || restored.InstanceID == f.store.InstanceID() || restored.SourceInstanceID != f.store.InstanceID() {
				t.Fatal(restored)
			}
			copyDB, err := openSnapshot(t.Context(), filepath.Join(destination, "firecontroller.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer copyDB.Close()
			var copiedVersion int
			if err = copyDB.QueryRow(`PRAGMA user_version`).Scan(&copiedVersion); err != nil || copiedVersion != version {
				t.Fatalf("restore migrated base schema: %d %v", copiedVersion, err)
			}
			if !reflect.DeepEqual(before, restoreRows(t, copyDB, `SELECT * FROM receipts ORDER BY rowid`)) {
				t.Fatal("restore altered receipt origins, keys, fingerprints or exact response bytes")
			}
			var newKey, predecessor string
			if err = copyDB.QueryRow(`SELECT value FROM metadata WHERE key='signing_key'`).Scan(&newKey); err != nil || oldKey == newKey {
				t.Fatal("signing identity did not rotate", err)
			}
			if err = copyDB.QueryRow(`SELECT value FROM metadata WHERE key='restore:source_instance_id'`).Scan(&predecessor); err != nil || predecessor != f.store.InstanceID() {
				t.Fatal("original v1 migration origin unavailable", err)
			}
			var active int
			if err = copyDB.QueryRow(`SELECT count(*) FROM credentials WHERE revoked!=1`).Scan(&active); err != nil || active != 0 {
				t.Fatal("restored access survived", err)
			}
			if version >= 2 {
				var origins, relabeled int
				if err = copyDB.QueryRow(`SELECT count(DISTINCT instance_id) FROM receipts`).Scan(&origins); err != nil || origins != 2 {
					t.Fatal("mixed origins lost", err)
				}
				if err = copyDB.QueryRow(`SELECT count(*) FROM receipts WHERE instance_id=?`, restored.InstanceID).Scan(&relabeled); err != nil || relabeled != 0 {
					t.Fatal("old receipts relabeled to restored identity", err)
				}
			}
			if !reflect.DeepEqual(bundleBefore, restoreTree(t, bundle.Path)) || !reflect.DeepEqual(sourceBefore, restoreTree(t, f.dir)) {
				t.Fatal("restore changed source or original bundle")
			}
		})
	}
}

func TestProjectHandleBackupPreservesOpaquePredecessorIdentity(t *testing.T) {
	ctx := t.Context()
	f, db := receiptOriginSource(t, 2)
	const projectID = "retained/project name"
	if core.ValidRetainedProjectID(projectID) {
		t.Fatal("fixture must differ from accepted browser session identifiers")
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE project_handles;
		DELETE FROM metadata WHERE key='schema:project_handles';
		INSERT INTO projects VALUES(?,'Retained Opaque',992,'synthetic/opaque');
		INSERT INTO workers VALUES(?,'retained-worker','Retained Worker')`, projectID, projectID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	assertIdentity := func(db *sql.DB) {
		t.Helper()
		var owner, workerProject string
		if err := db.QueryRowContext(ctx, `SELECT p.id,w.project_id FROM projects p
			JOIN workers w ON w.project_id=p.id WHERE w.id='retained-worker'`).Scan(&owner, &workerProject); err != nil ||
			owner != projectID || workerProject != projectID {
			t.Fatalf("retained project identity or worker ownership changed: %q %q %v", owner, workerProject, err)
		}
	}
	destination := filepath.Join(t.TempDir(), "bundles")
	predecessor, err := CreateFromDirectory(ctx, f.dir, destination)
	if err != nil {
		t.Fatal("compatible predecessor source could not be backed up", err)
	}
	predecessorBefore := restoreTree(t, predecessor.Path)
	inactive := filepath.Join(t.TempDir(), "restored-v2")
	if restored, err := Restore(ctx, predecessor.Path, inactive); err != nil || restored.State != "inactive" {
		t.Fatal("predecessor bundle could not be restored inactively", err)
	}
	copyDB, err := openSnapshot(ctx, filepath.Join(inactive, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	assertIdentity(copyDB)
	var version, handleObjects int
	if err = copyDB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		t.Fatalf("restore relabeled the predecessor schema: %d %v", version, err)
	}
	if err = copyDB.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name='project_handles'`).Scan(&handleObjects); err != nil || handleObjects != 0 {
		t.Fatalf("restore silently assigned project handles: %d %v", handleObjects, err)
	}
	if !reflect.DeepEqual(predecessorBefore, restoreTree(t, predecessor.Path)) {
		t.Fatal("restore changed the immutable predecessor bundle")
	}

	upgraded, err := core.Open(ctx, f.dir)
	if err != nil {
		t.Fatal("compatible predecessor did not backfill handles", err)
	}
	defer upgraded.Close()
	assertIdentity(upgraded.DB())
	if handle, err := upgraded.ProjectHandle(ctx, projectID); err != nil || handle != "retained-opaque" {
		t.Fatalf("retained project did not receive its stable canonical handle: %q %v", handle, err)
	}
	current, err := Create(ctx, upgraded, f.dir, destination)
	if err != nil {
		t.Fatal("backup rejected opaque retained identity after backfill", err)
	}
	inactive = filepath.Join(t.TempDir(), "restored-current")
	if restored, err := Restore(ctx, current.Path, inactive); err != nil || restored.State != "inactive" {
		t.Fatal("current bundle could not be restored inactively", err)
	}
	currentDB, err := openSnapshot(ctx, filepath.Join(inactive, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer currentDB.Close()
	assertIdentity(currentDB)
	var handle string
	if err = currentDB.QueryRowContext(ctx, `SELECT handle FROM project_handles WHERE project_id=?`, projectID).Scan(&handle); err != nil || handle != "retained-opaque" {
		t.Fatalf("current restore changed the exact identity handle: %q %v", handle, err)
	}
}

func TestReceiptOriginInventoryAllowsEquivalentIdentifierCase(t *testing.T) {
	ctx := t.Context()
	definition := strings.Replace(strings.Replace(receiptsV2Fixture, "CREATE TABLE receipts", "CREATE TABLE RECEIPTS", 1), ",key TEXT NOT NULL,", ",key TEXT /* retained lookup */ NOT NULL COLLATE BINARY,", 1)
	f, db := receiptOriginSourceWithV2Definition(t, 2, definition)
	if _, err := db.Exec(`ALTER TABLE receipts RENAME COLUMN key TO "KEY"`); err != nil {
		t.Fatal(err)
	}
	before := restoreRows(t, db, `SELECT instance_id, principal_id, project_id, operation, target, key, fingerprint, response_json FROM receipts ORDER BY rowid`)
	if len(before) < 2 {
		t.Fatal("fixture lacks genuine mutation receipts")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(t.TempDir(), "bundles")
	checkBundle := func(source string) {
		t.Helper()
		bundle, err := CreateFromDirectory(ctx, source, backupDir)
		if err != nil {
			t.Fatal("inventory refused the startup-compatible receipt identifiers", err)
		}
		if _, err := Inspect(ctx, bundle.Path); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(t.TempDir(), "inactive")
		if _, err := Restore(ctx, bundle.Path, dest); err != nil {
			t.Fatal(err)
		}
		retained, err := openSnapshot(ctx, filepath.Join(dest, "firecontroller.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer retained.Close()
		var receiptDefinition string
		if err := retained.QueryRow(`SELECT sql FROM sqlite_schema WHERE name='receipts' COLLATE NOCASE`).Scan(&receiptDefinition); err != nil || !strings.Contains(receiptDefinition, "/* retained lookup */ NOT NULL COLLATE BINARY") {
			t.Fatalf("backup lost the explicit default receipt collation: %v", err)
		}
		var name string
		if err := retained.QueryRow(`SELECT name FROM pragma_table_xinfo('receipts') WHERE lower(name)='key'`).Scan(&name); err != nil || name != "KEY" {
			t.Fatalf("backup rewrote retained identifier: %q %v", name, err)
		}
		after := restoreRows(t, retained, `SELECT instance_id, principal_id, project_id, operation, target, key, fingerprint, response_json FROM receipts ORDER BY rowid`)
		if !reflect.DeepEqual(before, after) {
			t.Fatal("restore changed retained receipt identity or bytes")
		}
	}

	// Startup accepts this predecessor and its timestamp migration retains the
	// actual identifier spelling. Both the predecessor and migrated layouts
	// must therefore pass read-only backup validation.
	checkBundle(f.dir)
	started, err := core.Open(ctx, f.dir)
	if err != nil {
		t.Fatal("startup refused the equivalent predecessor identifier", err)
	}
	if err := started.Close(); err != nil {
		t.Fatal(err)
	}
	checkBundle(f.dir)
}

func TestReceiptOriginInventoryRejectsWrongVersionedSchema(t *testing.T) {
	for _, kind := range []string{"v3_missing_timestamp", "v3_wrong_timestamp_default", "v2_missing_origin", "v1_unexpected_origin", "origin_not_in_pk", "origin_wrong_pk_order", "origin_nullable", "origin_wrong_type", "empty_origin"} {
		t.Run(kind, func(t *testing.T) {
			f, db := receiptOriginSource(t, 1)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			bundle, err := CreateFromDirectory(t.Context(), f.dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			if kind == "v2_missing_origin" {
				mutateBundleSQL(t, bundle.Path, `PRAGMA user_version=2`)
			} else {
				ddl := receiptsV2Fixture
				switch kind {
				case "origin_not_in_pk":
					ddl = strings.Replace(ddl, "PRIMARY KEY(instance_id,", "PRIMARY KEY(", 1)
				case "origin_wrong_pk_order":
					ddl = strings.Replace(ddl, "PRIMARY KEY(instance_id,principal_id,", "PRIMARY KEY(principal_id,instance_id,", 1)
				case "origin_nullable":
					ddl = strings.Replace(ddl, "instance_id TEXT NOT NULL", "instance_id TEXT", 1)
				case "origin_wrong_type":
					ddl = strings.Replace(ddl, "instance_id TEXT NOT NULL", "instance_id BLOB NOT NULL", 1)
				}
				query := `ALTER TABLE receipts RENAME TO previous_receipts; ` + ddl + `; INSERT INTO receipts SELECT 'retained-origin',principal_id,project_id,operation,target,key,fingerprint,response_json FROM previous_receipts; DROP TABLE previous_receipts; PRAGMA user_version=2`
				if kind == "v1_unexpected_origin" {
					query += `; PRAGMA user_version=1`
				}
				if kind == "empty_origin" {
					query += `; UPDATE receipts SET instance_id=''`
				}
				if kind == "v3_missing_timestamp" {
					query += `; PRAGMA user_version=3`
				}
				if kind == "v3_wrong_timestamp_default" {
					query += `; ALTER TABLE receipts ADD COLUMN created_at TEXT NOT NULL DEFAULT 'wrong'; PRAGMA user_version=3`
				}
				mutateBundleSQL(t, bundle.Path, query)
			}
			before := restoreTree(t, bundle.Path)
			_, err = Inspect(t.Context(), bundle.Path)
			backupCode(t, err, "backup_invalid")
			destination := filepath.Join(t.TempDir(), "invalid-copy")
			_, err = Restore(t.Context(), bundle.Path, destination)
			backupCode(t, err, "backup_invalid")
			if _, err = os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("invalid receipt schema left a destination")
			}
			if !reflect.DeepEqual(before, restoreTree(t, bundle.Path)) {
				t.Fatal("rejection modified original bundle")
			}
		})
	}
}

func TestReceiptOriginInventoryReservesV1MigrationNameOnly(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			f, db := receiptOriginSource(t, version)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			bundle, err := CreateFromDirectory(t.Context(), f.dir, filepath.Join(t.TempDir(), "bundles"))
			if err != nil {
				t.Fatal(err)
			}
			mutateBundleSQL(t, bundle.Path, "CREATE INDEX Receipts_V2 ON projects(name)")
			_, inspectErr := Inspect(t.Context(), bundle.Path)
			destination := filepath.Join(t.TempDir(), "inactive")
			_, restoreErr := Restore(t.Context(), bundle.Path, destination)
			if version == 2 {
				if inspectErr != nil || restoreErr != nil {
					t.Fatal("v2 does not reserve the old temporary name", inspectErr, restoreErr)
				}
				return
			}
			backupCode(t, inspectErr, "backup_invalid")
			backupCode(t, restoreErr, "backup_invalid")
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Fatal("invalid predecessor left a restore destination", err)
			}
		})
	}
}

func TestProjectHandleBackupRejectsUnstampedNameConflict(t *testing.T) {
	ctx := t.Context()
	_, db := receiptOriginSource(t, 2)
	if _, err := db.ExecContext(ctx, `DROP TABLE project_handles;
		DELETE FROM metadata WHERE key='schema:project_handles';`); err != nil {
		t.Fatal(err)
	}
	if _, err := validateSchema(ctx, db, false); err != nil {
		t.Fatal("compatible unstamped layout was rejected", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX Project_Handles ON projects(name)`); err != nil {
		t.Fatal(err)
	}
	_, err := validateSchema(ctx, db, false)
	backupCode(t, err, "backup_invalid")
}
