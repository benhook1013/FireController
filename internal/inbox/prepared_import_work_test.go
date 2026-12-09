package inbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

type preparedWorkReader struct {
	tx                       *sql.Tx
	graph, facts, rootChecks int
	lastGraphCache           string
	inspectGraph             func(*sql.Row)
}

func (r *preparedWorkReader) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	switch {
	case strings.HasPrefix(query, "WITH RECURSIVE ancestry"):
		r.graph++
		if r.inspectGraph != nil {
			r.inspectGraph(r.tx.QueryRowContext(ctx, query, args...))
		}
		r.lastGraphCache, _ = args[4].(string)
		if rootProved, _ := args[9].(bool); !rootProved {
			r.rootChecks++
		}
	case strings.HasPrefix(query, "SELECT m.sequence,m.conversation_id,") &&
		strings.Contains(query, PreparedMessageRecipientJoinSQL):
		r.facts++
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

func TestPreparedMessageAdmissionMatchesRetainedConversationGrammar(t *testing.T) {
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	batch := NewPreparedMessageBatch(tx, "p")
	if err := batch.Insert(t.Context(), "m0", "_unreadable", "", items[0]); err == nil {
		t.Fatal("insert admitted a conversation the snapshot and clients cannot read")
	}
	if err := batch.Insert(t.Context(), "_unreadable", "conversation", "", items[0]); err == nil {
		t.Fatal("insert admitted an unreadable message ID")
	}
	var messages int
	if err := tx.QueryRow(`SELECT count(*) FROM inbox_messages`).Scan(&messages); err != nil || messages != 0 {
		t.Fatalf("refused fixture wrote messages: %d %v", messages, err)
	}
	// Seed an existing parent so a missing-row failure cannot hide a
	// regression in the preparation layer's identifier validation.
	if _, err := tx.Exec(`INSERT INTO inbox_conversations(project_id,id,root_message_id)
		VALUES('p','legacy-conversation','_unreadable');
		INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,body,created_at)
		VALUES('p','_unreadable','legacy-conversation','alice','bob','Retained root','2024-02-03T04:05:06Z')`); err != nil {
		t.Fatal(err)
	}
	if err := batch.Insert(t.Context(), "m1", "legacy-conversation", "_unreadable", items[1]); err == nil {
		t.Fatal("insert admitted an unreadable reply ID for an existing parent")
	}
	if err := batch.Insert(t.Context(), "m0", "conversation", "", items[0]); err != nil {
		t.Fatal("valid retained conversation:", err)
	}
	if err := batch.Insert(t.Context(), "m1", "conversation", "m0", items[1]); err != nil {
		t.Fatal("valid retained reply:", err)
	}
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
		if proof := fresh.proved[preparedKey("conversation", message, item)]; proof.Sequence <= 0 || proof.Rows != int64(i+1) {
			t.Fatalf("fresh rooted proof %d = %+v", i, proof)
		}
	}
	if freshReads.graph != 0 || *fresh.remainingAncestry != preparedAncestryVisits {
		t.Fatalf("fresh recursive proofs=%d, remaining visits=%d", freshReads.graph, *fresh.remainingAncestry)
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
		if proof := retained.proved[preparedKey("conversation", message, item)]; proof.Sequence <= 0 || proof.Rows != int64(i+1) {
			t.Fatalf("retained rooted proof %d = %+v", i, proof)
		}
	}
	if retainedReads.graph != 1 || retainedReads.facts != n {
		t.Fatalf("retained graph/joined facts reads=%d/%d, want 1/%d",
			retainedReads.graph, retainedReads.facts, n)
	}
	unshared := &preparedWorkReader{tx: tx}
	for i, item := range items {
		message, parent := preparedMessageWorkID(i)
		if err := ValidatePreparedMessageSnapshot(ctx, unshared, "p", message, "conversation", parent, item); err != nil {
			t.Fatalf("unshared retained %d: %v", i, err)
		}
	}
	if unshared.graph != n || unshared.rootChecks != n || unshared.facts != n {
		t.Fatalf("unshared graph/root/joined facts reads=%d/%d/%d, want %d/%d/%d",
			unshared.graph, unshared.rootChecks, unshared.facts, n, n, n)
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
	if reader.graph != 1 || reader.facts != 2 {
		t.Fatalf("graph/joined facts reads=%d/%d, want 1/2", reader.graph, reader.facts)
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
		if proved, _ := args[9].(bool); proved {
			r.t.Fatal("expected cold root proof")
		}
		rows, err := r.tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			r.t.Fatal(err)
		}
		defer rows.Close()
		var anchor, parentPoint, rootPoint int
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				r.t.Fatal(err)
			}
			switch {
			case strings.HasPrefix(detail, "SEARCH inbox_messages ") && strings.Contains(detail, "(project_id=? AND id=?)"):
				anchor++
			case strings.HasPrefix(detail, "SEARCH p ") && strings.Contains(detail, "(project_id=? AND id=?)"):
				parentPoint++
			case strings.HasPrefix(detail, "SEARCH inbox_messages USING INDEX inbox_conversation_roots ") && strings.Contains(detail, "(project_id=? AND conversation_id=?)"):
				rootPoint++
			case strings.HasPrefix(detail, "SEARCH c USING AUTOMATIC COVERING INDEX (id=?)") ||
				detail == "SEARCH ancestry":
				// The statement materializes these bounded CTEs, not sibling messages.
			case (strings.HasPrefix(detail, "SEARCH inbox_conversations ") ||
				strings.HasPrefix(detail, "SEARCH c USING INDEX sqlite_autoindex_inbox_conversations_1 ") ||
				strings.HasPrefix(detail, "SEARCH workers ")) && strings.Contains(detail, "(project_id=? AND id=?)"):
				// Conversation and worker identity point reads are unrelated to sibling lookup.
			case strings.HasPrefix(detail, "SEARCH ") || strings.HasPrefix(detail, "SCAN inbox_messages") ||
				strings.HasPrefix(detail, "SCAN p ") || strings.Contains(detail, "inbox_conversation_page"):
				r.t.Fatal("unexpected physical search or sibling range during cold proof:", detail)
			}
		}
		if err := rows.Err(); err != nil {
			r.t.Fatal(err)
		}
		if anchor != 1 || parentPoint != 1 || rootPoint != 1 {
			r.t.Fatalf("cold proof planned %d anchors, %d parents and %d root probes; want one each", anchor, parentPoint, rootPoint)
		}
		r.root = true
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
	t.Run("ordinary siblings", func(t *testing.T) {
		proof := NewPreparedMessageBatch(tx, "p")
		reader := &preparedRootPlanReader{tx: tx, t: t}
		proof.reader = reader
		if err := proof.Insert(ctx, "selected", "conversation", "m0", items[1]); err != nil {
			t.Fatal(err)
		}
		if !reader.root {
			t.Fatal("cold root proof did not use the sparse index")
		}
	})
	t.Run("duplicate roots", func(t *testing.T) {
		// The index stays non-unique so duplicate roots are still checked as
		// retained corruption, rather than silently prevented only after upgrade.
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,body,created_at)
 VALUES('p','duplicate','conversation','alice','bob','fixture duplicate','2024-02-02T15:05:06Z')`); err != nil {
			t.Fatal(err)
		}
		if err := NewPreparedMessageBatch(tx, "p").Insert(ctx, "blocked", "conversation", "m0", items[1]); err == nil {
			t.Fatal("cold proof accepted duplicate roots")
		}
	})
}

func TestPreparedReplyChecksRetainedRootLocator(t *testing.T) {
	for _, sample := range []struct{ root, middle string }{{"readable-root_1", "readable-middle"}, {"_not-readable", "readable-middle"}, {"readable-root_1", "_not-readable"}} {
		t.Run(sample.root+"/"+sample.middle, func(t *testing.T) {
			ctx := t.Context()
			store, items := preparedMessageWorkFixture(t)
			tx, err := store.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_conversations(project_id,id,root_message_id) VALUES('p','conversation',?)`, sample.root); err != nil {
				t.Fatal(err)
			}
			for _, row := range []struct {
				id     string
				parent any
			}{{sample.root, nil}, {sample.middle, sample.root}, {"direct", sample.middle}} {
				if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at)
					VALUES('p',?,'conversation','alice','bob',?,'retained row','2024-02-02T15:05:06Z')`, row.id, row.parent); err != nil {
					t.Fatal(err)
				}
			}
			err = NewPreparedMessageBatch(tx, "p").Insert(ctx, "next-child", "conversation", "direct", items[1])
			if sample.root == "readable-root_1" && sample.middle == "readable-middle" && err != nil {
				t.Fatal("readable root refused:", err)
			}
			if sample.root == "_not-readable" || sample.middle == "_not-readable" {
				var failure *core.Error
				if !errors.As(err, &failure) || failure.Code != "validation_failed" {
					t.Fatal("unreadable retained root did not fail validation:", err)
				}
			}
		})
	}
}

func TestPreparedMessageBatchSpendsOneBudgetAcrossRetainedSelection(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	write, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer write.Rollback()
	writer := NewPreparedMessageBatch(write, "p")
	for i, item := range items {
		id, parent := preparedMessageWorkID(i)
		if err := writer.Insert(ctx, id, "conversation", parent, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := write.Commit(); err != nil {
		t.Fatal(err)
	}
	read, err := store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	batch := NewPreparedMessageBatch(read, "p")
	var rawVisits []int64
	reader := &preparedWorkReader{tx: read, inspectGraph: func(row *sql.Row) {
		t.Helper()
		// Inspect the actual SQLite result on the same transaction and arguments.
		// Go clamps the remaining budget to zero on refusal, hiding the row count.
		var visited int64
		var invalidPair bool
		var columns [5]any
		if err := row.Scan(&columns[0], &columns[1], &columns[2], &columns[3], &columns[4], &visited, &invalidPair); err != nil {
			t.Fatal(err)
		}
		rawVisits = append(rawVisits, visited)
	}}
	batch.reader = reader
	if err := batch.TrackRetained([]string{"m1", "m5"}); err != nil {
		t.Fatal(err)
	}
	*batch.remainingAncestry = 3
	if err := batch.ValidateSnapshot(ctx, "m1", "conversation", "m0", items[1]); err != nil {
		t.Fatal("first selected row should fit:", err)
	}
	if remaining := *batch.remainingAncestry; remaining != 1 {
		t.Fatalf("visited rows not charged to the shared budget: remaining=%d", remaining)
	}
	frontier := maps.Clone(batch.frontier)
	before := *batch.remainingAncestry
	var limit *core.Error
	if err := batch.ValidateSnapshot(ctx, "m5", "conversation", "m4", items[5]); !errors.As(err, &limit) || limit.Code != "prepared_import_work_limit" {
		t.Fatalf("expected bounded refusal for remaining proof, got %v", err)
	}
	if len(rawVisits) != 2 || rawVisits[0] != 2 || rawVisits[1] != before+1 {
		t.Fatalf("SQLite ancestry visits = %v, want [2 %d]", rawVisits, before+1)
	}
	if *batch.remainingAncestry != 0 || batch.proved[preparedKey("conversation", "m5", items[5])].Sequence != 0 {
		t.Fatal("truncated proof was reusable or did not consume its remaining budget")
	}
	if !maps.Equal(batch.frontier, frontier) {
		t.Fatal("truncated proof changed the reusable ancestry frontier")
	}

	// A fresh selection of the same retained row still works when it has
	// the work needed for the entire proof, including the exact boundary.
	smaller := NewPreparedMessageBatch(read, "p")
	smaller.reader = reader
	if err := smaller.TrackRetained([]string{"m5"}); err != nil {
		t.Fatal(err)
	}
	*smaller.remainingAncestry = int64(len(items))
	if err := smaller.ValidateSnapshot(ctx, "m5", "conversation", "m4", items[5]); err != nil {
		t.Fatal("complete proof within exact budget:", err)
	}
	if *smaller.remainingAncestry != 0 {
		t.Fatal("exact-boundary proof did not consume all visited rows")
	}
	if len(rawVisits) != 3 || rawVisits[2] != int64(len(items)) {
		t.Fatalf("SQLite visits did not cover the full ordinary chain: %v", rawVisits)
	}
}

func TestPreparedMessageBatchBoundsSparseAncestryProof(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	write, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer write.Rollback()

	inserting := NewPreparedMessageBatch(write, "p")
	for i, item := range items {
		message, parent := preparedMessageWorkID(i)
		if err := inserting.Insert(ctx, message, "conversation", parent, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := write.Commit(); err != nil {
		t.Fatal(err)
	}
	newBatch := func(t *testing.T) (*PreparedMessageBatch, *preparedWorkReader) {
		t.Helper()
		tx, err := store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		batch := NewPreparedMessageBatch(tx, "p")
		reader := &preparedWorkReader{tx: tx}
		batch.reader = reader
		if err := batch.TrackRetained([]string{"m1", "m3", "m5"}); err != nil {
			t.Fatal(err)
		}
		return batch, reader
	}
	validate := func(batch *PreparedMessageBatch, i int) error {
		message, parent := preparedMessageWorkID(i)
		return batch.ValidateSnapshot(ctx, message, "conversation", parent, items[i])
	}
	t.Run("leaf to root proves tracked ancestors from one walk", func(t *testing.T) {
		batch, reader := newBatch(t)
		for _, i := range []int{5, 3, 1} {
			if err := validate(batch, i); err != nil {
				t.Fatal(i, err)
			}
		}
		if reader.graph != 1 || reader.facts != 3 || len(batch.proved) != 3 {
			t.Fatalf("graph/joined facts/cache = %d/%d/%d, want 1/3/3", reader.graph, reader.facts, len(batch.proved))
		}
	})
	t.Run("root to leaf joins a previously proved sparse ancestor", func(t *testing.T) {
		batch, reader := newBatch(t)
		for _, i := range []int{1, 3, 5} {
			if err := validate(batch, i); err != nil {
				t.Fatal(i, err)
			}
		}
		if reader.graph != 3 || reader.rootChecks != 1 || reader.facts != 3 || len(batch.proved) != 3 {
			t.Fatalf("graph/root/joined facts/cache = %d/%d/%d/%d, want 3/1/3/3", reader.graph, reader.rootChecks, reader.facts, len(batch.proved))
		}
		// The witnessed suffix at the same exact proved sequence excludes
		// m0, even when the SQL request explicitly asks to retain that ID.
		m3Proof := batch.proved[preparedKey("conversation", "m3", items[3])]
		cached, err := json.Marshal(map[string]preparedRootedProof{"m3": m3Proof})
		if err != nil {
			t.Fatal(err)
		}
		_, witnessed, _, err := preparedMessageGraph(ctx, reader, "p", "conversation", "m5", items[5], `["m0","m3","m5"]`, string(cached), true, false, nil)
		if err != nil || len(witnessed) != 2 || witnessed["m0"].Sequence != 0 || witnessed["m3"] != m3Proof || witnessed["m5"].Sequence <= m3Proof.Sequence {
			t.Fatalf("walk did not stop at exact proven ancestor: %v (%v)", witnessed, err)
		}
	})
	if _, err := store.DB().ExecContext(ctx, `UPDATE inbox_recipient_state SET revision=4 WHERE project_id='p' AND message_id='m1'`); err != nil {
		t.Fatal(err)
	}
	t.Run("witnessed ancestry never implies a valid receipt", func(t *testing.T) {
		batch, reader := newBatch(t)
		if err := validate(batch, 5); err != nil {
			t.Fatal(err)
		}
		if err := validate(batch, 1); err == nil || reader.graph != 1 || reader.facts != 2 {
			t.Fatalf("receipt check skipped with witnessed ancestry: graph=%d joined facts=%d err=%v", reader.graph, reader.facts, err)
		}
	})
	if _, err := store.DB().ExecContext(ctx, `UPDATE inbox_messages SET sender_worker_id=recipient_worker_id WHERE project_id='p' AND id='m2'`); err != nil {
		t.Fatal(err)
	}
	t.Run("malformed ancestry never seeds the cache", func(t *testing.T) {
		batch, _ := newBatch(t)
		if err := validate(batch, 5); err == nil || len(batch.proved) > 0 || len(batch.frontier) > 0 || len(batch.uniqueRoots) > 0 {
			t.Fatalf("unproved malformed ancestry was cached: %v (%v)", batch.proved, err)
		}
	})
}

func TestPreparedMessageBatchCachesNearUnselectedAncestor(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	writer := NewPreparedMessageBatch(tx, "p")
	for i, item := range items {
		id, parent := preparedMessageWorkID(i)
		if err := writer.Insert(ctx, id, "conversation", parent, item); err != nil {
			t.Fatal(err)
		}
	}
	sibling := items[5]
	sibling.SourceKey = "separate sibling"
	if err := writer.Insert(ctx, "sibling", "conversation", "m4", sibling); err != nil {
		t.Fatal(err)
	}
	batch := NewPreparedMessageBatch(tx, "p")
	reads := &preparedWorkReader{tx: tx}
	batch.reader = reads
	if err := batch.TrackRetained([]string{"m5", "sibling"}); err != nil {
		t.Fatal(err)
	}
	if err := batch.ValidateSnapshot(ctx, "m5", "conversation", "m4", items[5]); err != nil {
		t.Fatal(err)
	}
	shared := preparedKey("conversation", "m4", sibling)
	sharedProof := batch.frontier[shared]
	if sharedProof.Sequence <= 0 || batch.proved[shared].Sequence != 0 || len(batch.frontier) > 8 {
		t.Fatal("shared unselected path did not seed the bounded walk prefix")
	}
	// A second branch now reaches the shared ancestor without re-reading
	// the older suffix. Its native retained-state and receipt checks still run.
	cached, err := json.Marshal(map[string]preparedRootedProof{"m4": sharedProof})
	if err != nil {
		t.Fatal(err)
	}
	_, witnessed, _, err := preparedMessageGraph(ctx, tx, "p", "conversation", "sibling", sibling, `["m0","m4","sibling"]`, string(cached), true, true, nil)
	if err != nil || witnessed["m0"].Sequence != 0 || witnessed["m4"] != sharedProof || witnessed["sibling"].Sequence <= sharedProof.Sequence {
		t.Fatalf("shared-anchor traversal did not stop on the cached prefix: %v, %v", witnessed, err)
	}
	visitsBefore := *batch.remainingAncestry
	if err := batch.ValidateSnapshot(ctx, "sibling", "conversation", "m4", sibling); err != nil {
		t.Fatal(err)
	}
	siblingProof := batch.proved[preparedKey("conversation", "sibling", sibling)]
	if sharedProof.Rows != 5 || siblingProof.Rows != 6 || visitsBefore-*batch.remainingAncestry != 2 {
		t.Fatalf("rooted lengths: parent=%d child=%d; visits=%d", sharedProof.Rows, siblingProof.Rows, visitsBefore-*batch.remainingAncestry)
	}
	if err := ValidatePreparedMessageSnapshot(ctx, tx, "p", "sibling", "conversation", "m4", sibling); err != nil {
		t.Fatalf("fresh replay of sibling: %v", err)
	}
	var actualCache map[string]preparedRootedProof
	if err := json.Unmarshal([]byte(reads.lastGraphCache), &actualCache); err != nil || reads.graph != 2 || actualCache["m4"] != sharedProof {
		t.Fatalf("actual second branch did not pass the cached ancestor into its walk: reads=%d cache=%v err=%v", reads.graph, actualCache, err)
	}
}

func TestPreparedMessageBatchSharesDeepSuffixAcrossSeparateBranches(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	writer := NewPreparedMessageBatch(tx, "p")
	add := func(id, parent string) PreparedMessage {
		t.Helper()
		item := items[0]
		item.SourceKey, item.ReplyToSourceKey = id, parent
		if err := writer.Insert(ctx, id, "conversation", parent, item); err != nil {
			t.Fatal(err)
		}
		return item
	}
	root, shared := "shared-0", ""
	for i := range 300 {
		id := fmt.Sprintf("shared-%d", i)
		add(id, shared)
		shared = id
	}
	type branch struct {
		id, parent string
		item       PreparedMessage
	}
	var branches []branch
	var selection []string
	for i := range 100 {
		parent := shared
		for depth := range 12 {
			id := fmt.Sprintf("branch-%d-%d", i, depth)
			item := add(id, parent)
			if depth == 11 {
				branches = append(branches, branch{id, parent, item})
				selection = append(selection, id, parent)
			}
			parent = id
		}
	}
	batch := NewPreparedMessageBatch(tx, "p")
	if err := batch.TrackRetained(selection); err != nil {
		t.Fatal(err)
	}
	for i, b := range branches {
		if err := batch.ValidateSnapshot(ctx, b.id, "conversation", b.parent, b.item); err != nil {
			t.Fatalf("retained branch %d: %v", i, err)
		}
		if i != 0 {
			continue
		}
		// The near witnesses are all branch-local. Prove the second
		// branch stops before the root using a deeper witness instead.
		known := make(map[string]preparedRootedProof)
		for k, seq := range batch.frontier {
			known[k.message] = seq
		}
		encoded, err := json.Marshal(known)
		if err != nil {
			t.Fatal(err)
		}
		second := branches[1]
		_, witnessed, _, err := preparedMessageGraph(ctx, tx, "p", "conversation", second.id, second.item, `["shared-0"]`, string(encoded), true, true, nil)
		if err != nil || witnessed[root].Sequence != 0 {
			t.Fatalf("second branch revisited cached suffix root: %v, %v", witnessed, err)
		}
	}
	if len(batch.frontier) > preparedFrontierLimit {
		t.Fatalf("deep witnesses exceeded the existing proof storage budget: %d", len(batch.frontier))
	}
}

func TestPreparedMessageBatchReusesSuffixBeyondMidpoint(t *testing.T) {
	t.Run("long shared tail", func(t *testing.T) { testPreparedMessageBatchSharesSuffix(t, 10000, 11000, 2625) })
	t.Run("short shared tail", func(t *testing.T) { testPreparedMessageBatchSharesSuffix(t, 200, 2000, 128) })
}

func testPreparedMessageBatchSharesSuffix(t *testing.T, common, private, minSavedVisits int) {
	t.Helper()
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	root := items[0]
	root.SourceKey = "common-0"
	root.CreatedAt = "2024-02-02T15:05:06.123456789Z"
	if err = NewPreparedMessageBatch(tx, "p").Insert(ctx, "common-0", "conversation", "", root); err != nil {
		t.Fatal(err)
	}
	seedChain := func(prefix, firstParent string, length int) {
		t.Helper()
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE chain(n) AS (
			SELECT 1 UNION ALL SELECT n+1 FROM chain WHERE n<?
		) INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at)
		SELECT 'p',?||'-'||n,'conversation','alice','bob',CASE WHEN n=1 THEN ? ELSE ?||'-'||(n-1) END,?,?
		FROM chain ORDER BY n`, length, prefix, firstParent, prefix, root.Body, root.CreatedAt)
		if err != nil {
			t.Fatal(err)
		}
	}
	seedChain("common", "common-0", common)
	lastCommon := fmt.Sprintf("common-%d", common)
	seedChain("left", lastCommon, private)
	seedChain("right", lastCommon, private)
	// Like the prepared writer used for the root, the bulk fixture records
	// that every post-cutover row was imported without a native send.
	if _, err = tx.ExecContext(ctx, `INSERT INTO inbox_worker_creation(message_sequence,sent_sequence)
		SELECT sequence,0 FROM inbox_messages WHERE project_id='p' AND id<>'common-0'`); err != nil {
		t.Fatal(err)
	}
	left, right := fmt.Sprintf("left-%d", private), fmt.Sprintf("right-%d", private)
	leftParent, rightParent := fmt.Sprintf("left-%d", private-1), fmt.Sprintf("right-%d", private-1)
	for _, id := range []string{left, right} {
		if _, err = tx.ExecContext(ctx, `INSERT INTO inbox_recipient_state(project_id,message_id,worker_id,seen,acknowledged,revision)
			VALUES('p',?,'bob',0,0,1)`, id); err != nil {
			t.Fatal(err)
		}
	}
	batch := NewPreparedMessageBatch(tx, "p")
	reader := &preparedWorkReader{tx: tx}
	batch.reader = reader
	if err = batch.TrackRetained([]string{left, leftParent, right, rightParent}); err != nil {
		t.Fatal(err)
	}
	var rightVisits int64
	for _, side := range []string{"left", "right"} {
		item := root
		item.SourceKey, item.ReplyToSourceKey = fmt.Sprintf("%s-%d", side, private), fmt.Sprintf("%s-%d", side, private-1)
		before := *batch.remainingAncestry
		if err = batch.ValidateSnapshot(ctx, item.SourceKey, "conversation", item.ReplyToSourceKey, item); err != nil {
			t.Fatalf("valid %s branch: %v", side, err)
		}
		if side == "right" {
			rightVisits = before - *batch.remainingAncestry
		}
	}
	var cached map[string]preparedRootedProof
	if err = json.Unmarshal([]byte(reader.lastGraphCache), &cached); err != nil {
		t.Fatal(err)
	}
	maxVisits := int64(common + private + 1 - minSavedVisits)
	if reader.graph != 2 || rightVisits <= 0 || rightVisits > maxVisits {
		t.Fatalf("second branch visits=%d (maximum %d), walks=%d", rightVisits, maxVisits, reader.graph)
	}
	tracked := []string{"common-0"}
	for id, proof := range cached {
		if id != "common-0" && strings.HasPrefix(id, "common-") && proof.Sequence > 0 {
			tracked = append(tracked, id)
		}
	}
	encoded, err := json.Marshal(tracked)
	if err != nil {
		t.Fatal(err)
	}
	item := root
	item.SourceKey, item.ReplyToSourceKey = right, rightParent
	_, visited, _, err := preparedMessageGraph(ctx, tx, "p", "conversation", item.SourceKey, item,
		string(encoded), reader.lastGraphCache, true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	reached := false
	for _, witness := range tracked[1:] {
		if visited[witness].Sequence > 0 && visited[witness].Sequence == cached[witness].Sequence {
			reached = true
			break
		}
	}
	if !reached || visited["common-0"].Sequence != 0 {
		t.Fatalf("second branch did not stop at a proved shared suffix: %v", visited)
	}
}

