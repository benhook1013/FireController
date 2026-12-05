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
