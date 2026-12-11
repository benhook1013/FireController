package reviewexec

import (
	"slices"
	"testing"
	"time"
)

// Ben's Hosted reply-wait design (behaviour register B01). It was removed once
// without his OK; changing any value here needs his OK first.
func TestHostedReplyWaitScheduleIsBensDesign(t *testing.T) {
	want := []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute}
	if !slices.Equal(hostedReplyWaitSchedule, want) {
		t.Fatalf("backoff steps %v, want %v", hostedReplyWaitSchedule, want)
	}
	if hostedReplyWaitWindow != 2*time.Hour || hostedReplyWaitGenerations != 3 || hostedReplyFirstWait != 10*time.Minute || hostedReplyReaskWait != 30*time.Minute {
		t.Fatal("window, chain cap, first wait or re-ask wait changed", hostedReplyWaitWindow, hostedReplyWaitGenerations, hostedReplyFirstWait, hostedReplyReaskWait)
	}

	// Steps apply by check count, the last repeats, and no check passes the deadline.
	start := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	far := start.Add(24 * time.Hour)
	for checks, step := range []time.Duration{2, 5, 10, 20, 30, 30} {
		if got := nextReplyCheck(int64(checks), start, far); got != start.Add(step*time.Minute) {
			t.Fatalf("check %d due %v, want +%dm", checks, got.Sub(start), step)
		}
	}
	if got := nextReplyCheck(2, start, start.Add(hostedReplyFirstWait-time.Minute)); got != start.Add(hostedReplyFirstWait-time.Minute) {
		t.Fatal("check passed the wait's deadline", got)
	}
}
