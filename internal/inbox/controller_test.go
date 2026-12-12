package inbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

func controllerNotice(t *testing.T, f *fixture, key, recipient, body string) string {
	t.Helper()
	var id string
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		id, err = inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: "service-lifecycle-sync"}, key, recipient, body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func controllerRead(t *testing.T, f *fixture, path string, optin bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer "+f.clientA)
	r.Header.Set("X-FC-Worker", f.recipient)
	if optin {
		r.Header.Set(core.InboxOriginHeader, "controller-v1")
	}
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}

func TestControllerInboxDurableDedupeOriginProjectionAndOneWay(t *testing.T) {
	f := setup(t)
	id := controllerNotice(t, f, "terminal-pr-2", f.recipient, "PR #2 merged")
	if got := controllerNotice(t, f, "terminal-pr-2", f.recipient, "PR #2 merged"); got != id {
		t.Fatal("replay changed identity", got, id)
	}
	var messages, events int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE id=?`, id).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE event_type='message.sent' AND resource_id=? AND actor_id='service-lifecycle-sync'`, id).Scan(&events); err != nil || messages != 1 || events != 1 {
		t.Fatal("dedupe/provenance lost", messages, events, err)
	}
	path := f.path(f.a, "inbox/"+f.recipient) + "?limit=1"
	old := controllerRead(t, f, path, false)
	current := controllerRead(t, f, path, true)
	var oldPage, currentPage struct {
		Items []map[string]any `json:"items"`
	}
	if old.Code != 200 || json.Unmarshal(old.Body.Bytes(), &oldPage) != nil || len(oldPage.Items) != 0 {
		t.Fatal("old projection included Controller", old.Code, old.Body.String())
	}
	if current.Code != 200 || json.Unmarshal(current.Body.Bytes(), &currentPage) != nil || len(currentPage.Items) != 1 || currentPage.Items[0]["origin_kind"] != "controller" || currentPage.Items[0]["sender_worker_id"] != "" {
		t.Fatal(current.Code, current.Body.String())
	}
	messagePath := f.path(f.a, "messages/"+id)
	if r := controllerRead(t, f, messagePath, false); r.Code != 404 {
		t.Fatal("old selected read exposed Controller", r.Code)
	}
	full := controllerRead(t, f, messagePath, true)
	var message map[string]any
	if full.Code != 200 || json.Unmarshal(full.Body.Bytes(), &message) != nil || message["body"] != "PR #2 merged" {
		t.Fatal(full.Code, full.Body.String())
	}
	conversation := message["conversation_id"].(string)
	if r := controllerRead(t, f, f.path(f.a, "conversations/"+conversation), false); r.Code != 404 {
		t.Fatal("old conversation read exposed Controller", r.Code)
	}
	if r := controllerRead(t, f, f.path(f.a, "conversations/"+conversation), true); r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	for _, refusal := range []struct {
		key    string
		body   map[string]any
		status int
		code   string
	}{
		{"controller-reply-refused", map[string]any{"recipient_worker_id": f.sender, "body": "reply", "reply_to_message_id": id}, 409, "controller_message_one_way"},
		{"controller-origin-refused", map[string]any{"recipient_worker_id": f.recipient, "body": "forged", "origin_kind": "controller"}, 400, "validation_failed"},
	} {
		w := f.request(http.MethodPost, f.path(f.a, "messages"), f.clientA, f.recipient, refusal.key, refusal.body)
		var response struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if w.Code != refusal.status || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Error.Code != refusal.code {
			t.Fatal("unexpected refusal", w.Code, w.Body.String())
		}
	}
	ack := f.request(http.MethodPost, messagePath+"/ack", f.clientA, f.recipient, "ack-controller", map[string]any{})
	if ack.Code != 200 {
		t.Fatal(ack.Code, ack.Body.String())
	}
	delivery := controllerRead(t, f, messagePath+"/delivery", true)
	if delivery.Code != 200 || !strings.Contains(delivery.Body.String(), `"acknowledged":true`) {
		t.Fatal(delivery.Code, delivery.Body.String())
	}
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB()); err != nil {
		t.Fatal(err)
	}
}

