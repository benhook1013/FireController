package inbox

import (
	"database/sql"
	"testing"
)

func TestControllerAckPredicateRequiresFlagAtSameRevision(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Use the production SQL clause, but omit unrelated seen history and its
	// independent invariant so they cannot explain this decision.
	const probe = `SELECT CASE WHEN (` + controllerAckReceiptMismatch + `) THEN 1 ELSE 0 END
		FROM (SELECT 'message.acknowledged' AS event_type, 2 AS revision) e
		CROSS JOIN (SELECT ? AS acknowledged, 2 AS revision) r`
	for _, acknowledged := range []bool{false, true} {
		var mismatch bool
		if err := db.QueryRowContext(t.Context(), probe, acknowledged).Scan(&mismatch); err != nil || mismatch == acknowledged {
			t.Fatalf("same-revision ACK with flag=%v: mismatch=%v err=%v", acknowledged, mismatch, err)
		}
	}
}

func TestRetainedMessageIDsMatchInboxClientGrammar(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE inbox_messages(id TEXT, body TEXT, created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id       string
		readable bool
	}{
		{"1", true},
		{"retained-root_123", true},
		{"_unreadable", false},
	} {
		if _, err := db.ExecContext(t.Context(), `DELETE FROM inbox_messages`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO inbox_messages VALUES(?, 'Original message', '2026-10-15T00:00:00Z')`, tc.id); err != nil {
			t.Fatal(err)
		}
		if err := validateRetainedMessages(t.Context(), db); (err == nil) != tc.readable {
			t.Fatalf("retained eventless message ID %q, readable=%t: %v", tc.id, tc.readable, err)
		}
	}
}
