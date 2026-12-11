package logring

import (
	"testing"
	"time"
)

func TestRingKeepsWholeLinesAndMatchesRecentOnes(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	r := &Ring{now: func() time.Time { return now }}
	r.Write([]byte("old review_operation_a\n"))
	now = now.Add(time.Hour)
	r.Write([]byte("new review_operation_a part"))
	r.Write([]byte("ial\nunrelated\n"))
	got := r.Match(now.Add(-time.Minute), 5, "review_operation_a")
	if len(got) != 1 || got[0] != "new review_operation_a partial" {
		t.Fatalf("got %q", got)
	}
	if all := r.Match(time.Time{}, 5, "review_operation_a"); len(all) != 2 || all[0] != "old review_operation_a" {
		t.Fatalf("oldest first: %q", all)
	}
	if r.Match(time.Time{}, 5, "") != nil {
		t.Fatal("empty needle matched")
	}
}
