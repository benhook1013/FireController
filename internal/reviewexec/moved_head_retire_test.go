package reviewexec

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

// A queued automatic request whose PR head moved is retired at once so the
// scheduler can ask for the current head; an explicit request, a request
// newer than the PR read, and one already dispatched are left alone.
func TestMovedHeadRetiresOnlyQueuedAutomaticRequests(t *testing.T) {
	f := schedulingFixtureWithQueue(t, []int64{2})
	schedulingEnable(t, f, 0, true)
	schedulingGenerate(t, f, true)
	selectionNext(t, f, &refreshTestReader{})
	selected := selectionRead(t, f, schedulingLatest(t, f).ID)
	if selected.State != "selected" || selected.OperationID == "" {
		t.Fatalf("no automatic request: %+v", selected)
	}
	id := selected.OperationID
	moved := strings.Repeat("e", 40)
	retire := func(observed time.Time) int {
		t.Helper()
		var n int
		err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			var err error
			n, err = f.e.retireMovedAutomatic(ctx, tx, attemptProject, 2, moved, observed.UTC().Format(time.RFC3339Nano))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	state := func() string {
		t.Helper()
		var s string
		if err := f.store.DB().QueryRow(`SELECT state FROM review_operations WHERE id=?`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if retire(time.Now()) != 0 || state() != "queued" {
		t.Fatal("a request made around the PR read was retired")
	}
	later := time.Now().Add(time.Hour)
	// Without its automatic selection link the same request reads as explicit.
	for _, q := range []string{`CREATE TABLE saved_automatic AS SELECT * FROM review_automatic_selections`, `DELETE FROM review_automatic_selections`} {
		if _, err := f.store.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if retire(later) != 0 || state() != "queued" {
		t.Fatal("an explicit request was retired")
	}
	if _, err := f.store.DB().Exec(`INSERT INTO review_automatic_selections SELECT * FROM saved_automatic`); err != nil {
		t.Fatal(err)
	}
	if retire(later) != 1 || state() != "cancelled" {
		t.Fatal("a queued automatic request on a moved head was not retired", state())
	}
	if retire(later) != 0 {
		t.Fatal("a retired request was retired again")
	}
}

// A merged or closed PR's queued, undispatched requests are cancelled with the
// terminal reason so its queue entry can be removed; dispatched work is kept.
func TestClosedTargetRetiresQueuedRequests(t *testing.T) {
	f := schedulingFixtureWithQueue(t, []int64{2})
	schedulingEnable(t, f, 0, true)
	schedulingGenerate(t, f, true)
	selectionNext(t, f, &refreshTestReader{})
	selected := selectionRead(t, f, schedulingLatest(t, f).ID)
	if selected.State != "selected" || selected.OperationID == "" {
		t.Fatalf("no automatic request: %+v", selected)
	}
	id := selected.OperationID
	retire := func(merged bool) int {
		t.Helper()
		var n int
		err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			var err error
			n, err = f.e.retireClosedTarget(ctx, tx, attemptProject, 2, merged)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	read := func() (string, string) {
		t.Helper()
		var s, r string
		if err := f.store.DB().QueryRow(`SELECT state,reason FROM review_operations WHERE id=?`, id).Scan(&s, &r); err != nil {
			t.Fatal(err)
		}
		return s, r
	}
	if _, err := f.store.DB().Exec(`UPDATE review_operations SET attempt_id='dispatched' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if retire(false) != 0 {
		t.Fatal("a dispatched request was retired")
	}
	if _, err := f.store.DB().Exec(`UPDATE review_operations SET attempt_id='' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if retire(false) != 1 {
		t.Fatal("a queued request on a closed PR was not retired")
	}
	if s, r := read(); s != "cancelled" || r != "target_closed" {
		t.Fatalf("closed retirement = %s/%s", s, r)
	}
	if retire(true) != 0 {
		t.Fatal("a cancelled request was retired again")
	}
}
