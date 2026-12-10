package jobs_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/server"
)

func TestHostWakeAttention(t *testing.T) {
	a, p, writer, scout, dispatch, _, _ := primaryFixture(t)
	if err := inbox.EnsureSchema(t.Context(), a.store); err != nil {
		t.Fatal(err)
	}
	inbox.Register(a.mux, a.store)
	manager := "wake-operator"
	base := "/api/v1/projects/" + p
	permissions := []string{"read", "write", "manage"}
	hash := sha256.Sum256([]byte(manager))
	grant := a.call("POST", base+"/credentials", a.admin, "wake-operator-grant", map[string]any{"token_sha256": hex.EncodeToString(hash[:]), "permissions": permissions})
	progressOK(t, grant, 200)
	var credential receipt
	decodeResponse(t, grant, &credential)
	location := func(w string) string { return base + "/workers/" + w + "/wake-location" }
	claim := func(token, worker, key, host, target string, enrolled bool, status int) {
		t.Helper()
		progressOK(t, a.callWorker("PUT", location(worker), token, worker, key, map[string]any{"kind": "codex", "host": host, "target": target, "host_wake": enrolled}), status)
	}
	msg := func(key, recipient string) string {
		t.Helper()
		r := a.callWorker("POST", base+"/messages", writer, dispatch, key, map[string]any{"recipient_worker_id": recipient, "body": "private-note-" + key})
		progressOK(t, r, 201)
		var result receipt
		decodeResponse(t, r, &result)
		return result.ID
	}
	feed := func(project, token, host, cursor string, limit, status int) client.HostWakeAttentionPage {
		t.Helper()
		r := a.call("GET", "/api/v1/projects/"+project+"/wake/attention?host="+host+"&cursor="+url.QueryEscape(cursor)+"&limit="+strconv.Itoa(limit), token, "", nil)
		progressOK(t, r, status)
		if status != 200 {
			return client.HostWakeAttentionPage{}
		}
		if strings.Contains(r.Body.String(), "private-note") || strings.Contains(r.Body.String(), "resource_id") || strings.Contains(r.Body.String(), "payload") || strings.Contains(r.Body.String(), "sender") {
			t.Fatalf("feed exposed message details: %s", r.Body)
		}
		var page client.HostWakeAttentionPage
		decodeResponse(t, r, &page)
		if page.NextCursor == "" {
			t.Fatal("no cursor")
		}
		return page
	}
	check := func(host string, generation int64, status int) {
		t.Helper()
		r := a.call("GET", base+"/wake/claims/"+scout+"?host="+host+"&generation="+strconv.FormatInt(generation, 10), manager, "", nil)
		progressOK(t, r, status)
		if status != 200 {
			return
		}
		var result client.HostWakeClaim
		decodeResponse(t, r, &result)
		if result.ClaimGeneration != generation || result.Kind != "codex" || result.WorkerID != scout || result.Target != "test-thread" {
			t.Fatalf("claim %+v", result)
		}
	}
	claim(writer, scout, "no-manage", "BenDesktop", "test-thread", true, 403)
	progressOK(t, a.callWorker("PUT", location(scout), manager, dispatch, "no-other-worker", map[string]any{"kind": "codex", "host": "BenDesktop", "target": "test-thread", "host_wake": true}), 403)
	claim(manager, scout, "scout-self-claim", "BenDesktop", "test-thread", false, 200)
	progressOK(t, a.callWorker("PUT", location(scout), manager, dispatch, "cannot-replace", map[string]any{"kind": "codex", "host": "BenDesktop", "target": "other-thread", "host_wake": true}), 403)
	progressOK(t, a.callWorker("PUT", location(scout), manager, dispatch, "activate", map[string]any{"kind": "codex", "host": "BenDesktop", "target": "test-thread", "host_wake": true}), 200)
	claim(writer, dispatch, "legacy", "BenDesktop", "dispatch-thread", false, 200)
	other := a.createWorker(p, "Other Host")
	claim(manager, other, "foreign-host", "OtherHost", "other-thread", true, 200)
	msg("preexisting", scout)
	first := feed(p, manager, "BENDESKTOP", "", 1, 200)
	if len(first.Items) != 0 || first.HasMore {
		t.Fatalf("initial feed replayed: %+v", first)
	}
	feed(p, writer, "bendESKTOP", first.NextCursor, 1, 403)
	feed(p, manager, "OtherHost", first.NextCursor, 1, 400)
	different := a.createProject("different-scope", "synthetic/different-scope")
	feed(different, a.admin, "BenDesktop", first.NextCursor, 1, 400)
	msg("eligible", scout)
	msg("legacy-excluded", dispatch)
	msg("foreign-excluded", other)
	progressOK(t, a.callWorker("POST", base+"/jobs", writer, dispatch, "ready-job", map[string]any{"worker_id": scout, "title": "Private job"}), 201)
	page1 := feed(p, manager, "bendESKTOP", first.NextCursor, 1, 200)
	if len(page1.Items) != 1 || !page1.HasMore || page1.Items[0].WorkerID != scout || page1.Items[0].EventType != "message.sent" {
		t.Fatalf("first page %+v", page1)
	}
	page2 := feed(p, manager, "BenDesktop", page1.NextCursor, 1, 200)
	if len(page2.Items) != 1 || page2.HasMore || page2.Items[0].WorkerID != scout || page2.Items[0].EventType != "job.ready" || page2.Items[0].Sequence <= page1.Items[0].Sequence {
		t.Fatalf("second page %+v", page2)
	}
	generation := page1.Items[0].ClaimGeneration
	check("BenDesktop", generation, 200)
	check("WrongHost", generation, 404)
	claim(manager, scout, "same-generation", "BenDesktop", "test-thread", false, 200)
	check("BenDesktop", generation, 200)
	progressOK(t, a.call("PUT", pausePath(p, scout), writer, "pause-host", pauseRequest(0, true, "Quiet")), 200)
	check("BenDesktop", generation, 404)
	msg("paused", scout)
	paused := feed(p, manager, "BenDesktop", page2.NextCursor, 10, 200)
	if len(paused.Items) != 0 {
		t.Fatalf("paused item %+v", paused)
	}
	progressOK(t, a.call("PUT", pausePath(p, scout), writer, "resume-host", pauseRequest(1, false, "")), 200)
	check("BenDesktop", generation, 200)
	msg("discard-on-clear", scout)
	progressOK(t, a.call("DELETE", location(scout), writer, "clear-host", struct{}{}), 200)
	check("BenDesktop", generation, 404)
	claim(manager, scout, "reclaim-host", "BenDesktop", "test-thread", true, 200)
	check("BenDesktop", generation, 404)
	msg("after-reclaim", scout)
	reclaimed := feed(p, manager, "BenDesktop", paused.NextCursor, 10, 200)
	if len(reclaimed.Items) != 1 || reclaimed.Items[0].ClaimGeneration <= generation {
		t.Fatalf("reclaim delivered old attention: %+v", reclaimed)
	}
	check("BenDesktop", reclaimed.Items[0].ClaimGeneration, 200)
	claim(writer, scout, "return-to-legacy", "BenDesktop", "new-thread", false, 200)
	check("BenDesktop", reclaimed.Items[0].ClaimGeneration, 404)
	retiring := a.createWorker(p, "Disposable")
	claim(manager, retiring, "enroll-retired", "BenDesktop", "retiring-thread", true, 200)
	retiringMsg := msg("retiring", retiring)
	retiringPage := feed(p, manager, "BenDesktop", reclaimed.NextCursor, 10, 200)
	if len(retiringPage.Items) != 1 || retiringPage.Items[0].WorkerID != retiring {
		t.Fatalf("retiring worker initially missing: %+v", retiringPage)
	}
	progressOK(t, a.callWorker("POST", base+"/messages/"+retiringMsg+"/ack", manager, dispatch, "ack-before-retire", map[string]string{"worker_id": retiring}), 200)
	progressOK(t, a.callWorker("POST", base+"/workers/"+retiring+"/retire", manager, dispatch, "retire-host", struct{}{}), 200)
	progressOK(t, a.call("GET", base+"/wake/claims/"+retiring+"?host=BenDesktop&generation="+strconv.FormatInt(retiringPage.Items[0].ClaimGeneration, 10), manager, "", nil), 404)
	if retired := feed(p, manager, "BenDesktop", reclaimed.NextCursor, 10, 200); len(retired.Items) != 0 {
		t.Fatalf("retired worker appeared %+v", retired)
	}
	progressOK(t, a.call("PUT", base+"/credentials/"+credential.ID, a.admin, "remove-manager", map[string]any{"expected_permissions": permissions, "permissions": []string{"read", "write"}}), 200)
	progressOK(t, a.callWorker("PUT", location(scout), manager, dispatch, "activate", map[string]any{"kind": "codex", "host": "BenDesktop", "target": "test-thread", "host_wake": true}), 403)
	feed(p, manager, "BenDesktop", reclaimed.NextCursor, 10, 403)
}

