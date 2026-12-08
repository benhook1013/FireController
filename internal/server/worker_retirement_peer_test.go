package server_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benhook1013/FireController/internal/client"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/profile"
)

func TestWorkerRetirementPeerAckFeedKeepsOriginalWireAndAudit(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	base := "/api/v1/projects/" + project
	live := httptest.NewServer(f.handler)
	defer live.Close()
	credential := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(credential, []byte(f.admin), 0600); err != nil {
		t.Fatal(err)
	}
	recipient, err := client.New(t.Context(), profile.Binding{Context: profile.Context{Profile: "fixture", ServerURL: live.URL, InstanceID: f.store.InstanceID(), ProjectID: project, WorkerID: target}, CredentialFile: credential})
	if err != nil {
		t.Fatal(err)
	}
	defer recipient.Close()
	snapshot, err := recipient.InboxSnapshot(t.Context(), client.PageOptions{}, client.InboxFilter{})
	if err != nil {
		t.Fatal(err)
	}
	message := retirementJSON(t, f, "POST", base+"/messages", f.admin, actor, map[string]any{"recipient_worker_id": target, "body": "Synthetic coordination"}, 201)["id"].(string)
	retirementJSON(t, f, "POST", base+"/messages/"+message+"/ack", f.admin, actor, map[string]any{"worker_id": target}, 200)
	events, err := recipient.MessageEvents(t.Context(), snapshot.EventCursor, 100, 0)
	if err != nil {
		t.Fatal("actual typed feed rejected on-behalf ACK", err)
	}
	if len(events.Items) != 2 || events.Items[1].Type != "message.acknowledged" || events.Items[1].ResourceID != message || events.Items[1].Payload.RecipientWorkerID != target || events.Items[1].Payload.ConversationID == "" {
		t.Fatal("feed facts changed", events)
	}
	// Replay the same cursor to inspect the original JSON, before the typed
	// client drops fields outside its payload type.
	query := url.Values{"cursor": {snapshot.EventCursor}, "limit": {"100"}}
	w := request(f.handler, http.MethodGet, base+"/message-events?"+query.Encode(), f.admin, "", target, "")
	var wire struct {
		Items []struct {
			Type       string `json:"type"`
			ResourceID string `json:"resource_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &wire); w.Code != http.StatusOK || err != nil ||
		len(wire.Items) != 2 || wire.Items[1].Type != "message.acknowledged" || wire.Items[1].ResourceID != message ||
		strings.Contains(w.Body.String(), `"actor_worker_id"`) {
		t.Fatalf("raw feed lost ACK identity or exposed private audit metadata: HTTP %d, decode error %v", w.Code, err)
	}
	var stored string
	if err = f.store.DB().QueryRow(`SELECT payload_json FROM events WHERE project_id=? AND event_type='message.acknowledged' AND resource_id=?`, project, message).Scan(&stored); err != nil || !strings.Contains(stored, `"actor_worker_id":"`+actor+`"`) {
		t.Fatal("durable actor attribution was lost", err)
	}
}

func TestWorkerRetirementPeerBrowserOriginalManagementCeiling(t *testing.T) {
	f, project, actor, target := retirementFixture(t)
	base := "/api/v1/projects/" + project
	token := "synthetic-promoted-writer-token-1234567"
	f.grant(t, project, token, true)
	oldID := strings.Repeat("a", 32)
	oldCookie := browserActionsLogin(t, f, project, token, oldID, false)
	if _, err := f.store.DB().Exec(`UPDATE grants SET can_manage=1 WHERE project_id=?`, project); err != nil {
		t.Fatal(err)
	}
	managerID := strings.Repeat("b", 32)
	managerCookie := browserActionsLogin(t, f, project, token, managerID, true)
	message := retirementJSON(t, f, "POST", base+"/messages", f.admin, actor, map[string]any{"recipient_worker_id": target, "body": "Synthetic pending message"}, 201)["id"].(string)
	path := base + "/messages/" + message + "/ack"
	body := `{"worker_id":"` + target + `"}`
	before := count(t, f.store, "receipts")
	require(t, serveBrowserAction(f, browserActionRequest(f, http.MethodPost, path, oldID, oldCookie, actor, "original-key", body)), 403)
	if count(t, f.store, "receipts") != before {
		t.Fatal("old writer cookie performed management work")
	}
	first := serveBrowserAction(f, browserActionRequest(f, http.MethodPost, path, managerID, managerCookie, actor, "original-key", body))
	require(t, first, 200)
	require(t, serveBrowserAction(f, browserActionRequest(f, http.MethodPost, path, oldID, oldCookie, actor, "original-key", body)), 403)
	replay := serveBrowserAction(f, browserActionRequest(f, http.MethodPost, path, managerID, managerCookie, actor, "original-key", body))
	require(t, replay, 200)
	if replay.Body.String() != first.Body.String() {
		t.Fatal("original manager replay changed")
	}
	if _, err := f.store.DB().Exec(`UPDATE grants SET can_manage=0 WHERE project_id=?`, project); err != nil {
		t.Fatal(err)
	}
	require(t, serveBrowserAction(f, browserActionRequest(f, http.MethodPost, path, managerID, managerCookie, actor, "original-key", body)), 403)
	require(t, request(f.handler, http.MethodPost, path, f.admin, "bearer-admin", actor, body), 200)
}

func TestNativeConnectorRecoversOnlyExactSelfRetirementReceipt(t *testing.T) {
	f, project, peer, self := retirementFixture(t)
	const token = "synthetic-self-retirement-connector"
	credential := f.grant(t, project, token, true)
	if _, err := f.store.DB().ExecContext(t.Context(), "INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)", credential, project, self); err != nil {
		t.Fatal(err)
	}
	workers := "/api/v1/projects/" + project + "/workers"
	const exactKey = "self-retirement"
	path := workers + "/" + self + "/retire"
	retire := func(path, key, body string) *httptest.ResponseRecorder {
		return request(f.handler, http.MethodPost, path, token, key, self, body)
	}
	first := retire(path, exactKey, "{}")
	if value := require(t, first, http.StatusOK); value["id"] != self || value["outcome"] != "retired" {
		t.Fatal("unexpected retirement receipt", value)
	}
	receipts, events := count(t, f.store, "receipts"), count(t, f.store, "events")
	t.Run("saturated readers bound initial recovery authorization", func(t *testing.T) {
		readerCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var readers []*sql.Conn
		defer func() {
			for _, conn := range readers {
				_ = conn.Close()
			}
		}()
		for range core.ReaderPoolSize {
			conn, err := f.store.DB().Conn(readerCtx)
			if err != nil {
				t.Fatal(err)
			}
			readers = append(readers, conn)
		}
		returned := make(chan *httptest.ResponseRecorder, 1)
		go func() { returned <- retire(path, exactKey, "{}") }()
		select {
		case timeout := <-returned:
			if code := require(t, timeout, http.StatusServiceUnavailable)["error"].(map[string]any)["code"]; code != "overloaded" {
				t.Fatal("wrong read deadline classification", code)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("retirement authorization did not return while readers were held")
		}
	})
	replay := retire(path, exactKey, "{}")
	require(t, replay, http.StatusOK)
	if first.Body.String() != replay.Body.String() {
		t.Fatal("exact recovery changed the receipt")
	}
	require(t, retire(path, "another-retirement", "{}"), http.StatusUnauthorized)
	require(t, retire(path, exactKey, `{"reason":"another request"}`), http.StatusUnauthorized)
	require(t, retire(workers+"/"+peer+"/retire", exactKey, "{}"), http.StatusUnauthorized)
	require(t, request(f.handler, http.MethodGet, workers, token, "", self, ""), http.StatusUnauthorized)
	require(t, request(f.handler, http.MethodPost, workers, token, exactKey, self, `{"name":"New worker"}`), http.StatusUnauthorized)

	if _, err := f.store.DB().ExecContext(t.Context(), "UPDATE grants SET can_write=0 WHERE credential_id=? AND project_id=?", credential, project); err != nil {
		t.Fatal(err)
	}
	require(t, retire(path, exactKey, "{}"), http.StatusUnauthorized)
	if _, err := f.store.DB().ExecContext(t.Context(), "UPDATE grants SET can_write=1 WHERE credential_id=? AND project_id=?", credential, project); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(t.Context(), "UPDATE credentials SET revoked=1 WHERE id=?", credential); err != nil {
		t.Fatal(err)
	}
	require(t, retire(path, exactKey, "{}"), http.StatusUnauthorized)
	if receipts != count(t, f.store, "receipts") || events != count(t, f.store, "events") || count(t, f.store, "worker_retirements") != 1 {
		t.Fatal("retirement recovery or refused operations changed state")
	}
}

func TestNativeConnectorRecoversItsExactPeerRetirementReceipt(t *testing.T) {
	f, project, peer, self := retirementFixture(t)
	const token = "synthetic-peer-retirement-connector"
	credential := f.grant(t, project, token, true)
	if _, err := f.store.DB().ExecContext(t.Context(), "INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)", credential, project, self); err != nil {
		t.Fatal(err)
	}
	workers := "/api/v1/projects/" + project + "/workers"
	retire := func(worker, key, body string) *httptest.ResponseRecorder {
		return request(f.handler, http.MethodPost, workers+"/"+worker+"/retire", token, key, self, body)
	}
	const peerKey = "retire-peer"
	first := retire(peer, peerKey, "{}")
	if value := require(t, first, http.StatusOK); value["id"] != peer || value["outcome"] != "retired" {
		t.Fatal("unexpected peer retirement receipt", value)
	}
	require(t, retire(self, "retire-self", "{}"), http.StatusOK)
	receipts, events := count(t, f.store, "receipts"), count(t, f.store, "events")
	replay := retire(peer, peerKey, "{}")
	require(t, replay, http.StatusOK)
	if first.Body.String() != replay.Body.String() {
		t.Fatal("exact peer recovery changed the receipt")
	}
	require(t, retire(peer, "new-peer-key", "{}"), http.StatusUnauthorized)
	require(t, retire(self, peerKey, "{}"), http.StatusUnauthorized)
	require(t, retire(peer, peerKey, `{"reason":"wrong body"}`), http.StatusUnauthorized)
	if _, err := f.store.DB().ExecContext(t.Context(), "UPDATE grants SET can_write=0 WHERE credential_id=? AND project_id=?", credential, project); err != nil {
		t.Fatal(err)
	}
	require(t, retire(peer, peerKey, "{}"), http.StatusUnauthorized)
	if receipts != count(t, f.store, "receipts") || events != count(t, f.store, "events") {
		t.Fatal("peer receipt recovery changed state")
	}
}

type delayedRetirementBody struct {
	io.Reader
	delay   time.Duration
	started chan struct{}
	resume  <-chan struct{}
}

func (r *delayedRetirementBody) Read(p []byte) (int, error) {
	if r.started != nil {
		close(r.started)
		r.started = nil
		<-r.resume
	}
	if r.delay != 0 {
		time.Sleep(r.delay)
		r.delay = 0
	}
	return r.Reader.Read(p)
}

func TestNativeConnectorRetirementReplayAfterAuthorizationRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, project, _, self := retirementFixture(t)
		const token = "synthetic-delayed-retirement-connector"
		credential := f.grant(t, project, token, true)
		if _, err := f.store.DB().ExecContext(t.Context(), "INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)", credential, project, self); err != nil {
			t.Fatal(err)
		}
		path := "/api/v1/projects/" + project + "/workers/" + self + "/retire"
		const key = "slow-self-retirement"
		receipts, events := count(t, f.store, "receipts"), count(t, f.store, "events")
		resume, started := make(chan struct{}), make(chan struct{})
		defer close(resume)
		body := &delayedRetirementBody{Reader: strings.NewReader("{}"), delay: 3 * time.Second, started: started, resume: resume}
		r := httptest.NewRequest(http.MethodPost, path, body)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("X-FC-Worker", self)
		w := httptest.NewRecorder()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			f.handler.ServeHTTP(w, r)
		}()
		select {
		case <-started:
		case <-finished:
			t.Fatal("retirement returned before reading the body")
		}
		first := request(f.handler, http.MethodPost, path, token, key, self, "{}")
		require(t, first, http.StatusOK)
		resume <- struct{}{}
		<-finished
		require(t, w, http.StatusOK)
		if count(t, f.store, "worker_retirements") != 1 ||
			count(t, f.store, "receipts") != receipts+1 || count(t, f.store, "events") != events+1 {
			t.Fatal("exact replay did not preserve a single retirement mutation")
		}
		if w.Body.String() != first.Body.String() {
			t.Fatal("slow exact recovery returned a different receipt")
		}
	})
}

func TestRetiredConnectorReplaysExistingWorkerPauseReceipt(t *testing.T) {
	f, project, _, self := retirementFixture(t)
	const token = "synthetic-pause-replay-connector"
	credential := f.grant(t, project, token, true)
	if _, err := f.store.DB().ExecContext(t.Context(), "INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)", credential, project, self); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/projects/" + project + "/workers/" + self
	const body = `{"expected_revision":0,"paused":true,"reason":"Synthetic pause"}`
	first := request(f.handler, http.MethodPut, path+"/pause", token, "pause-before-retirement", self, body)
	require(t, first, http.StatusOK)
	require(t, request(f.handler, http.MethodPost, path+"/retire", token, "retire-after-pause", self, "{}"), http.StatusOK)
	receipts, events := count(t, f.store, "receipts"), count(t, f.store, "events")
	exact := request(f.handler, http.MethodPut, path+"/pause", token, "pause-before-retirement", self, body)
	require(t, exact, http.StatusOK)
	if exact.Body.String() != first.Body.String() {
		t.Fatal("existing pause receipt changed after retirement")
	}
	require(t, request(f.handler, http.MethodPut, path+"/pause", token, "fresh-pause", self, body), http.StatusUnauthorized)
	if receipts != count(t, f.store, "receipts") || events != count(t, f.store, "events") || count(t, f.store, "worker_pause_history") != 1 {
		t.Fatal("pause recovery changed durable state")
	}
}

func TestNativeConnectorRetirementReplayGetsFreshBudgetAfterBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, project, _, self := retirementFixture(t)
		const token = "synthetic-delayed-retirement-connector"
		credential := f.grant(t, project, token, true)
		if _, err := f.store.DB().ExecContext(t.Context(), "INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)", credential, project, self); err != nil {
			t.Fatal(err)
		}
		path := "/api/v1/projects/" + project + "/workers/" + self + "/retire"
		const key = "slow-self-retirement"
		first := request(f.handler, http.MethodPost, path, token, key, self, "{}")
		require(t, first, http.StatusOK)
		body := &delayedRetirementBody{Reader: strings.NewReader("{}"), delay: 3 * time.Second}
		r := httptest.NewRequest(http.MethodPost, path, body)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("X-FC-Worker", self)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		require(t, w, http.StatusOK)
		if w.Body.String() != first.Body.String() {
			t.Fatal("slow exact recovery returned a different receipt")
		}

		// The fresh recovery read must still honor an earlier original
		// request deadline, even when its body finishes successfully.
		receipts, events := count(t, f.store, "receipts"), count(t, f.store, "events")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, path,
			&delayedRetirementBody{Reader: strings.NewReader("{}"), delay: 3 * time.Second})
		request.Header = r.Header.Clone()
		expired := httptest.NewRecorder()
		f.handler.ServeHTTP(expired, request)
		require(t, expired, http.StatusServiceUnavailable)
		if count(t, f.store, "receipts") != receipts || count(t, f.store, "events") != events {
			t.Fatal("expired recovery changed durable state")
		}
	})
}

func TestRetiredConnectorExactReceiptsOnUTF16Store(t *testing.T) {
	for _, encoding := range []string{"UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "firecontroller.sqlite")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.ExecContext(t.Context(), "PRAGMA encoding='"+encoding+"'; CREATE TABLE fixture_encoding(x); DROP TABLE fixture_encoding")
			closeErr := db.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("initialize store encoding: %v, %v", err, closeErr)
			}

			f, project, peer, worker := retirementFixtureFrom(t, setupInDir(t, dir))
			var storedEncoding string
			if err := f.store.DB().QueryRowContext(t.Context(), "PRAGMA encoding").Scan(&storedEncoding); err != nil || storedEncoding != encoding {
				t.Fatalf("store encoding=%q, want %q: %v", storedEncoding, encoding, err)
			}
			const token = "synthetic-utf16-receipt-connector"
			credential := f.grant(t, project, token, true)
			if _, err := f.store.DB().ExecContext(t.Context(), "INSERT INTO connector_credentials(credential_id,project_id,worker_id) VALUES(?,?,?)", credential, project, worker); err != nil {
				t.Fatal(err)
			}
			path = "/api/v1/projects/" + project + "/workers/" + worker
			pause := func() *httptest.ResponseRecorder {
				return request(f.handler, http.MethodPut, path+"/pause", token, "pause-before-retirement", worker, `{"expected_revision":0,"paused":true,"reason":"Ordinary pause"}`)
			}
			peerPause := func() *httptest.ResponseRecorder {
				return request(f.handler, http.MethodPut, "/api/v1/projects/"+project+"/workers/"+peer+"/pause", token, "pause-peer-before-retirement", worker, `{"expected_revision":0,"paused":true,"reason":"Ordinary peer pause"}`)
			}
			retire := func() *httptest.ResponseRecorder {
				return request(f.handler, http.MethodPost, path+"/retire", token, "retire-self", worker, "{}")
			}
			firstPause, firstPeerPause := pause(), peerPause()
			require(t, firstPause, http.StatusOK)
			if receipt := require(t, firstPeerPause, http.StatusOK); receipt["id"] != peer || receipt["outcome"] != "updated" {
				t.Fatal("peer pause did not update the intended worker")
			}
			firstRetire := retire()
			require(t, firstRetire, http.StatusOK)
			receipts, events := count(t, f.store, "receipts"), count(t, f.store, "events")
			for _, pair := range [][2]*httptest.ResponseRecorder{{firstPause, pause()}, {firstPeerPause, peerPause()}, {firstRetire, retire()}} {
				require(t, pair[1], http.StatusOK)
				if pair[0].Body.String() != pair[1].Body.String() {
					t.Fatal("exact replay changed the original receipt")
				}
			}
			if receipts != count(t, f.store, "receipts") || events != count(t, f.store, "events") {
				t.Fatal("exact replay added a receipt or event")
			}
			var peerPauses int
			if err := f.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM worker_pause_history WHERE project_id=? AND worker_id=? AND actor_worker_id=?", project, peer, worker).Scan(&peerPauses); err != nil || peerPauses != 1 {
				t.Fatalf("peer pause history count = %d, want 1: %v", peerPauses, err)
			}
		})
	}
}
