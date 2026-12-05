package reviewexec

import (
	"testing"
	"time"
)

func TestPruneHeldSelectionsKeepsNewestPerChannel(t *testing.T) {
	f, held := sourceRetryFixture(t)
	later := time.Now().Add(time.Hour)
	// The channel's newest selection stays: retry and supersession read it.
	if n, err := PruneHeldSelections(t.Context(), f.store, later, false); err != nil || n != (SelectionPruneReport{}) {
		t.Fatal("newest selection pruned", n, err)
	}
	newer := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
	for _, stmt := range []string{
		`CREATE TEMP TABLE newer AS SELECT * FROM review_selections WHERE id=?1`,
		`UPDATE newer SET id='review_selection_newer',created_at='` + newer + `',updated_at='` + newer + `'`,
		`INSERT INTO review_selections SELECT * FROM newer`,
	} {
		if _, err := f.store.DB().Exec(stmt, held.ID); err != nil {
			t.Fatal(stmt, err)
		}
	}
	events := int64(attemptCount(t, f.store, `SELECT count(*) FROM events WHERE resource_id=? AND event_type LIKE 'review.selection_%'`, held.ID))
	want := SelectionPruneReport{Selections: 1, Automatic: 1, Events: events}
	if events < 2 {
		t.Fatal("fixture has no selection events", events)
	}
	if n, err := PruneHeldSelections(t.Context(), f.store, time.Now().Add(-time.Hour), false); err != nil || n != (SelectionPruneReport{}) {
		t.Fatal("selection inside the horizon pruned", n, err)
	}
	if n, err := PruneHeldSelections(t.Context(), f.store, later, true); err != nil || n != want || attemptCount(t, f.store, `SELECT count(*) FROM review_selections`) != 2 {
		t.Fatal("dry run miscounted or deleted", n, err)
	}
	if n, err := PruneHeldSelections(t.Context(), f.store, later, false); err != nil || n != want {
		t.Fatal("old held selection not pruned", n, err)
	}
	if attemptCount(t, f.store, `SELECT count(*) FROM review_selections WHERE id='review_selection_newer'`) != 1 ||
		attemptCount(t, f.store, `SELECT count(*) FROM review_automatic_selections WHERE selection_id=?`, held.ID) != 0 ||
		attemptCount(t, f.store, `SELECT count(*) FROM events WHERE resource_id=?`, held.ID) != 0 {
		t.Fatal("pruning removed the wrong rows")
	}
}
