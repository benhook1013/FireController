package reviews

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A burst of lane reads never runs more than the slot count at once.
func TestPullFeedAdmissionBoundsConcurrentReads(t *testing.T) {
	var active, peak atomic.Int32
	handler := pullFeedAdmission(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		active.Add(-1)
	})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			handler(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
		}()
	}
	wg.Wait()
	if got := peak.Load(); got != int32(cap(pullFeedSlots)) {
		t.Fatalf("peak concurrent lane reads = %d, want %d", got, cap(pullFeedSlots))
	}
}
