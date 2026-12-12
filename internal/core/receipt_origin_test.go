package core

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

const receiptV1DDL = `CREATE TABLE receipts(principal_id TEXT NOT NULL,project_id TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,key TEXT NOT NULL,fingerprint TEXT NOT NULL,response_json TEXT NOT NULL,PRIMARY KEY(principal_id,project_id,operation,target,key))`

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
	for _, q := range []string{`ALTER TABLE receipts RENAME TO receipts_new`, receiptV1DDL, `INSERT INTO receipts SELECT principal_id,project_id,operation,target,key,fingerprint,response_json FROM receipts_new`, `DROP TABLE receipts_new`, `DROP TABLE connector_credentials`, `PRAGMA user_version=1`} {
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
