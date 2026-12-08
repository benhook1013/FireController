package reviewexec

import (
	"testing"
	"time"
)

// A Hosted run stuck active (CodeRabbit dropped the trigger) holds only its
// own PR once it is stale; the lane moves on to the next PR (Ben, 8 Dec 2026).
func TestStaleActiveHostedRunHoldsOnlyItsPR(t *testing.T) {
	for _, stale := range []bool{false, true} {
		f := schedulingFixtureWithQueue(t, []int64{2, 4})
		schedulingEnable(t, f, 0, true)
		schedulingGenerate(t, f, true)
		selectionNext(t, f, &refreshTestReader{})
		first := schedulingLatest(t, f)
		if first.OperationID == "" {
			t.Fatal("first selection made no operation", first)
		}
		at := time.Now().UTC()
		if stale {
			at = at.Add(-hostedLaneStaleAfter - time.Minute)
		}
		if _, err := f.store.DB().Exec(`UPDATE review_operations SET state='active',updated_at=? WHERE id=?`, at.Format(time.RFC3339Nano), first.OperationID); err != nil {
			t.Fatal(err)
		}
		schedulingGenerate(t, f, stale)
		if stale {
			selectionNext(t, f, &refreshTestReader{})
			var pulls int
			if err := f.store.DB().QueryRow(`SELECT count(DISTINCT pull_number) FROM review_operations WHERE channel='hosted'`).Scan(&pulls); err != nil || pulls != 2 {
				t.Fatal("lane did not move on past the stuck PR", pulls, err)
			}
		}
	}
}
