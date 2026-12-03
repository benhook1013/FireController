package server_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
)

func TestControllerOriginProjectionAcrossMessageEventTransports(t *testing.T) {
	f, project, _, recipient, _ := messageSetup(t)
	cursor := snapshotRequest(t, f, project, recipient)
	s := streamServer(t, f, t.Context())
	base := s.URL + "/api/v1/projects/" + project + "/message-events"

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	request := func(stream, controller bool) *http.Response {
		t.Helper()
		path := base
		if stream {
			path += "/stream"
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, path+"?cursor="+url.QueryEscape(cursor), nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+eventClientToken)
		r.Header.Set("X-FC-Worker", recipient)
		if controller {
			r.Header.Set(core.InboxOriginHeader, "controller-v1")
		}
		response, err := s.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != http.StatusOK || response.Header.Get("Vary") != core.InboxOriginHeader {
			t.Fatalf("message event response: %d, vary %q", response.StatusCode, response.Header.Get("Vary"))
		}
		return response
	}

	active := request(true, true)
	defer active.Body.Close()
	reader := bufio.NewReader(active.Body)
	if ready := readPage(t, reader); len(ready.Items) != 0 {
		t.Fatalf("new stream delivered history: %+v", ready)
	}

	const privateBody = "synthetic private controller notice"
	var notice string
	err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		notice, err = inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: project, PrincipalID: "service-test"}, "test-stream-controller-notice", recipient, privateBody)
		return err
	})
	if err != nil || notice == "" {
		t.Fatal("publish test notice", err)
	}
	assertControllerPage := func(page core.EventPage) {
		t.Helper()
		if len(page.Items) != 1 || page.Items[0].ResourceID != notice || page.Items[0].Type != "message.sent" {
			t.Fatalf("controller-origin notice missing: %+v", page)
		}
		var payload map[string]any
		err := json.Unmarshal(page.Items[0].Payload, &payload)
		if err != nil || payload["origin_kind"] != "controller" || strings.Contains(string(page.Items[0].Payload), privateBody) {
			t.Fatalf("unexpected origin projection: %s (%v)", page.Items[0].Payload, err)
		}
	}
	assertControllerPage(readPage(t, reader))

	defaultStream := request(true, false)
	if page := readPage(t, bufio.NewReader(defaultStream.Body)); len(page.Items) != 0 {
		t.Fatalf("default stream included controller notice: %+v", page)
	}
	defaultStream.Body.Close()

	for _, controller := range []bool{false, true} {
		response := request(false, controller)
		var page core.EventPage
		err := json.NewDecoder(response.Body).Decode(&page)
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if controller {
			assertControllerPage(page)
		} else if len(page.Items) != 0 {
			t.Fatalf("default replay included controller notice: %+v", page)
		}
	}
}
