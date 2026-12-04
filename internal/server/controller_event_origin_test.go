package server_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/server"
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

func TestAssignmentSelectionAcrossMessageEventTransports(t *testing.T) {
	f, project, sender, recipient, dispatcher := messageSetup(t)
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	cursor := snapshotRequest(t, f, project, recipient)
	mux := http.NewServeMux()
	mux.Handle("/", f.handler)
	server.RegisterMessageStream(mux, f.store, t.Context())
	server.RegisterProjectStream(mux, f.store, t.Context())
	jobs.Register(mux, f.store)
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()

	request := func(path, selection string, wantStatus int) *http.Response {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/api/v1/projects/"+project+"/"+path+"?cursor="+url.QueryEscape(cursor)+selection, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+eventClientToken)
		r.Header.Set("X-FC-Worker", recipient)
		r.Header.Set(core.InboxOriginHeader, "controller-v1")
		resp, err := s.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		if resp.StatusCode != wantStatus {
			t.Fatalf("%s%s: status %d, want %d", path, selection, resp.StatusCode, wantStatus)
		}
		return resp
	}

	const streamPath = "message-events/stream"
	active := request(streamPath, "&include_assignments=true", http.StatusOK)
	defer active.Body.Close()
	reader := bufio.NewReader(active.Body)
	if page := readPage(t, reader); len(page.Items) != 0 {
		t.Fatalf("unexpected readiness page: %+v", page)
	}

	create := func(worker, key string) string {
		t.Helper()
		body, err := json.Marshal(map[string]string{"title": "Fixture assignment", "worker_id": worker})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/projects/"+project+"/jobs", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+eventClientToken)
		r.Header.Set("X-FC-Worker", dispatcher)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		value := require(t, w, http.StatusCreated)
		id, ok := value["id"].(string)
		if !ok || id == "" {
			t.Fatal("assignment receipt lacks a job ID")
		}
		return id
	}
	create(sender, "assignment-for-other-worker")
	jobID := create(recipient, "assignment-for-selected-worker")

	assertAssignment := func(page core.EventPage) {
		t.Helper()
		if len(page.Items) != 1 || page.Items[0].Type != "job.assigned" || page.Items[0].ResourceID != jobID {
			t.Fatalf("expected only selected worker's assignment: %+v", page)
		}
	}
	assertAssignment(readPage(t, reader))
	for _, selection := range []string{"", "&include_assignments=false", "&include_assignments=true"} {
		resp := request("message-events", selection, http.StatusOK)
		var page core.EventPage
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
		if selection == "&include_assignments=true" {
			assertAssignment(page)
		} else if len(page.Items) != 0 {
			t.Fatalf("assignment escaped message-only selection %q: %+v", selection, page)
		}
	}
	for _, selection := range []string{"&include_assignments=", "&include_assignments=TRUE", "&include_assignments=1", "&include_assignments=true&include_assignments=false"} {
		for _, path := range []string{"message-events", streamPath} {
			request(path, selection, http.StatusBadRequest).Body.Close()
		}
	}
	request("project-events/stream", "&include_assignments=true", http.StatusBadRequest).Body.Close()
}