// The host feed arrives over the same persistent event stream as worker
// feeds: a commit hint delivers the enrolled worker's attention with no
// polling, and other workers' messages advance nothing.
func TestHostWakeStreamDeliversOnCommit(t *testing.T) {
	a, p, writer, scout, dispatch, _, _ := primaryFixture(t)
	if err := inbox.EnsureSchema(t.Context(), a.store); err != nil {
		t.Fatal(err)
	}
	inbox.Register(a.mux, a.store)
	server.RegisterMessageStream(a.mux, a.store, t.Context())
	manager := "wake-stream-operator"
	base := "/api/v1/projects/" + p
	hash := sha256.Sum256([]byte(manager))
	progressOK(t, a.call("POST", base+"/credentials", a.admin, "wake-stream-grant", map[string]any{"token_sha256": hex.EncodeToString(hash[:]), "permissions": []string{"read", "write", "manage"}}), 200)
	location := base + "/workers/" + scout + "/wake-location"
	progressOK(t, a.callWorker("PUT", location, manager, scout, "self", map[string]any{"kind": "codex", "host": "BenDesktop", "target": "test-thread"}), 200)
	progressOK(t, a.callWorker("PUT", location, manager, dispatch, "enroll", map[string]any{"kind": "codex", "host": "BenDesktop", "target": "test-thread", "host_wake": true}), 200)
	head := a.call("GET", base+"/wake/attention?host=BenDesktop", manager, "", nil)
	progressOK(t, head, 200)
	var snapshot client.HostWakeAttentionPage
	decodeResponse(t, head, &snapshot)

	httpServer := httptest.NewServer(a.mux)
	defer httpServer.Close()
	request, err := http.NewRequestWithContext(t.Context(), "GET", httpServer.URL+base+"/message-events/stream?host=bendesktop&cursor="+url.QueryEscape(snapshot.NextCursor), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+manager)
	request.Header.Set("Accept", "text/event-stream")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatal(response.Status, response.Header)
	}
	frames := make(chan client.HostWakeAttentionPage, 8)
	go func() {
		reader := bufio.NewScanner(response.Body)
		event := ""
		for reader.Scan() {
			line := reader.Text()
			if strings.HasPrefix(line, "event: ") {
				event = strings.TrimPrefix(line, "event: ")
			}
			if strings.HasPrefix(line, "data: ") && event == "host-wake" {
				var page client.HostWakeAttentionPage
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &page) == nil {
					frames <- page
				}
			}
		}
		close(frames)
	}()
	next := func() client.HostWakeAttentionPage {
		t.Helper()
		select {
		case page := <-frames:
			return page
		case <-time.After(5 * time.Second):
			t.Fatal("no host wake frame")
		}
		return client.HostWakeAttentionPage{}
	}
	if initial := next(); len(initial.Items) != 0 {
		t.Fatalf("initial frame replayed: %+v", initial)
	}
	// Another worker's message is not this host's attention: at most it
	// advances the cursor.
	progressOK(t, a.callWorker("POST", base+"/messages", writer, scout, "other", map[string]any{"recipient_worker_id": dispatch, "body": "private-other"}), 201)
	progressOK(t, a.callWorker("POST", base+"/messages", writer, dispatch, "eligible", map[string]any{"recipient_worker_id": scout, "body": "private-eligible"}), 201)
	// Pages that only advance the cursor (the other message) carry no items.
	got := next()
	for len(got.Items) == 0 {
		got = next()
	}
	if len(got.Items) != 1 || got.Items[0].WorkerID != scout || got.Items[0].EventType != "message.sent" || got.Items[0].Target != "test-thread" {
		t.Fatalf("stream page %+v", got)
	}
}
