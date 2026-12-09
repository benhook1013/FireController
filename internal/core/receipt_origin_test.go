package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const receiptV1DDL = `CREATE TABLE receipts(principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL,PRIMARY KEY(principal_id,project_id,operation,target,key))`

func TestReceiptTimestampLexicalChronology(t *testing.T) {
	first := time.Date(2026, time.December, 1, 3, 4, 5, 0, time.FixedZone("offset", 3600))
	whole := ReceiptTimestamp(first)
	fraction := ReceiptTimestamp(first.Add(100 * time.Nanosecond))
	if whole != "2026-12-01T02:04:05.000000000Z" || fraction != "2026-12-01T02:04:05.000000100Z" || whole >= fraction {
		t.Fatalf("unexpected sortable receipt times: %q then %q", whole, fraction)
	}
}

func receiptRows(t *testing.T, db *sql.DB, query string) [][]string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	result := [][]string{}
	for rows.Next() {
		values := make([]string, len(columns))
		scan := make([]any, len(columns))
		for i := range values {
			scan[i] = &values[i]
		}
		if err := rows.Scan(scan...); err != nil {
			t.Fatal(err)
		}
		result = append(result, values)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func receiptCode(t *testing.T, err error, code string) {
	t.Helper()
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

// Start from genuine core mutations, then retain precisely the old supported
// receipt DDL. This avoids depending on the new schema to invent v1 row bytes.
func receiptLegacyFixture(t *testing.T) (string, *Store, Scope, Mutation) {
	t.Helper()
	s, scope, _ := streamFixture(t)
	if _, err := s.DB().Exec(`INSERT INTO project_handles VALUES('project','project')`); err != nil {
		t.Fatal(err)
	}
	mutation := Mutation{Operation: "origin.probe", Target: "resource", Key: "origin-key", Request: map[string]string{"value": "original"}}
	for _, key := range []string{mutation.Key, "second-key"} {
		m := mutation
		m.Key = key
		_, err := s.Mutate(t.Context(), scope, m, func(ctx context.Context, tx *sql.Tx) (any, error) {
			if _, err := tx.ExecContext(ctx, `UPDATE projects SET name='retained history' WHERE id='project'`); err != nil {
				return nil, err
			}
			if err := AppendEvent(ctx, tx, scope, "origin.changed", "resource", 1, map[string]string{"key": key}); err != nil {
				return nil, err
			}
			return map[string]string{"id": "original", "key": key}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Deliberately preserve semantically valid JSON whose exact bytes differ
	// from canonical marshaling, including an escaped Unicode scalar.
	if _, err := s.DB().Exec(`UPDATE receipts SET response_json=? WHERE key=?`, " { \"id\": \"original\", \"literal\": \"\\u03a9\" }\n", mutation.Key); err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, q := range []string{`ALTER TABLE receipts RENAME TO receipts_new`, receiptV1DDL, `INSERT INTO receipts SELECT principal_id,project_id,operation,target,key,fingerprint,response_json FROM receipts_new`, `DROP TABLE receipts_new`, `DROP TABLE connector_credentials`, `DROP INDEX workers_project_display_name`, `DELETE FROM metadata WHERE key='schema:worker_display_order'`, `PRAGMA user_version=1`} {
		if _, err = tx.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var seq int
	var name, path string
	if err = s.DB().QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(path), s, scope, mutation
}

func receiptInactiveMetadata(t *testing.T, s *Store) (string, string) {
	t.Helper()
	origin, current := s.InstanceID(), NewID("instance")
	start := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	finish := time.Now().UTC().Format(time.RFC3339Nano)
	for key, value := range map[string]string{"instance_id": current, "restore:state": "inactive", "restore:source_instance_id": origin, "restore:bundle_id": NewID("backup"), "restore:snapshot_started_at": start, "restore:snapshot_finished_at": finish, "restore:event_sequence": "2"} {
		if _, err := s.DB().Exec(`INSERT INTO metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB().Exec(`UPDATE credentials SET revoked=1`); err != nil {
		t.Fatal(err)
	}
	return origin, current
}

func TestReceiptOriginMigratesV1BytesAndInactiveProvenance(t *testing.T) {
	for _, inactive := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "inactive restore"}[inactive], func(t *testing.T) {
			dir, old, scope, mutation := receiptLegacyFixture(t)
			origin, current := old.InstanceID(), old.InstanceID()
			if inactive {
				origin, current = receiptInactiveMetadata(t, old)
			}
			queries := []string{`SELECT key,value FROM metadata WHERE key<>'schema:worker_display_order' ORDER BY key`, `SELECT * FROM credentials ORDER BY id`, `SELECT * FROM grants ORDER BY credential_id,project_id`, `SELECT * FROM events ORDER BY sequence`, `SELECT * FROM projects ORDER BY id`, `SELECT * FROM workers ORDER BY project_id,id`, `SELECT * FROM sqlite_sequence ORDER BY name`}
			unchanged := make([][][]string, len(queries))
			for i, q := range queries {
				unchanged[i] = receiptRows(t, old.DB(), q)
			}
			rows := receiptRows(t, old.DB(), `SELECT principal_id,project_id,operation,target,key,fingerprint,response_json FROM receipts ORDER BY key`)
			for _, row := range rows {
				if !json.Valid([]byte(row[6])) {
					t.Fatal("legacy receipt fixture must retain valid JSON")
				}
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			s, err := Open(t.Context(), dir)
			finished := time.Now()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if s.InstanceID() != current {
				t.Fatal("migration changed installation identity")
			}
			if got := receiptRows(t, s.DB(), `SELECT principal_id,project_id,operation,target,key,fingerprint,response_json FROM receipts ORDER BY key`); !reflect.DeepEqual(got, rows) {
				t.Fatal("receipt bytes/fingerprints changed")
			}
			if got := receiptRows(t, s.DB(), `SELECT DISTINCT instance_id FROM receipts`); !reflect.DeepEqual(got, [][]string{{origin}}) {
				t.Fatal("predecessor receipts relabeled", got)
			}
			if got := receiptRows(t, s.DB(), `PRAGMA user_version`); !reflect.DeepEqual(got, [][]string{{strconv.Itoa(schemaVersion)}}) {
				t.Fatal("base version not advanced")
			}
			stamps := receiptRows(t, s.DB(), `SELECT DISTINCT created_at FROM receipts`)
			if len(stamps) != 1 {
				t.Fatalf("existing v1 receipt timestamps not backfilled once: %v", stamps)
			}
			at, err := time.Parse(time.RFC3339Nano, stamps[0][0])
			if err != nil || ReceiptTimestamp(at) != stamps[0][0] || at.Before(started) || at.After(finished) {
				t.Fatalf("migration timestamp %q outside [%v, %v] or noncanonical: %v", stamps[0][0], started, finished, err)
			}
			for i, q := range queries {
				if !reflect.DeepEqual(receiptRows(t, s.DB(), q), unchanged[i]) {
					t.Fatalf("non-receipt history changed: %s", q)
				}
			}
			if !inactive {
				result, found, err := s.Replay(t.Context(), scope, mutation)
				if err != nil || !found || string(result) != rows[0][6] {
					t.Fatal("ordinary migrated receipt did not replay exactly", err)
				}
			} else {
				_, _, err := s.Replay(t.Context(), scope, mutation)
				receiptCode(t, err, "unauthorized") // No credential is revived by migration.
			}
			// Reopening the current schema never relabels rows, even with retained restore metadata.
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if got := receiptRows(t, s.DB(), `SELECT DISTINCT instance_id FROM receipts`); !reflect.DeepEqual(got, [][]string{{origin}}) {
				t.Fatal("restart relabeled receipt origin")
			}
			if got := receiptRows(t, s.DB(), `SELECT DISTINCT created_at FROM receipts`); !reflect.DeepEqual(got, stamps) {
				t.Fatalf("restart changed receipt timestamps: got %v, want %v", got, stamps)
			}
		})
	}
}

func TestReceiptOriginCurrentAuthReplayConflictAndIndependentHistory(t *testing.T) {
	s, scope, _ := streamFixture(t)
	m := Mutation{Operation: "origin.probe", Target: "resource", Key: "same-key", Request: "original"}
	fingerprint, err := mutationFingerprint(scope, m)
	if err != nil {
		t.Fatal(err)
	}
	predecessor := NewID("instance")
	if _, err := s.DB().Exec(`INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json) VALUES(?,?,?,?,?,?,?,?)`, predecessor, scope.PrincipalID, scope.ProjectID, m.Operation, m.Target, m.Key, fingerprint, `{"id":"predecessor"}`); err != nil {
		t.Fatal(err)
	}
	prior := receiptRows(t, s.DB(), `SELECT * FROM receipts`)
	if body, found, err := s.Replay(t.Context(), scope, m); err != nil || found || body != nil {
		t.Fatal("predecessor receipt replayed as current", found, err)
	}
	calls := 0
	fn := func(ctx context.Context, tx *sql.Tx) (any, error) {
		calls++
		return map[string]string{"id": "current"}, AppendEvent(ctx, tx, scope, "origin.current", "resource", 1, nil)
	}
	body, err := s.Mutate(t.Context(), scope, m, fn)
	if err != nil || calls != 1 {
		t.Fatal("current key could not coexist", err)
	}
	if replay, err := s.Mutate(t.Context(), scope, m, fn); err != nil || string(replay) != string(body) || calls != 1 {
		t.Fatal("current exact replay repeated mutation", err)
	}
	if replay, found, err := s.Replay(t.Context(), scope, m); err != nil || !found || string(replay) != string(body) {
		t.Fatal("current explicit replay failed", err)
	}
	if got := receiptRows(t, s.DB(), `SELECT * FROM receipts WHERE instance_id='`+predecessor+`'`); !reflect.DeepEqual(got, prior) {
		t.Fatal("current mutation rewrote predecessor receipt")
	}
	if got := receiptRows(t, s.DB(), `SELECT count(*) FROM receipts`); !reflect.DeepEqual(got, [][]string{{"2"}}) {
		t.Fatal("cross-instance key histories collided")
	}
	oldScope := scope
	oldScope.instanceID = predecessor
	_, _, err = s.Replay(t.Context(), oldScope, m)
	receiptCode(t, err, "unauthorized")
	changed := m
	changed.Request = "different"
	_, _, err = s.Replay(t.Context(), scope, changed)
	receiptCode(t, err, "idempotency_conflict")
	otherWorker := scope
	otherWorker.WorkerID = ""
	_, _, err = s.Replay(t.Context(), otherWorker, m)
	receiptCode(t, err, "idempotency_conflict")
	if _, err = s.DB().Exec(`UPDATE grants SET can_write=0 WHERE project_id='project'`); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Replay(t.Context(), scope, changed)
	receiptCode(t, err, "forbidden")
	if _, err = s.DB().Exec(`UPDATE credentials SET revoked=1 WHERE id='credential'`); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Replay(t.Context(), scope, m)
	receiptCode(t, err, "unauthorized")
	if calls != 1 {
		t.Fatal("refusals invoked mutation")
	}
}

func TestReceiptOriginInvalidRestoreAndSQLFailureRollBack(t *testing.T) {
	changes := map[string]string{
		"missing source":        `DELETE FROM metadata WHERE key='restore:source_instance_id'`,
		"empty source":          `UPDATE metadata SET value='' WHERE key='restore:source_instance_id'`,
		"malformed source":      `UPDATE metadata SET value='instance_bad' WHERE key='restore:source_instance_id'`,
		"same source":           `UPDATE metadata SET value=(SELECT value FROM metadata WHERE key='instance_id') WHERE key='restore:source_instance_id'`,
		"unknown field":         `INSERT INTO metadata VALUES('restore:unknown','unrecognized')`,
		"wrong state":           `UPDATE metadata SET value='active' WHERE key='restore:state'`,
		"wrong bundle":          `UPDATE metadata SET value='backup_bad' WHERE key='restore:bundle_id'`,
		"noncanonical time":     `UPDATE metadata SET value='2026-01-01T00:00:00+00:00' WHERE key='restore:snapshot_started_at'`,
		"reversed window":       `UPDATE metadata SET value='2020-01-01T00:00:00Z' WHERE key='restore:snapshot_finished_at'`,
		"negative sequence":     `UPDATE metadata SET value='-1' WHERE key='restore:event_sequence'`,
		"noncanonical sequence": `UPDATE metadata SET value='02' WHERE key='restore:event_sequence'`,
		"empty global instance": `UPDATE metadata SET value='' WHERE key='instance_id'`,
		"malformed global key":  `UPDATE metadata SET value='bad' WHERE key='signing_key'`,
		"missing global key":    `DELETE FROM metadata WHERE key='signing_key'`,
		"copy SQL failure":      `ALTER TABLE receipts RENAME COLUMN response_json TO broken_response`,
		"newer schema":          "PRAGMA user_version=" + strconv.Itoa(schemaVersion+1),
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			dir, old, _, _ := receiptLegacyFixture(t)
			receiptInactiveMetadata(t, old)
			if _, err := old.DB().Exec(change); err != nil {
				t.Fatal(err)
			}
			before := receiptRows(t, old.DB(), `SELECT type,name,sql FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' ORDER BY type,name`)
			rows := receiptRows(t, old.DB(), `SELECT * FROM receipts ORDER BY key`)
			metadata := receiptRows(t, old.DB(), `SELECT * FROM metadata ORDER BY key`)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := Open(t.Context(), dir)
			if s != nil {
				s.Close()
				t.Fatal("invalid migration returned usable store")
			}
			code := "schema_invalid"
			if name == "copy SQL failure" {
				code = "storage_unavailable"
			}
			if name == "newer schema" {
				code = "schema_unsupported"
			}
			receiptCode(t, err, code)
			u := databaseURL(dir + "/firecontroller.sqlite")
			u.RawQuery = "mode=ro"
			db, err := sql.Open("sqlite", u.String())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if !reflect.DeepEqual(before, receiptRows(t, db, `SELECT type,name,sql FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' ORDER BY type,name`)) || !reflect.DeepEqual(rows, receiptRows(t, db, `SELECT * FROM receipts ORDER BY key`)) || !reflect.DeepEqual(metadata, receiptRows(t, db, `SELECT * FROM metadata ORDER BY key`)) {
				t.Fatal("failed migration leaked SQL changes")
			}
			version := "1"
			if name == "newer schema" {
				version = strconv.Itoa(schemaVersion + 1)
			}
			if got := receiptRows(t, db, `PRAGMA user_version`); !reflect.DeepEqual(got, [][]string{{version}}) {
				t.Fatal("failed migration advanced base version")
			}
		})
	}
}

func TestNegativeBaseSchemaVersionLeavesPredecessorUnchanged(t *testing.T) {
	dir, old, _, _ := receiptLegacyFixture(t)
	queries := []string{`SELECT sql FROM sqlite_schema WHERE type='table' AND name='receipts'`, `SELECT * FROM receipts ORDER BY key`, `PRAGMA user_version`}
	if _, err := old.DB().Exec(`PRAGMA user_version=-1`); err != nil {
		t.Fatal(err)
	}
	want := make([][][]string, len(queries))
	for i, query := range queries {
		want[i] = receiptRows(t, old.DB(), query)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	opened, err := Open(t.Context(), dir)
	if err == nil {
		opened.Close()
		t.Fatal("opened predecessor with an invalid version")
	}
	receiptCode(t, err, "schema_unsupported")
	db, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, query := range queries {
		if got := receiptRows(t, db, query); !reflect.DeepEqual(got, want[i]) {
			t.Fatalf("rejected version changed predecessor state through %s: %v", query, got)
		}
	}
}

func TestReceiptTimestampMigrationAndReplay(t *testing.T) {
	for _, layout := range []struct {
		name    string
		renamed bool
	}{{"created by v2", false}, {"upgraded by v2 from v1", true}} {
		t.Run(layout.name, func(t *testing.T) {
			testReceiptTimestampMigrationAndReplay(t, layout.renamed)
		})
	}
}

// The receipt table definitions from version two (179bc9cd), not from the
// current schema or validator. Its v1 upgrader created receipts_v2 and then
// renamed it, which makes SQLite store a quoted destination table name.
const historicalReceiptV2DDL = `(instance_id TEXT NOT NULL,principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL,PRIMARY KEY(instance_id,principal_id,project_id,operation,target,key))`

func testReceiptTimestampMigrationAndReplay(t *testing.T, renamed bool) {
	s, scope, _ := streamFixture(t)
	if _, err := s.DB().Exec(`INSERT INTO project_handles VALUES('project','project')`); err != nil {
		t.Fatal(err)
	}
	var seq int
	var name, path string
	if err := s.DB().QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	m := Mutation{Operation: "receipt.timestamp", Target: "target", Key: "same-key"}
	calls := 0
	apply := func(context.Context, *sql.Tx) (any, error) {
		calls++
		return map[string]string{"value": "exact bytes"}, nil
	}
	start := time.Now()
	original, err := s.Mutate(t.Context(), scope, m, apply)
	mutationFinish := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	readTimestamp := func(store *Store) string {
		t.Helper()
		var stamp string
		if err := store.DB().QueryRow(`SELECT created_at FROM receipts WHERE key=?`, m.Key).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		return stamp
	}
	stamp := readTimestamp(s)
	at, parseErr := time.Parse(time.RFC3339Nano, stamp)
	if parseErr != nil || stamp != ReceiptTimestamp(at) || at.Before(start) || at.After(mutationFinish) {
		t.Fatalf("new receipt timestamp outside mutation window: %q", stamp)
	}
	got, err := s.Mutate(t.Context(), scope, m, apply)
	if err != nil || string(got) != string(original) || readTimestamp(s) != stamp || calls != 1 {
		t.Fatalf("exact replay changed the timestamp, response or callback: %d %s %v", calls, got, err)
	}
	const copyReceipt = `(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json)
		SELECT instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json FROM timestamped_receipts`
	oldName, rename := "receipts", ""
	if renamed {
		oldName, rename = "receipts_v2", "ALTER TABLE receipts_v2 RENAME TO receipts;"
	}
	if _, err := s.DB().Exec(`ALTER TABLE receipts RENAME TO timestamped_receipts;
		CREATE TABLE ` + oldName + historicalReceiptV2DDL + `;
		INSERT INTO ` + oldName + copyReceipt + `;
		DROP TABLE timestamped_receipts;
		` + rename + `
		DROP TABLE connector_credentials;
		DROP INDEX workers_project_display_name;
		DELETE FROM metadata WHERE key='schema:worker_display_order';
		PRAGMA user_version=2;
		CREATE INDEX legacy_receipt_lookup ON receipts(key)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	migrationStart := time.Now()
	opened, err := Open(t.Context(), filepath.Dir(path))
	migrationFinish := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	var version int
	if err := opened.DB().QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("base v2 was not upgraded: version=%d err=%v", version, err)
	}
	if got := receiptRows(t, opened.DB(), `SELECT name FROM pragma_index_list('receipts') WHERE origin='c'`); !reflect.DeepEqual(got, [][]string{{"legacy_receipt_lookup"}}) {
		t.Fatalf("timestamp migration discarded an ordinary lookup index: %v", got)
	}
	migratedStamp := readTimestamp(opened)
	migratedAt, parseErr := time.Parse(time.RFC3339Nano, migratedStamp)
	if parseErr != nil || migratedStamp != ReceiptTimestamp(migratedAt) || migratedAt.Before(migrationStart) || migratedAt.After(migrationFinish) {
		t.Fatalf("legacy receipt was not stamped at migration: %q", migratedStamp)
	}
	replayed, found, err := opened.Replay(t.Context(), scope, m)
	if err != nil || !found || string(replayed) != string(original) || readTimestamp(opened) != migratedStamp {
		t.Fatalf("migration changed the response or replay refreshed timestamp: %s %v", replayed, err)
	}
}

func TestReceiptSchemaRefusesUnsupportedTriggerBeforeTimestampMigration(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`ALTER TABLE receipts DROP COLUMN created_at;
		DROP TABLE connector_credentials;
		INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json)
			VALUES('retained-instance','retained-principal','retained-project','test.write','target','guard-key','guard-fingerprint','{}');
		CREATE TRIGGER retained_receipt_guard AFTER UPDATE ON RECEIPTS
			BEGIN SELECT RAISE(ABORT, 'receipt updated before validation'); END;
		PRAGMA user_version=2`); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), dir)
	if reopened != nil {
		defer reopened.Close()
		t.Fatal("startup accepted an unsupported receipt trigger")
	}
	receiptCode(t, err, "schema_invalid")
	u := databaseURL(filepath.Join(dir, "firecontroller.sqlite"))
	u.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := receiptRows(t, db, `SELECT (SELECT user_version FROM pragma_user_version),
		(SELECT count(*) FROM pragma_table_info('receipts') WHERE name='created_at'),
		(SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name='retained_receipt_guard'),
		(SELECT count(*) FROM receipts WHERE key='guard-key' AND fingerprint='guard-fingerprint' AND response_json='{}')`); !reflect.DeepEqual(got, [][]string{{"2", "0", "1", "1"}}) {
		t.Fatalf("refused migration changed the retained receipt schema: %v", got)
	}
}

func TestReceiptSchemaStartupRequiresStampedTimestamp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var stamp int
	if err = s.DB().QueryRow(`PRAGMA user_version`).Scan(&stamp); err != nil || stamp != schemaVersion {
		_ = s.Close()
		t.Fatalf("fresh database has version %d, want %d: %v", stamp, schemaVersion, err)
	}
	if _, err = s.DB().Exec(`ALTER TABLE receipts DROP COLUMN created_at`); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(t.Context(), dir)
	if s != nil {
		_ = s.Close()
		t.Fatal("startup accepted a missing stamped receipt timestamp")
	}
	receiptCode(t, err, "schema_invalid")
	u := databaseURL(filepath.Join(dir, "firecontroller.sqlite"))
	u.RawQuery = "mode=ro"
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := receiptRows(t, db, `SELECT (SELECT user_version FROM pragma_user_version),
		(SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='connector_credentials'),
		(SELECT count(*) FROM pragma_table_info('receipts') WHERE name='created_at')`); !reflect.DeepEqual(got, [][]string{{strconv.Itoa(stamp), "1", "0"}}) {
		t.Fatalf("refused startup changed the retained schema: %v", got)
	}
}

func TestReceiptSchemaRetainsNonUniqueIndex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB().Exec(`CREATE INDEX receipt_time_lookup ON receipts(created_at)`); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := receiptRows(t, s.DB(), `SELECT name FROM pragma_index_list('receipts') WHERE origin='c'`); !reflect.DeepEqual(got, [][]string{{"receipt_time_lookup"}}) {
		t.Fatalf("ordinary non-unique index not retained: %v", got)
	}
}

func TestReceiptSchemaRequiresBinaryIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, ddl string
		valid     bool
	}{
		{"canonical", receiptCurrentTable, true},
		{"explicit default column collation", strings.Replace(receiptCurrentTable, "key TEXT NOT NULL", "key TEXT NOT NULL COLLATE BINARY", 1), true},
		{"explicit default before null check", strings.Replace(receiptCurrentTable, "key TEXT NOT NULL", `key TEXT COLLATE "binary" NOT NULL`, 1), true},
		{"multiple column collations", strings.Replace(receiptCurrentTable, "key TEXT NOT NULL", "key TEXT COLLATE BINARY NOT NULL COLLATE BINARY", 1), false},
		{"wrong default after explicit binary", strings.Replace(receiptCurrentTable, "key TEXT NOT NULL", "key TEXT COLLATE BINARY NOT NULL COLLATE NOCASE", 1), false},
		{"column collation", strings.Replace(receiptCurrentTable, "key TEXT NOT NULL", "key TEXT COLLATE RTRIM NOT NULL", 1), false},
		{"primary collation", strings.Replace(receiptCurrentTable, "target,key))", "target,key COLLATE RTRIM))", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err = db.Exec(tc.ddl); err != nil {
				t.Fatal(err)
			}
			err = ValidateRetainedReceiptSchema(t.Context(), db, schemaVersion)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				receiptCode(t, err, "schema_invalid")
			}
		})
	}
}

func TestReceiptSchemaAcceptsFormattedPredecessorBeforeAndAfterAddColumn(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	definition := `create table [RECEIPTS] ` + strings.ReplaceAll(strings.ReplaceAll(strings.Replace(receiptV2Columns, "key TEXT NOT NULL", "key TEXT /* retained key */ NOT NULL -- retained default\n COLLATE BINARY", 1), "key", `"key"`), ",", ",\n  ")
	if _, err := db.Exec(definition); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRetainedReceiptSchema(t.Context(), db, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE receipts ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRetainedReceiptSchema(t.Context(), db, 3); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptSchemaOnlyAllowsOrdinaryLookupIndexes(t *testing.T) {
	for _, tc := range []struct{ name, definition string }{
		{"expression", `CREATE INDEX fixture_receipt_index ON receipts((1))`},
		{"partial", `CREATE INDEX fixture_receipt_index ON receipts(created_at) WHERE created_at IS NOT NULL`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// Harmless locally authored schema fixtures on an empty database;
			// inspect only index metadata, never perform an affected write.
			for _, definition := range []string{receiptCurrentTable, tc.definition} {
				if _, err := db.Exec(definition); err != nil {
					t.Fatal(err)
				}
			}
			receiptCode(t, ValidateRetainedReceiptSchema(t.Context(), db, 3), "schema_invalid")
		})
	}
}

func TestReceiptSchemaReservesTimestampColumnInDatabaseEncoding(t *testing.T) {
	for _, encoding := range []struct {
		name          string
		bytesPerASCII int
	}{{"UTF-8", 1}, {"UTF-16le", 2}, {"UTF-16be", 2}} {
		t.Run(encoding.name, func(t *testing.T) {
			for _, extra := range []int{0, 1} {
				db, err := sql.Open("sqlite", ":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err = db.Exec("PRAGMA encoding='" + encoding.name + "'"); err != nil {
					t.Fatal(err)
				}
				prefix := "CREATE TABLE receipts"
				limit := maxRetainedReceiptDefinitionBytes / encoding.bytesPerASCII
				spaces := limit - len(prefix+receiptV2Columns+", "+receiptTimestampDefinition) + extra
				if _, err = db.Exec(prefix + strings.Repeat(" ", spaces) + receiptV2Columns); err != nil {
					t.Fatal(err)
				}
				var size int
				if err = db.QueryRow("SELECT length(CAST(sql AS BLOB)) FROM sqlite_schema WHERE name='receipts'").Scan(&size); err != nil {
					t.Fatal(err)
				}
				if size != (len(prefix+receiptV2Columns)+spaces)*encoding.bytesPerASCII {
					t.Fatalf("unexpected fixture size: %d bytes", size)
				}
				err = ValidateRetainedReceiptSchema(t.Context(), db, 2)
				if extra != 0 {
					receiptCode(t, err, "schema_invalid")
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err = db.Exec("ALTER TABLE receipts ADD COLUMN " + receiptTimestampDefinition); err != nil {
					t.Fatal(err)
				}
				if err = ValidateRetainedReceiptSchema(t.Context(), db, 3); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestReceiptSchemaChecksRetainedTriggerDependencies(t *testing.T) {
	for _, tc := range []struct {
		name, ddl string
		refuse    bool
	}{
		{"view only", `CREATE VIEW receipt_shape AS SELECT * FROM receipts`, true},
		{"direct", `CREATE TRIGGER audit_insert AFTER INSERT ON audit BEGIN SELECT key FROM [ReCeIpTs]; END`, true},
		{"quoted legacy relation", `CREATE TRIGGER audit_insert AFTER INSERT ON audit BEGIN SELECT key FROM 'Receipts'; END`, true},
		{"view chain", `CREATE VIEW receipt_keys AS SELECT * FROM receipts;
			CREATE VIEW "lookup keys" AS SELECT key FROM receipt_keys;
			CREATE TRIGGER audit_insert AFTER INSERT ON audit BEGIN SELECT key FROM "lookup keys"; END`, true},
		{"unrelated", `CREATE VIEW retained_unrelated AS SELECT id FROM audit_receipts;
			CREATE VIEW retained_explicit AS SELECT "key",/* retained */ response_json FROM [ReCeIpTs];
			CREATE VIEW retained_chain AS SELECT * FROM retained_explicit;
			CREATE TRIGGER audit_insert AFTER INSERT ON audit BEGIN
			INSERT INTO audit_receipts SELECT NEW.id; -- receipts is not a reference here
		END`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			ctx := t.Context()
			db, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.DB().ExecContext(ctx, `ALTER TABLE receipts DROP COLUMN created_at;
				DROP TABLE connector_credentials;
				DROP INDEX workers_project_display_name;
				DELETE FROM metadata WHERE key='schema:worker_display_order';
				PRAGMA user_version=2;
				CREATE INDEX receipt_lookup ON receipts(key);
				CREATE TABLE audit(id TEXT);
				CREATE TABLE audit_receipts(id TEXT);`+tc.ddl); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			migrated, err := Open(ctx, dir)
			if tc.refuse {
				if migrated != nil {
					migrated.Close()
					t.Fatal("startup admitted an unverified receipt dependency")
				}
				receiptCode(t, err, "schema_invalid")
				retained, err := sql.Open("sqlite", filepath.Join(dir, "firecontroller.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				defer retained.Close()
				if got := receiptRows(t, retained, `SELECT user_version,
					(SELECT count(*) FROM pragma_table_info('receipts') WHERE name='created_at'),
					(SELECT count(*) FROM sqlite_schema WHERE name IN ('audit_insert','receipt_shape'))
					FROM pragma_user_version`); !reflect.DeepEqual(got, [][]string{{"2", "0", "1"}}) {
					t.Fatalf("refused migration changed version or schema: %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer migrated.Close()
			if _, err := migrated.DB().ExecContext(ctx, `INSERT INTO audit VALUES('retained')`); err != nil {
				t.Fatal(err)
			}
			if got := receiptRows(t, migrated.DB(), `SELECT id FROM audit_receipts`); !reflect.DeepEqual(got, [][]string{{"retained"}}) {
				t.Fatalf("unrelated trigger no longer works: %v", got)
			}
			if got := receiptRows(t, migrated.DB(), `SELECT name FROM pragma_table_info('retained_chain') ORDER BY cid`); !reflect.DeepEqual(got, [][]string{{"key"}, {"response_json"}}) {
				t.Fatalf("explicit-column view result changed: %v", got)
			}
			if got := receiptRows(t, migrated.DB(), `SELECT id FROM retained_unrelated`); !reflect.DeepEqual(got, [][]string{{"retained"}}) {
				t.Fatalf("unrelated view no longer works: %v", got)
			}
			if got := receiptRows(t, migrated.DB(), `SELECT name FROM pragma_index_list('receipts') WHERE origin='c'`); !reflect.DeepEqual(got, [][]string{{"receipt_lookup"}}) {
				t.Fatalf("ordinary receipt index changed: %v", got)
			}
		})
	}
}
