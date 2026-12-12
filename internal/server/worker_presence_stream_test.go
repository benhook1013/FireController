package server_test

import (
	"bufio"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/server"
)

func TestWorkerPresenceRealQuietStreamOutlivesAuthenticationDeadline(t *testing.T) {
	f := setup(t)
	project := f.project(t, "owner/one")
	worker := f.worker(t, project, "quiet-agent")
	r := httptest.NewRequest("GET", "/", nil)
	r.SetPathValue("project_id", project)
	r.Header.Set("Authorization", "Bearer "+f.admin)
	r.Header.Set("X-FC-Worker", worker)
	scope, err := f.store.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	var cursor string
	if err = f.store.Read(context.Background(), scope, func(ctx context.Context, tx *sql.Tx) error {
		cursor, err = f.store.MessageEventCursor(ctx, tx, scope)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	shutdown, cancelShutdown := context.WithCancel(context.Background())
	defer cancelShutdown()
	mux := http.NewServeMux()
	server.RegisterMessageStream(mux, f.store, shutdown)
	mux.Handle("/", f.handler)
	web := httptest.NewServer(mux)
	defer web.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", web.URL+"/api/v1/projects/"+project+"/message-events/stream?cursor="+url.QueryEscape(cursor), nil)
	req.Header.Set("Authorization", "Bearer "+f.admin)
	req.Header.Set("X-FC-Worker", worker)
	req.Header.Set("X-FC-Session", strings.Repeat("d", 32))
	response, err := web.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("stream status %d", response.StatusCode)
	}
	if _, err = nextStreamFrame(bufio.NewReader(response.Body)); err != nil {
		t.Fatal(err)
	}
	events, receipts, calls := count(t, f.store, "events"), count(t, f.store, "receipts"), f.calls.Load()
	readContact := func() core.WorkerPresence {
		contact, err := f.store.ReadWorkerPresence(context.Background(), scope, []string{worker})
		if err != nil {
			t.Fatal(err)
		}
		if len(contact.Items) != 1 {
			t.Fatalf("expected one worker: %#v", contact)
		}
		return contact
	}
	// Preserve the production two-second authentication timeout. Quiet wait has
	// no model-visible heartbeat and remains attached beyond that deadline.
	select {
	case <-time.After(2100 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal("quiet stream ended early")
	}
	v := readContact()
	if !v.Items[0].Attached {
		t.Fatal("short authentication context released quiet stream contact")
	}
	cancel()
	response.Body.Close()
	deadline := time.Now().Add(time.Second)
	for readContact().Items[0].Attached {
		if time.Now().After(deadline) {
			t.Fatal("contact stayed attached after stream cancellation")
		}
		time.Sleep(time.Millisecond)
	}
	if count(t, f.store, "events") != events || count(t, f.store, "receipts") != receipts || f.calls.Load() != calls {
		t.Fatal("quiet contact changed durable state or contacted provider")
	}
}
