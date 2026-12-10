package jobs_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

func TestReplaceJobSummaryWakesCaughtUpProjectStream(t *testing.T) {
	a, project, token, worker, base := progressFixture(t)
	job := summaryRead(t, a, base, token)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/projects/"+project+"/project-events/stream", nil)
	req.SetPathValue("project_id", project)
	req.Header.Set("Authorization", "Bearer "+token)
	scope, err := a.store.Scope(req, "read")
	if err != nil {
		t.Fatal(err)
	}
	readCursor := func() string {
		t.Helper()
		var cursor string
		if err := a.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			cursor, err = a.store.ProjectEventCursor(ctx, tx, scope)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return cursor
	}
	cursor := readCursor()
	if cursor == "" {
		t.Fatal("project snapshot did not issue a cursor")
	}
	done := errors.New("replacement delivered")
	calls := 0
	var deliveredCursor string
	err = a.store.StreamProjectEvents(ctx, scope, cursor, 10, func(page core.ProjectEventPage) error {
		calls++
		if calls == 1 {
			if len(page.Items) != 0 || page.EventCursor != cursor {
				t.Fatalf("project stream was not caught up: %+v", page)
			}
			// The first page is delivered only after event wait registration.
			// Exercise the production job summary handler as the sole writer.
			progressOK(t, a.callWorker(http.MethodPut, base+"/summary", token, worker, "replace-summary",
				summaryBody(job.JobRevision, job.Revision, "Project summary", "A new summary.")), http.StatusOK)
			return nil
		}
		if len(page.Items) != 1 || page.HasMore || page.EventCursor == "" || page.EventCursor == cursor {
			t.Fatalf("invalid replacement page: %+v", page)
		}
		event := page.Items[0]
		if event.EventType != "job.summary_replaced" || event.ResourceID != job.JobID ||
			event.Revision != job.Revision+1 || event.EventCursor != page.EventCursor {
			t.Fatalf("invalid replacement event: %+v", event)
		}
		deliveredCursor = page.EventCursor
		return done
	}, func() error { return errors.New("unexpected project event heartbeat") })
	if !errors.Is(err, done) || calls != 2 {
		t.Fatalf("summary handler did not wake the ready stream: calls=%d err=%v", calls, err)
	}

	// A fresh-key request with unchanged content must not append a duplicate event.
	progressOK(t, a.callWorker(http.MethodPut, base+"/summary", token, worker, "unchanged-summary",
		summaryBody(job.JobRevision, job.Revision+1, "Project summary", "A new summary.")), http.StatusOK)
	if got := readCursor(); got != deliveredCursor {
		t.Fatalf("unchanged summary advanced the project event cursor: got %q, want %q", got, deliveredCursor)
	}
}
