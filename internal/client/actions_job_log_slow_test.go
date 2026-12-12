package client_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/client"
)

// A big job log can take longer than the ordinary 5 s header wait to scan;
// the read must last for its whole diagnostic budget.
func TestActionsJobLogClientOutlastsOrdinaryHeaderTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			handshake(w)
			return
		}
		select {
		case <-time.After(5500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		write(w, 200, client.ActionsJobLog{ProjectID: "project-one", Repository: "owner/repo", RepositoryID: 20, ObservedAt: "2026-12-09T00:00:00Z", JobID: 9, TotalBytes: 1})
	}))
	defer server.Close()
	c := newClient(t, server)
	got, err := c.ActionsJobLog(t.Context(), client.ActionsJobLogOptions{JobID: 9})
	if err != nil || got.JobID != 9 {
		t.Fatal(got, err)
	}
}
