package inbox

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

type preparedWorkReader struct {
	tx                                  *sql.Tx
	graph, native, receipts, rootChecks int
}

func (r *preparedWorkReader) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	switch {
	case strings.HasPrefix(query, "WITH RECURSIVE ancestry"):
		r.graph++
		if rootProved, _ := args[6].(bool); !rootProved {
			r.rootChecks++
		}
	case strings.HasPrefix(query, "SELECT sequence,conversation_id"):
		r.native++
	case strings.HasPrefix(query, "SELECT worker_id,seen"):
		r.receipts++
	}
	return r.tx.QueryRowContext(ctx, query, args...)
}

func preparedMessageWorkFixture(t *testing.T) (*core.Store, []PreparedMessage) {
	t.Helper()
	ctx := t.Context()
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"INSERT INTO projects(id,name,github_repository_id,repository) VALUES('p','Project',1,'example/project')",
		"INSERT INTO workers(project_id,id,name) VALUES('p','alice','Alice'),('p','bob','Bob')",
	} {
		if _, err := store.DB().ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	const n = 6
	items := make([]PreparedMessage, n)
	for i := range items {
		items[i] = PreparedMessage{
			SourceKey:      fmt.Sprintf("literal %d", i),
			SenderWorkerID: "alice", RecipientWorkerID: "bob",
			Body: "  Original <text> 雪\n", CreatedAt: "2024-02-03T04:05:06.123456789+13:00",
		}
		if i > 0 {
			items[i].ReplyToSourceKey = items[i-1].SourceKey
		}
		if i%2 == 1 {
			items[i].SenderWorkerID, items[i].RecipientWorkerID = items[i].RecipientWorkerID, items[i].SenderWorkerID
		}
	}
	return store, items
}

func preparedMessageWorkID(i int) (string, string) {
	if i == 0 {
		return "m0", ""
	}
	return fmt.Sprintf("m%d", i), fmt.Sprintf("m%d", i-1)
}

func TestPreparedMessageBatchReusesAncestryAcrossOrdinaryChains(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	n := len(items)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	fresh := NewPreparedMessageBatch(tx, "p")
	freshReads := &preparedWorkReader{tx: tx}
	fresh.reader = freshReads
	for i, item := range items {
		message, parent := preparedMessageWorkID(i)
		if err := fresh.Insert(ctx, message, "conversation", parent, item); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if freshReads.graph != 1 {
		t.Fatalf("fresh recursive proofs=%d, want 1", freshReads.graph)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx, err = store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	retained := NewPreparedMessageBatch(tx, "p")
	retainedReads := &preparedWorkReader{tx: tx}
	retained.reader = retainedReads
	for i, item := range items {
		message, parent := preparedMessageWorkID(i)
		if err := retained.ValidateSnapshot(ctx, message, "conversation", parent, item); err != nil {
			t.Fatalf("retained %d: %v", i, err)
		}
	}
	if retainedReads.graph != 1 || retainedReads.native != n || retainedReads.receipts != n {
		t.Fatalf("retained graph/native/receipt reads=%d/%d/%d, want 1/%d/%d",
			retainedReads.graph, retainedReads.native, retainedReads.receipts, n, n)
	}
	unshared := &preparedWorkReader{tx: tx}
	for i, item := range items {
		message, parent := preparedMessageWorkID(i)
		if err := ValidatePreparedMessageSnapshot(ctx, unshared, "p", message, "conversation", parent, item); err != nil {
			t.Fatalf("unshared retained %d: %v", i, err)
		}
	}
	if unshared.graph != n || unshared.rootChecks != n || unshared.native != n || unshared.receipts != n {
		t.Fatalf("unshared graph/root/native/receipt reads=%d/%d/%d/%d, want %d/%d/%d/%d",
			unshared.graph, unshared.rootChecks, unshared.native, unshared.receipts, n, n, n, n)
	}

}

func TestPreparedMessageBatchRechecksReceiptWithCachedParent(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	fresh := NewPreparedMessageBatch(tx, "p")
	for i, item := range items[:2] {
		message, parent := preparedMessageWorkID(i)
		if err := fresh.Insert(ctx, message, "conversation", parent, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx, `UPDATE inbox_recipient_state SET revision=4 WHERE project_id='p' AND message_id='m1'`); err != nil {
		t.Fatal(err)
	}
	read, err := store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	batch := NewPreparedMessageBatch(read, "p")
	reader := &preparedWorkReader{tx: read}
	batch.reader = reader
	if err := batch.ValidateSnapshot(ctx, "m0", "conversation", "", items[0]); err != nil {
		t.Fatal("root validation:", err)
	}
	if err := batch.ValidateSnapshot(ctx, "m1", "conversation", "m0", items[1]); err == nil {
		t.Fatal("cached ancestry skipped the child's receipt check")
	}
	if reader.graph != 1 || reader.native != 2 || reader.receipts != 2 {
		t.Fatalf("graph/native/receipt reads=%d/%d/%d, want 1/2/2", reader.graph, reader.native, reader.receipts)
	}
}

// Inspect the SQL the first selected reply actually runs, not just the number
// of SQL statements. Sibling replies must not be visited to count roots.
type preparedRootPlanReader struct {
	tx   *sql.Tx
	t    *testing.T
	root bool
}

func (r *preparedRootPlanReader) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	if strings.HasPrefix(q, "WITH RECURSIVE ancestry") {
		if proved, _ := args[6].(bool); proved {
			r.t.Fatal("expected cold root proof")
		}
		rows, err := r.tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			r.t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				r.t.Fatal(err)
			}
			if strings.Contains(detail, "SEARCH inbox_messages USING INDEX inbox_conversation_roots (project_id=? AND conversation_id=?)") {
				r.root = true
			}
			if strings.Contains(detail, "inbox_conversation_page") {
				r.t.Fatal("root proof scanned sibling range:", detail)
			}
		}
		if err := rows.Err(); err != nil {
			r.t.Fatal(err)
		}
	}
	return r.tx.QueryRowContext(ctx, q, args...)
}

func TestPreparedMessageColdRootProofSkipsSiblingRange(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := InsertPreparedMessage(ctx, tx, "p", "m0", "conversation", "", items[0]); err != nil {
		t.Fatal(err)
	}
	// Seed ordinary sibling rows in one statement to keep fixture cost low.
	if _, err := tx.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<1024)
 INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at)
 SELECT 'p','sibling-'||x,'conversation','alice','bob','m0','fixture sibling','2024-02-02T15:05:06Z' FROM n`); err != nil {
		t.Fatal(err)
	}
	proof := NewPreparedMessageBatch(tx, "p")
	reader := &preparedRootPlanReader{tx: tx, t: t}
	proof.reader = reader
	if err := proof.Insert(ctx, "selected", "conversation", "m0", items[1]); err != nil {
		t.Fatal(err)
	}
	if !reader.root {
		t.Fatal("cold root proof did not use the sparse index")
	}
	// The index stays non-unique so duplicate roots are still checked as
	// retained corruption, rather than silently prevented only after upgrade.
	if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,body,created_at)
 VALUES('p','duplicate','conversation','alice','bob','fixture duplicate','2024-02-02T15:05:06Z')`); err != nil {
		t.Fatal(err)
	}
	if err := NewPreparedMessageBatch(tx, "p").Insert(ctx, "blocked", "conversation", "m0", items[1]); err == nil {
		t.Fatal("cold proof accepted duplicate roots")
	}
}
