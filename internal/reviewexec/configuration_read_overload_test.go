package reviewexec

import (
	"testing"
	"time"
)

// A saturated reader pool during the supervisor's configuration read must be
// retried, not surfaced as a fatal persistence failure (6 Dec 2026: that
// stopped the daemon and cancelled a running backup retention pass).
func TestConfigurationRevisionRetriesReaderSaturation(t *testing.T) {
	f := newAttemptFixture(t)
	f.configure(t, attemptProject, "test-capability", 0, true)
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
	c, err := f.e.configurationRevision(t.Context(), attemptProject, 1)
	<-released
	if err != nil || c.CapabilityID != "test-capability" {
		t.Fatal("configuration read did not survive reader saturation", c.CapabilityID, err)
	}
}
