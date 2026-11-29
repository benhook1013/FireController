package reviewexec

import (
	"context"
	"database/sql"
	"testing"
)

func TestSelectionCustodyReceiptBatchMatchesDirectCheck(t *testing.T) {
	f := selectionFixture(t)
	selected, _ := selectionEnqueue(t, f, "selection-for-receipt-batch", "hosted", nil)
	selectionNext(t, f, &refreshTestReader{})
	childID := selectionRead(t, f, selected.ID).OperationID
	direct := f.enqueue(t, attemptProject, "direct-for-receipt-batch", "cli", 4, 1)
	scope := f.scope(t, attemptProject, f.writer, false)
	err := f.store.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		child, err := readOperationIdentity(ctx, tx, attemptProject, childID)
		if err != nil {
			return err
		}
		independent, err := readOperationIdentity(ctx, tx, attemptProject, direct.ID)
		if err != nil {
			return err
		}
		origins, err := operationReceiptOrigins(ctx, tx)
		if err != nil {
			return err
		}
		batch := make([]Operation, selectionCustodyReceiptPageSize)
		for i := range batch {
			batch[i] = child
		}
		for _, test := range []struct {
			name string
			last Operation
			want bool
		}{
			{"selection child", child, false},
			{"independent request at page tail", independent, true},
		} {
			batch[len(batch)-1] = test.last
			single, err := directOperationConflictsWithSelectionCustody(ctx, tx, attemptProject, test.last.ID)
			if err != nil {
				return err
			}
			got, err := matchesDirectCustodyReceiptPage(ctx, tx, attemptProject, origins, batch)
			if err != nil {
				return err
			}
			if got != test.want || got != single {
				t.Errorf("%s: batched=%t, single=%t, want=%t", test.name, got, single, test.want)
			}
		}
		got, err := projectCustodyConflictsWithDirectReceipt(ctx, tx, attemptProject)
		if got {
			t.Errorf("project had no detached candidates")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