func controllerRows(t *testing.T, db *sql.DB, q string) [][]any {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out [][]any
	for rows.Next() {
		v := make([]any, len(cols))
		ptr := make([]any, len(cols))
		for i := range v {
			ptr[i] = &v[i]
		}
		if err = rows.Scan(ptr...); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestControllerInboxProjectionPagingEventsAndOldCursorRecovery(t *testing.T) {
	f := setup(t)
	initial := controllerRead(t, f, f.path(f.a, "inbox/"+f.recipient+"/snapshot"), false)
	var snapshot struct {
		EventCursor string `json:"event_cursor"`
	}
	if initial.Code != 200 || json.Unmarshal(initial.Body.Bytes(), &snapshot) != nil {
		t.Fatal(initial.Code, initial.Body.String())
	}
	id := controllerNotice(t, f, "projection-notice", f.recipient, "PR #3 closed")
	oldEvents := controllerRead(t, f, f.path(f.a, "message-events")+"?cursor="+url.QueryEscape(snapshot.EventCursor)+"&limit=1", false)
	var oldFeed struct {
		Items  []map[string]any `json:"items"`
		Cursor string           `json:"cursor"`
	}
	if oldEvents.Code != 200 || json.Unmarshal(oldEvents.Body.Bytes(), &oldFeed) != nil || len(oldFeed.Items) != 0 || (oldFeed.Cursor == "" || oldFeed.Cursor == snapshot.EventCursor) {
		t.Fatal("old feed did not safely advance", oldEvents.Code, oldEvents.Body.String())
	}
	fresh := controllerRead(t, f, f.path(f.a, "inbox/"+f.recipient+"/snapshot"), true)
	if fresh.Code != 200 || !strings.Contains(fresh.Body.String(), id) {
		t.Fatal("new snapshot lost unacknowledged old-feed notice", fresh.Code, fresh.Body.String())
	}
	first := f.send(f.a, f.clientA, f.sender, f.recipient, "worker-first", "", "")
	second := f.send(f.a, f.clientA, f.sender, f.recipient, "worker-second", "", "")
	path := f.path(f.a, "inbox/"+f.recipient) + "?limit=1"
	var oldPage, newPage struct {
		Items   []map[string]any `json:"items"`
		Cursor  string           `json:"cursor"`
		HasMore bool             `json:"has_more"`
	}
	old := controllerRead(t, f, path, false)
	new := controllerRead(t, f, path, true)
	if old.Code != http.StatusOK || json.Unmarshal(old.Body.Bytes(), &oldPage) != nil || len(oldPage.Items) != 1 || oldPage.Items[0]["id"] != first.ID || !oldPage.HasMore {
		t.Fatal("old list filtered after LIMIT", old.Code, old.Body.String())
	}
	if new.Code != http.StatusOK || json.Unmarshal(new.Body.Bytes(), &newPage) != nil || len(newPage.Items) != 1 || newPage.Items[0]["id"] != id || !newPage.HasMore {
		t.Fatal(new.Code, new.Body.String())
	}
	if r := controllerRead(t, f, path+"&cursor="+url.QueryEscape(oldPage.Cursor), true); r.Code != 400 {
		t.Fatal("old cursor crossed projection", r.Code)
	}
	if r := controllerRead(t, f, path+"&cursor="+url.QueryEscape(newPage.Cursor), false); r.Code != 400 {
		t.Fatal("new cursor crossed projection", r.Code)
	}
	start := oldFeed.Cursor
	oldFeed.Items, oldFeed.Cursor = nil, ""
	oldEvents = controllerRead(t, f, f.path(f.a, "message-events")+"?cursor="+url.QueryEscape(start)+"&limit=1", false)
	if oldEvents.Code != 200 || json.Unmarshal(oldEvents.Body.Bytes(), &oldFeed) != nil || len(oldFeed.Items) != 1 || oldFeed.Items[0]["resource_id"] != first.ID || oldFeed.Cursor == "" || oldFeed.Cursor == start {
		t.Fatal("old event feed did not resume at first worker event", oldEvents.Code, oldEvents.Body.String())
	}
	start = oldFeed.Cursor
	oldFeed.Items, oldFeed.Cursor = nil, ""
	oldEvents = controllerRead(t, f, f.path(f.a, "message-events")+"?cursor="+url.QueryEscape(start)+"&limit=1", false)
	if oldEvents.Code != 200 || json.Unmarshal(oldEvents.Body.Bytes(), &oldFeed) != nil || len(oldFeed.Items) != 1 || oldFeed.Items[0]["resource_id"] != second.ID {
		t.Fatal("old event feed did not resume at second worker event", oldEvents.Code, oldEvents.Body.String())
	}
}

func TestControllerInboxRollbackChangedKeyAndRetiredRecipient(t *testing.T) {
	f := setup(t)
	rollback := errors.New("controlled rollback")
	countSent := func() int {
		t.Helper()
		var count int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE project_id=? AND event_type='message.sent'`, f.a).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := countSent()
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: "service-lifecycle-sync"}, "rolled-back", f.recipient, "notice"); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("expected controlled rollback, got %v", err)
	}
	if got := countSent(); got != before {
		t.Fatalf("rolled-back send changed event count: %d != %d", got, before)
	}
	if got := controllerRows(t, f.store.DB(), `SELECT id FROM inbox_messages WHERE origin_kind='controller'`); len(got) != 0 {
		t.Fatal("rolled-back message survived", got)
	}
	id := controllerNotice(t, f, "rolled-back", f.recipient, "notice")
	err = f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: "service-lifecycle-sync"}, "rolled-back", f.recipient, "changed")
		return err
	})
	var conflict *core.Error
	if !errors.As(err, &conflict) || conflict.Code != "idempotency_conflict" {
		t.Fatal("changed key silently rewrote notice", err)
	}
	retired := f.create(f.path(f.a, "workers"), map[string]any{"name": "Retired recipient"}, "")
	if _, err = f.store.DB().Exec(`INSERT INTO worker_retirements VALUES(?,?,'2026-11-02T00:00:00Z','service-lifecycle-sync')`, f.a, retired); err != nil {
		t.Fatal(err)
	}
	if got := controllerNotice(t, f, "skip-retired", retired, "not delivered"); got != "" {
		t.Fatal("retired recipient received a notice", got)
	}
	if got := controllerRows(t, f.store.DB(), `SELECT id FROM inbox_messages WHERE origin_kind='controller'`); len(got) != 1 || got[0][0] != id {
		t.Fatal("replay/skip changed originals", got)
	}
	if got := countSent(); got != before+1 {
		t.Fatalf("successful retry should add exactly one event: %d != %d", got, before+1)
	}
}
