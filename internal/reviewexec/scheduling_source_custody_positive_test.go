package reviewexec

import (
	"context"
	"database/sql"
	"testing"
)

func TestSourceRecoveryIgnoresEarlierOrdinarySelectedChild(t *testing.T) {
	f := selectionFixture(t)
	parent, _ := selectionEnqueue(t, f, "earlier-canonical-parent", "hosted", nil)
	selectionNext(t, f, &refreshTestReader{})

	selected := selectionRead(t, f, parent.ID)
	if selected.State != "selected" || selected.OperationID == "" {
		t.Fatalf("earlier canonical parent did not select a child: %+v", selected)
	}
	target, _ := selectionEnqueue(t, f, "later-source-recovery-target", "hosted", nil)
	run := selectionRead(t, f, target.ID)
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		superseded, err := automaticSourceSuperseded(ctx, tx, run)
		if superseded || err != nil {
			t.Fatalf("earlier canonical parent child superseded later selection: %v (%v)", superseded, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
