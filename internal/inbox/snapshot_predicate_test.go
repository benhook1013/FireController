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
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE inbox_messages(id TEXT, sender_worker_id TEXT, recipient_worker_id TEXT, body TEXT, created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id       string
		sender   any
		readable bool
	}{
		{"1", "worker", true},
		{"retained-root_123", "_sender", true},
		{"controller-notice", nil, true},
		{"_unreadable", "worker", false},
		{"retained-root", "", false},
	} {
		if _, err := db.ExecContext(t.Context(), `DELETE FROM inbox_messages`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO inbox_messages VALUES(?, ?, '_retained-recipient', 'Original message', '2026-10-15T00:00:00Z')`, tc.id, tc.sender); err != nil {
			t.Fatal(err)
		}
		if err := validateRetainedMessages(t.Context(), db); (err == nil) != tc.readable {
			t.Fatalf("retained eventless message ID %q, readable=%t: %v", tc.id, tc.readable, err)
		}
	}
}

func TestInboxReceiptRevisionRejectsFractionWithoutOtherGuards(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// These are isolated SQL values, not stored receipt or backup rows.
	const probe = `SELECT (` + invalidInboxReceiptState + `)
		FROM (SELECT ? AS revision, 1 AS seen, 1 AS acknowledged) r`
	for _, tc := range []struct {
		revision any
		invalid  bool
	}{{2, false}, {2.5, true}} {
		var invalid bool
		if err := db.QueryRowContext(t.Context(), probe, tc.revision).Scan(&invalid); err != nil || invalid != tc.invalid {
			t.Fatalf("receipt revision %v: invalid=%t, want %t (%v)", tc.revision, invalid, tc.invalid, err)
		}
	}
}

func TestNativeWorkerHandlingProofUsesAllocatedCutover(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const probe = `SELECT COALESCE((` + missingNativeWorkerHandling + `),0)
		FROM (SELECT ? AS send_seq, ? AS seen_seq, ? AS ack_seq, ? AS revision, ? AS acknowledged) r`
	const cutoff = 10
	for _, tc := range []struct {
		name            string
		send, seen, ack any
		rev, flag       int
		missing         bool
	}{
		{"legacy at boundary", 10, nil, nil, 2, 1, false},
		{"first native unread", 11, nil, nil, 1, 0, false},
		{"native direct ACK", 11, nil, 12, 2, 1, false},
		{"native seen", 11, 12, nil, 2, 0, false},
		{"native seen then ACK", 11, 12, 13, 3, 1, false},
		{"seen proof absent", 11, nil, nil, 2, 0, true},
		{"direct ACK proof absent", 11, nil, nil, 2, 1, true},
		{"earlier proof absent", 11, nil, 13, 3, 1, true},
		{"final proof absent", 11, 12, nil, 3, 1, true},
		{"no replayable send", nil, nil, nil, 2, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var missing bool
			if err := db.QueryRowContext(t.Context(), probe, cutoff, tc.send, tc.seen, tc.ack, tc.rev, tc.flag).Scan(&missing); err != nil || missing != tc.missing {
				t.Fatalf("missing=%t, want %t (%v)", missing, tc.missing, err)
			}
		})
	}
}
