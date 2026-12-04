package inbox

import (
	"database/sql"
	"strconv"
	"testing"
)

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
		if reader.graph != 1 || reader.native != 3 || reader.receipts != 3 || len(batch.proved) != 3 {
			t.Fatalf("graph/native/receipts/cache = %d/%d/%d/%d, want 1/3/3/3", reader.graph, reader.native, reader.receipts, len(batch.proved))
		}
	})
	t.Run("root to leaf joins a previously proved sparse ancestor", func(t *testing.T) {
		batch, reader := newBatch(t)
		for _, i := range []int{1, 3, 5} {
			if err := validate(batch, i); err != nil {
				t.Fatal(i, err)
			}
		}
		if reader.graph != 3 || reader.rootChecks != 1 || reader.native != 3 || reader.receipts != 3 || len(batch.proved) != 3 {
			t.Fatalf("graph/root/native/receipts/cache = %d/%d/%d/%d/%d, want 3/1/3/3/3", reader.graph, reader.rootChecks, reader.native, reader.receipts, len(batch.proved))
		}
		// The witnessed suffix at the same exact proved sequence excludes
		// m0, even when the SQL request explicitly asks to retain that ID.
		m3Seq := batch.proved[preparedKey("conversation", "m3", items[3])]
		_, witnessed, err := preparedMessageGraph(ctx, reader, "p", "conversation", "m5", items[5], `["m0","m3","m5"]`, `{"m3":`+strconv.FormatInt(m3Seq, 10)+`}`, true)
		if err != nil || len(witnessed) != 2 || witnessed["m0"] != 0 || witnessed["m3"] != m3Seq || witnessed["m5"] <= m3Seq {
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
		if err := validate(batch, 1); err == nil || reader.graph != 1 || reader.receipts != 2 {
			t.Fatalf("receipt check skipped with witnessed ancestry: graph=%d receipts=%d err=%v", reader.graph, reader.receipts, err)
		}
	})
	if _, err := store.DB().ExecContext(ctx, `UPDATE inbox_messages SET sender_worker_id=recipient_worker_id WHERE project_id='p' AND id='m2'`); err != nil {
		t.Fatal(err)
	}
	t.Run("malformed ancestry never seeds the cache", func(t *testing.T) {
		batch, _ := newBatch(t)
		if err := validate(batch, 5); err == nil || len(batch.proved) > 0 || len(batch.uniqueRoots) > 0 {
			t.Fatalf("unproved malformed ancestry was cached: %v (%v)", batch.proved, err)
		}
	})
}
