package reviewexec

import (
	"testing"
	"time"
)

// A saturated reader pool during preparation's retry-baseline read must be
// retried: callers turn a remaining overload into a daemon restart (6 Dec 2026).
func TestRetryBaselineRetriesReaderSaturation(t *testing.T) {
	f := newAttemptFixture(t)
	f.configure(t, attemptProject, "test-capability", 0, false)
	receipt := f.enqueue(t, attemptProject, "baseline-overload", "cli", 2, 1)
	f.store.DB().SetMaxOpenConns(1)
	conn, err := f.store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(2500 * time.Millisecond)
		conn.Close()
		close(released)
	}()
	anchor, err := f.e.RetryBaseline(t.Context(), attemptProject, receipt.ID)
	<-released
	if err != nil || anchor != nil {
		t.Fatal("retry baseline did not survive reader saturation", anchor, err)
	}
}
