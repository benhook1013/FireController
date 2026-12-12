package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviewexec"
)

// A quiet pending result must return before the client wait+5 budget, even
// beyond the real daemon's unchanged ten-second HTTP deadlines.
func assertQuietReviewOperationHTTPWait(t *testing.T, f *observerTestFixture, transport *http.Transport, endpoint string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.admin)
	req.Header.Set("X-FC-Instance", f.store.InstanceID())
	req.Header.Set("Prefer", "wait=12")
	req.Header.Set("X-FC-Operation-Evidence", "true")
	req.Header.Set("X-FC-Source-Refusal", "v4")
	req.Header.Set("X-FC-Hosted-Query", "2")
	req.Header.Set("X-FC-Review-Blockers", "true")
	req.Header.Set("X-FC-Hosted-Observer", "1")
	started := time.Now()
	res, err := (&http.Client{Transport: transport, Timeout: 17 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("elapsed=%s error=%v", time.Since(started), err)
	}
	defer res.Body.Close()
	var value reviewexec.Operation
	if err = json.NewDecoder(res.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || value.State != "preparing" || time.Since(started) < 12*time.Second {
		t.Fatalf("status%d state%s elapsed%s", res.StatusCode, value.State, time.Since(started))
	}
	t.Logf("diagnostic operation quiet wait returned 200/preparing after %s", time.Since(started))
}