func TestPreparedMessageRejectsCyclicAncestryBelowIntactRoot(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	fresh := NewPreparedMessageBatch(tx, "p")
	for i, item := range items[:3] {
		message, parent := preparedMessageWorkID(i)
		if err := fresh.Insert(ctx, message, "conversation", parent, item); err != nil {
			t.Fatal(err)
		}
	}
	prove := func(budget int64) (int64, error) {
		batch := NewPreparedMessageBatch(tx, "p")
		if err := batch.TrackRetained([]string{"m0", "m1", "m2"}); err != nil {
			t.Fatal(err)
		}
		*batch.remainingAncestry = budget
		_, err := batch.prove(ctx, tx, "p", "conversation", "m2", "", 0, items[2])
		return *batch.remainingAncestry, err
	}
	// The same cold path first succeeds through this intact root.
	if left, err := prove(3); err != nil || left != 0 {
		t.Fatalf("ordinary chain must use exactly three visits: left=%d err=%v", left, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE inbox_messages SET reply_to_message_id='m2' WHERE project_id='p' AND id='m1'`); err != nil {
		t.Fatal(err)
	}
	var roots int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM inbox_conversations c JOIN inbox_messages m ON m.project_id=c.project_id AND m.id=c.root_message_id AND m.conversation_id=c.id AND m.reply_to_message_id IS NULL WHERE c.project_id='p' AND c.id='conversation'`).Scan(&roots); err != nil || roots != 1 {
		t.Fatalf("cyclic fixture must keep its root: %d, %v", roots, err)
	}
	left, err := prove(4)
	var failure *core.Error
	if left != 1 || !errors.As(err, &failure) || failure.Code != "validation_failed" {
		t.Fatalf("ancestry must stop on the invalid edge before exhausting its budget: left=%d err=%v", left, err)
	}
}

func TestPreparedMessageFreshChainDoesNotSpendRetainedAncestryBudget(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := InsertPreparedMessage(ctx, tx, "p", "retained", "retained-conversation", "", items[0]); err != nil {
		t.Fatal(err)
	}
	batch := NewPreparedMessageBatch(tx, "p")
	if err := batch.TrackRetained([]string{"retained"}); err != nil {
		t.Fatal(err)
	}
	// Model the exact remaining-budget boundary without manufacturing a
	// 65,536-row history. Retained proof must still fail with no visits.
	*batch.remainingAncestry = 0
	var limit *core.Error
	if err := batch.ValidateSnapshot(ctx, "retained", "retained-conversation", "", items[0]); !errors.As(err, &limit) || limit.Code != "prepared_import_work_limit" {
		t.Fatalf("cold retained ancestry did not fail at the existing bound: %v", err)
	}
	for i, item := range items[:3] {
		id, parent := preparedMessageWorkID(i)
		if err := batch.Insert(ctx, id, "fresh-conversation", parent, item); err != nil {
			t.Fatalf("batch-owned fresh message %d spent retained ancestry budget: %v", i, err)
		}
	}
	if *batch.remainingAncestry != 0 {
		t.Fatalf("fresh chain changed remaining retained work: %d", *batch.remainingAncestry)
	}
	if err := batch.ValidateSnapshot(ctx, "m2", "fresh-conversation", "m1", items[2]); err != nil {
		t.Fatalf("completed native writes did not preserve fresh proof: %v", err)
	}
}
