package backup

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const receiptsV1Fixture = `CREATE TABLE receipts(principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL,PRIMARY KEY(principal_id,project_id,operation,target,key))`

// Reconstruct the authentic predecessor layout after closing its actual owner.
// This never calls core.Open on a historical snapshot or migrates it to inspect.
func preFloorReceiptOriginSource(t *testing.T, version int) (*restoreFixture, *sql.DB) {
	t.Helper()
	f := newRestoreFixture(t)
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if version == 3 {
		if _, err = db.Exec(`DROP TABLE connector_credentials; PRAGMA user_version=3`); err != nil {
			t.Fatal(err)
		}
		return f, db
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`ALTER TABLE receipts RENAME TO previous_receipts`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(receiptsV1Fixture); err != nil {
		t.Fatal(err)
	}
	columns := "principal_id,project_id,operation,target,key,fingerprint,response_json"
	if _, err = tx.Exec(`INSERT INTO receipts(` + columns + `) SELECT ` + columns + ` FROM previous_receipts`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`DROP TABLE previous_receipts; DROP TABLE connector_credentials; PRAGMA user_version=` + fmt.Sprint(version)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return f, db
}

func TestReceiptOriginBackupInspectRestoreWithoutRelabeling(t *testing.T) {
	f := newRestoreFixture(t)
	db := f.store.DB()
	// Identical old mutation key dimensions can coexist across origins.
	const response = ` { "literal":"<retained> & 雪", "revision":0 } `
	_, err := db.Exec(`INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json,created_at)
		SELECT ?,principal_id,project_id,operation,target,key,fingerprint,?,? FROM receipts LIMIT 1`,
		core.NewID("instance"), response, core.ReceiptTimestamp(time.Unix(1_800_000_000, 123)))
	if err != nil {
		t.Fatal(err)
	}
	before := restoreRows(t, db, `SELECT * FROM receipts ORDER BY rowid`)
	if len(before) < 2 {
		t.Fatal("fixture lacks genuine mutation receipts")
	}
	var oldKey string
	if err := db.QueryRow(`SELECT value FROM metadata WHERE key='signing_key'`).Scan(&oldKey); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	bundle, err := CreateFromDirectory(t.Context(), f.dir, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatal("current source rejected", err)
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
	if err = copyDB.QueryRow(`PRAGMA user_version`).Scan(&copiedVersion); err != nil || copiedVersion != 7 {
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
		t.Fatal("original receipt origin unavailable", err)
	}
	var active int
	if err = copyDB.QueryRow(`SELECT count(*) FROM credentials WHERE revoked!=1`).Scan(&active); err != nil || active != 0 {
		t.Fatal("restored access survived", err)
	}
	var origins, relabeled int
	if err = copyDB.QueryRow(`SELECT count(DISTINCT instance_id) FROM receipts`).Scan(&origins); err != nil || origins != 2 {
		t.Fatal("mixed origins lost", err)
	}
	if err = copyDB.QueryRow(`SELECT count(*) FROM receipts WHERE instance_id=?`, restored.InstanceID).Scan(&relabeled); err != nil || relabeled != 0 {
		t.Fatal("old receipts relabeled to restored identity", err)
	}
	if !reflect.DeepEqual(bundleBefore, restoreTree(t, bundle.Path)) || !reflect.DeepEqual(sourceBefore, restoreTree(t, f.dir)) {
		t.Fatal("restore changed source or original bundle")
	}
}

func TestReceiptOriginInventoryRejectsWrongVersionedSchema(t *testing.T) {
	f := newRestoreFixture(t)
	var ddl string
	if err := f.store.DB().QueryRow(`SELECT sql FROM sqlite_schema WHERE name='receipts'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if rows := restoreRows(t, f.store.DB(), `SELECT instance_id FROM receipts LIMIT 1`); len(rows) != 1 || rows[0][0] != f.store.InstanceID() {
		t.Fatal("fixture must retain a genuine current receipt")
	}
	bundle := restoreBundle(t, f)
	if _, err := Inspect(t.Context(), bundle.Path); err != nil {
		t.Fatalf("current receipt prerequisite failed inspection: %v", err)
	}

	const columnsAfterOrigin = "principal_id,project_id,operation,target,key,fingerprint,response_json,created_at"
	const allColumns = "instance_id," + columnsAfterOrigin
	rebuild := func(definition, columns string) string {
		if definition == ddl {
			t.Fatal("receipt definition was not mutated")
		}
		return `ALTER TABLE receipts RENAME TO previous_receipts; ` + definition +
			`; INSERT INTO receipts(` + columns + `) SELECT ` + columns + ` FROM previous_receipts; DROP TABLE previous_receipts`
	}
	for _, tc := range []struct{ name, statement string }{
		{"missing_timestamp", `ALTER TABLE receipts DROP COLUMN created_at`},
		{"wrong_timestamp_default", rebuild(strings.Replace(ddl, "DEFAULT ''", "DEFAULT 'wrong'", 1), allColumns)},
		{"missing_origin", rebuild(strings.NewReplacer("instance_id TEXT NOT NULL,", "", "PRIMARY KEY(instance_id,", "PRIMARY KEY(").Replace(ddl), columnsAfterOrigin)},
		{"unexpected_origin_column", `ALTER TABLE receipts ADD COLUMN unexpected_origin TEXT NOT NULL DEFAULT ''`},
		{"origin_not_in_pk", rebuild(strings.Replace(ddl, "PRIMARY KEY(instance_id,", "PRIMARY KEY(", 1), allColumns)},
		{"origin_wrong_pk_order", rebuild(strings.Replace(ddl, "PRIMARY KEY(instance_id,principal_id,", "PRIMARY KEY(principal_id,instance_id,", 1), allColumns)},
		{"origin_nullable", rebuild(strings.Replace(ddl, "instance_id TEXT NOT NULL", "instance_id TEXT", 1), allColumns)},
		{"origin_wrong_type", rebuild(strings.Replace(ddl, "instance_id TEXT NOT NULL", "instance_id BLOB NOT NULL", 1), allColumns)},
		{"empty_origin", `UPDATE receipts SET instance_id=''`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertResealedSchemaRefused(t, restoreModifiedBundle(t, bundle, tc.statement))
		})
	}
}

func assertResealedSchemaRefused(t *testing.T, path string) {
	t.Helper()
	if _, err := inspectBundleIntegrity(t.Context(), path); err != nil {
		t.Fatalf("mutated bundle did not pass byte-integrity checks: %v", err)
	}
	assertSharedProjectBundleRefused(t, path)
}
