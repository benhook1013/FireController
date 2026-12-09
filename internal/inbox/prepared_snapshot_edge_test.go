package inbox

import "testing"

func TestPreparedSnapshotLocalEdgeRequiresExactRootAndEarlierParent(t *testing.T) {
	ctx := t.Context()
	store, items := preparedMessageWorkFixture(t)
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	batch := NewPreparedMessageBatch(tx, "p")
	if err := batch.Insert(ctx, "m0", "conversation", "", items[0]); err != nil {
		t.Fatal(err)
	}
	if err := batch.Insert(ctx, "m1", "conversation", "m0", items[1]); err != nil {
		t.Fatal(err)
	}
	var rootSequence, childSequence int64
	if err := tx.QueryRowContext(ctx, "SELECT sequence FROM inbox_messages WHERE project_id='p' AND id='m0'").Scan(&rootSequence); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT sequence FROM inbox_messages WHERE project_id='p' AND id='m1'").Scan(&childSequence); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, id, parent string
		sequence         int64
		item             PreparedMessage
		valid            bool
	}{
		{"registered root", "m0", "", rootSequence, items[0], true},
		{"genuine reply", "m1", "m0", childSequence, items[1], true},
		{"not registered root", "m1", "", childSequence, items[1], false},
		{"parent not earlier", "m1", "m0", rootSequence, items[1], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePreparedMessageEdge(t.Context(), tx, "p", "conversation", tc.id, tc.parent, tc.sequence, tc.item)
			if (err == nil) != tc.valid {
				t.Fatalf("local proof valid=%t, want %t: %v", err == nil, tc.valid, err)
			}
		})
	}
}
