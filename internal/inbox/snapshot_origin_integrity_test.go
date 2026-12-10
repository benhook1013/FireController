package inbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/backup"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
)

func TestInboxSnapshotPreservesLiteralDefaults(t *testing.T) {
	for _, defaultValue := range []string{"worker", "worker rewritten", "IF NOT EXISTS worker"} {
		t.Run(defaultValue, func(t *testing.T) {
			ctx := t.Context()
			store, err := core.Open(ctx, filepath.Join(t.TempDir(), "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			d := inbox.SchemaSQL(2)
			d[1] = strings.Replace(d[1], "DEFAULT 'worker'", "DEFAULT '"+defaultValue+"'", 1)
			if err := store.EnsureSchema(ctx, "inbox", inbox.SchemaSQL(1), []string{"DROP TABLE inbox_messages", d[1], d[3], d[4]}); err != nil {
				t.Fatal(err)
			}
			if err := inbox.ValidateSnapshot(ctx, store.DB(), 2); (err == nil) != (defaultValue == "worker") {
				t.Fatalf("unexpected snapshot decision for %q: %v", defaultValue, err)
			}
		})
	}
}

func TestInboxSnapshotRequiresConsistentOriginOnRetainedHandling(t *testing.T) {
	for _, tc := range []struct{ origin, action, stored string }{
		{"controller", "seen", "{}"},
		{"controller", "ack", "null"},
		{"worker", "seen", `"controller"`},
		{"worker", "ack", "null"},
	} {
		t.Run(tc.origin+"_"+tc.action, func(t *testing.T) {
			f := setup(t)
			var id string
			if tc.origin == "controller" {
				id = controllerNotice(t, f, "handling-test", f.recipient, "Fixture controller notice")
			} else {
				w := f.request(http.MethodPost, f.path(f.a, "messages"), f.clientA, f.sender, "fixture-send", map[string]any{"recipient_worker_id": f.recipient, "body": "Fixture worker message"})
				if w.Code != http.StatusCreated {
					t.Fatalf("send: %d %s", w.Code, w.Body)
				}
				if err := f.store.DB().QueryRow(`SELECT id FROM inbox_messages WHERE body='Fixture worker message'`).Scan(&id); err != nil {
					t.Fatal(err)
				}
			}
			w := f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/"+tc.action), f.clientA, f.recipient, "fixture-handle", map[string]any{})
			if w.Code != 200 {
				t.Fatalf("handling: %d %s", w.Code, w.Body)
			}
			if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
				t.Fatal("valid snapshot:", err)
			}
			event := "message.seen"
			if tc.action == "ack" {
				event = "message.acknowledged"
			}
			set := `json_set(payload_json,'$.origin_kind',json(?))`
			arg := tc.stored
			if tc.stored == "{}" {
				set = `json_remove(payload_json,?)`
				arg = "$.origin_kind"
			}
			result, err := f.store.DB().Exec("UPDATE events SET payload_json="+set+" WHERE project_id=? AND resource_id=? AND event_type=?", arg, f.a, id, event)
			if err != nil {
				t.Fatal(err)
			}
			if count, err := result.RowsAffected(); err != nil || count != 1 {
				t.Fatalf("handling event fixture count=%d err=%v", count, err)
			}
			if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), inbox.WorkerCreationSchemaVersion); err == nil {
				t.Fatal("snapshot admitted an inconsistent retained handling origin")
			}
		})
	}
}

// Establish the watermark from the first selected snapshot while paging the
// older inbox suffix; the later notice is delivered only by event replay.
func TestControllerOriginFirstSnapshotCursorSurvivesNewestContinuation(t *testing.T) {
	f := setup(t)
	firstMessage := f.send(f.a, f.clientA, f.sender, f.recipient, "older", "", "")
	secondMessage := f.send(f.a, f.clientA, f.sender, f.recipient, "latest", "", "")
	path := f.path(f.a, "inbox/"+f.recipient+"/snapshot") + "?newest=true&limit=1"
	type selectedSnapshot struct {
		Inbox struct {
			Items   []struct{ ID string }
			Cursor  string
			HasMore bool `json:"has_more"`
		}
		EventCursor string `json:"event_cursor"`
	}
	var first, continuation selectedSnapshot
	decode(t, controllerRead(t, f, path, true), 200, &first)
	if len(first.Inbox.Items) != 1 || first.Inbox.Items[0].ID != secondMessage.ID || !first.Inbox.HasMore || first.EventCursor == "" {
		t.Fatalf("first selected snapshot: %+v", first)
	}
	notice := controllerNotice(t, f, "paging-notice", f.recipient, "Fixture notice while paging")
	decode(t, controllerRead(t, f, path+"&cursor="+url.QueryEscape(first.Inbox.Cursor), true), 200, &continuation)
	if len(continuation.Inbox.Items) != 1 || continuation.Inbox.Items[0].ID != firstMessage.ID || continuation.EventCursor == "" || continuation.EventCursor == first.EventCursor {
		t.Fatalf("continuation selected wrong suffix or watermark: %+v", continuation)
	}
	// Exercise the actual sender-less handling event as well as the sent
	// event with an explicitly empty worker sender.
	for _, action := range []string{"seen", "ack"} {
		decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+notice+"/"+action), f.clientA, f.recipient, "paging-notice-"+action, map[string]any{}), http.StatusOK, nil)
	}
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 4); err != nil {
		t.Fatal("valid retained Controller events:", err)
	}
	var replay core.EventPage
	decode(t, controllerRead(t, f, f.path(f.a, "message-events")+"?cursor="+url.QueryEscape(first.EventCursor), true), 200, &replay)
	wantKinds := []string{"message.sent", "message.seen", "message.acknowledged"}
	if len(replay.Items) != len(wantKinds) {
		t.Fatalf("first selected cursor missed Controller events: %+v", replay)
	}
	var conversation string
	if err := f.store.DB().QueryRowContext(t.Context(), "SELECT conversation_id FROM inbox_messages WHERE project_id=? AND id=?", f.a, notice).Scan(&conversation); err != nil || conversation == "" {
		t.Fatalf("missing conversation for retained Controller notice: %q, %v", conversation, err)
	}
	for i, item := range replay.Items {
		var payload struct {
			Origin       string          `json:"origin_kind"`
			Recipient    string          `json:"recipient_worker_id"`
			Conversation string          `json:"conversation_id"`
			Sender       json.RawMessage `json:"sender_worker_id"`
		}
		if err := json.Unmarshal(item.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		validSender := (i == 0 && string(payload.Sender) == `""`) || (i != 0 && payload.Sender == nil)
		if item.Type != wantKinds[i] || item.ResourceID != notice || payload.Origin != "controller" ||
			payload.Recipient != f.recipient || conversation == "" || payload.Conversation != conversation || !validSender {
			t.Fatalf("invalid Controller event projection: %+v, fields: %+v", item, payload)
		}
	}
}

func TestInboxSnapshotRequiresConversationOnReplayableWorkerEvents(t *testing.T) {
	for _, kind := range []string{"sent", "seen", "acknowledged"} {
		t.Run(kind, func(t *testing.T) {
			f := setupWithInboxSchema(t, installInboxSevenForTest)
			first := f.seedPredecessorSend("fixture first")
			second := f.seedPredecessorSend("fixture second")
			f.seedPredecessorHandling(first, false)
			f.seedPredecessorHandling(first, true)
			ctx, db := t.Context(), f.store.DB()
			// Historical recipient-less audit compatibility applies to
			// pre-cutover sends, not to newly authored native deliveries.
			if err := inbox.EnsureSchema(ctx, f.store); err != nil {
				t.Fatal(err)
			}
			var version int
			if err := db.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='schema:inbox'").Scan(&version); err != nil {
				t.Fatal(err)
			}
			if err := inbox.ValidateSnapshot(ctx, db, version); err != nil {
				t.Fatal("valid worker events:", err)
			}
			query := "UPDATE events SET payload_json=json_set(payload_json,'$.conversation_id',?) WHERE project_id=? AND resource_id=? AND event_type=?"
			result, err := db.ExecContext(ctx, query, second.ConversationID, f.a, first.ID, "message."+kind)
			if err != nil {
				t.Fatal(err)
			}
			if rows, err := result.RowsAffected(); err != nil || rows != 1 {
				t.Fatalf("event fixture: rows=%d, err=%v", rows, err)
			}
			if err := inbox.ValidateSnapshot(ctx, db, version); err == nil {
				t.Fatal("snapshot accepted wrong replay conversation")
			}
			if _, err := db.ExecContext(ctx, "UPDATE events SET payload_json=json_remove(payload_json,'$.recipient_worker_id','$.conversation_id') WHERE project_id=? AND resource_id=? AND event_type=?", f.a, first.ID, "message."+kind); err != nil {
				t.Fatal(err)
			}
			if err := inbox.ValidateSnapshot(ctx, db, version); err != nil {
				t.Fatal("non-replayable legacy event was rejected:", err)
			}
		})
	}
}

func TestInboxSnapshotRequiresReplayableEventMessageAndWorkerSender(t *testing.T) {
	for _, tc := range []struct{ name, kind, change string }{
		{"orphan sent", "sent", "resource_id='missing'"},
		{"orphan seen", "seen", "resource_id='missing'"},
		{"orphan acknowledgment", "acknowledged", "resource_id='missing'"},
		{"absent worker sender", "sent", "payload_json=json_remove(payload_json,'$.sender_worker_id')"},
		{"wrong worker sender", "sent", "payload_json=json_set(payload_json,'$.sender_worker_id','unexpected')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			message := f.send(f.a, f.clientA, f.sender, f.recipient, "fixture", "", "")
			f.transition(f.a, f.clientA, f.recipient, message.ID, "seen", "")
			f.transition(f.a, f.clientA, f.recipient, message.ID, "ack", "")
			ctx, db := t.Context(), f.store.DB()
			if err := inbox.ValidateSnapshot(ctx, db, 5); err != nil {
				t.Fatal("valid history:", err)
			}
			if result, err := db.ExecContext(ctx, "UPDATE events SET "+tc.change+" WHERE project_id=? AND resource_id=? AND event_type=?", f.a, message.ID, "message."+tc.kind); err != nil {
				t.Fatal(err)
			} else if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("event fixture: rows=%d, err=%v", n, err)
			}
			if err := inbox.ValidateSnapshot(ctx, db, 5); err == nil {
				t.Fatal("damaged replayable history passed snapshot validation")
			}
			if _, err := db.ExecContext(ctx, "UPDATE events SET payload_json=json_remove(payload_json,'$.recipient_worker_id') WHERE project_id=? AND event_type=?", f.a, "message."+tc.kind); err != nil {
				t.Fatal(err)
			}
			if err := inbox.ValidateSnapshot(ctx, db, 5); err != nil {
				t.Fatal("non-replayable legacy history was rejected:", err)
			}
		})
	}
}

func TestInboxVersionOneValidatesWorkerEventProjection(t *testing.T) {
	ctx := t.Context()
	store, err := core.Open(ctx, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.EnsureSchema(ctx, "inbox", inbox.SchemaSQL(1)); err != nil {
		t.Fatal(err)
	}
	db := store.DB()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO projects(id,name,github_repository_id,repository) VALUES('p','Project',1,'owner/repo');
INSERT INTO workers(project_id,id,name) VALUES('p','sender','Sender'),('p','recipient','Recipient');
INSERT INTO inbox_conversations(project_id,id,root_message_id) VALUES('p','c','m');
INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,body,created_at) VALUES('p','m','c','sender','recipient','message','2026-11-02T00:00:00Z');
INSERT INTO inbox_recipient_state(project_id,message_id,worker_id,seen,acknowledged,revision) VALUES('p','m','recipient',1,1,3)`); err != nil {
		t.Fatal(err)
	}
	kinds := []string{"message.sent", "message.seen", "message.acknowledged"}
	sent := `{"conversation_id":"c","recipient_worker_id":"recipient","sender_worker_id":"sender"}`
	handled := `{"conversation_id":"c","recipient_worker_id":"recipient"}`
	for i, kind := range kinds {
		actor := "recipient"
		fields := map[string]string{"conversation_id": "c", "recipient_worker_id": "recipient"}
		if i == 0 {
			actor = "sender"
			fields["sender_worker_id"] = "sender"
		}
		if err := core.AppendEvent(ctx, tx, core.Scope{ProjectID: "p", PrincipalID: actor}, kind, "m", int64(i+1), fields); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	validate := func() error { return inbox.ValidateSnapshot(ctx, db, 1) }
	if err := validate(); err != nil {
		t.Fatal("valid v1 projection:", err)
	}
	for i, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			original := handled
			if i == 0 {
				original = sent
			}
			set := func(payload string) {
				t.Helper()
				r, err := db.ExecContext(ctx, "UPDATE events SET payload_json=? WHERE project_id='p' AND resource_id='m' AND event_type=?", payload, kind)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := r.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("legacy event fixture: rows=%d err=%v", n, err)
				}
			}
			defer set(original)
			for _, payload := range []string{
				strings.Replace(original, `"conversation_id":"c",`, "", 1),
				strings.Replace(original, `"conversation_id":"c"`, `"conversation_id":"different"`, 1),
				strings.Replace(original, `"recipient_worker_id":"recipient"`, `"recipient_worker_id":"sender"`, 1),
				strings.TrimSuffix(original, "}") + `,"origin_kind":"controller"}`,
				strings.TrimSuffix(original, "}") + `,"origin_kind":null}`,
			} {
				set(payload)
				if err := validate(); err == nil {
					t.Error("v1 accepted inconsistent replayable worker metadata")
				}
			}
			set(original)
			setRevision := func(revision any) {
				t.Helper()
				r, err := db.ExecContext(ctx, "UPDATE events SET revision=? WHERE project_id='p' AND resource_id='m' AND event_type=?", revision, kind)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := r.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("legacy event revision fixture: rows=%d err=%v", n, err)
				}
			}
			defer setRevision(int64(i + 1))
			for _, r := range []any{int64(0), int64(-1), 2.5, "invalid"} {
				setRevision(r)
				if err := validate(); err == nil {
					t.Errorf("v1 accepted replayable worker event revision %v (%T)", r, r)
				}
			}
			// Old events without a recipient are outside the replay feed,
			// including records without a positive integer revision.
			set("{}")
			setRevision(2.5)
			if err := validate(); err != nil {
				t.Fatal("recipient-less v1 legacy event rejected:", err)
			}
		})
	}
}

func TestInboxSnapshotRequiresRetainedHandlingReceipts(t *testing.T) {
	for _, origin := range []string{"controller", "worker"} {
		for _, action := range []string{"seen", "ack"} {
			t.Run(origin+"/"+action, func(t *testing.T) {
				f := setup(t)
				var id string
				if origin == "controller" {
					id = controllerNotice(t, f, "handling-receipt", f.recipient, "Fixture controller notice")
				} else {
					id = f.send(f.a, f.clientA, f.sender, f.recipient, "Fixture worker message", "", "handling-receipt").ID
				}
				w := f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/"+action), f.clientA, f.recipient, "fixture-handle-receipt", map[string]any{})
				decode(t, w, http.StatusOK, nil)
				db := f.store.DB()
				if err := inbox.ValidateSnapshot(t.Context(), db, 4); err != nil {
					t.Fatal("valid snapshot:", err)
				}
				// Simulate a stored receipt that regressed one transition. The
				// receipt trigger updates the outbox cache, so only history
				// still distinguishes the regressed snapshot.
				seen := 0
				revision := 1
				if action == "ack" {
					seen = 1
					// Keep the native revision while clearing the ACK. The
					// separate predicate test isolates it from the seen history.
					revision = 2
				}
				result, err := db.ExecContext(t.Context(), `UPDATE inbox_recipient_state SET seen=?, acknowledged=0, revision=? WHERE project_id=? AND message_id=? AND worker_id=?`, seen, revision, f.a, id, f.recipient)
				if err != nil {
					t.Fatal(err)
				}
				if count, err := result.RowsAffected(); err != nil || count != 1 {
					t.Fatalf("handling receipt fixture count=%d err=%v", count, err)
				}
				if err := inbox.ValidateSnapshot(t.Context(), db, 4); err == nil {
					t.Fatal("snapshot admitted a receipt behind retained handling")
				}
			})
		}
	}
}

func TestInboxSnapshotRequiresSenderlessControllerHandling(t *testing.T) {
	for _, action := range []string{"seen", "ack"} {
		t.Run(action, func(t *testing.T) {
			f := setup(t)
			var initial struct {
				EventCursor string `json:"event_cursor"`
			}
			decode(t, controllerRead(t, f, f.path(f.a, "inbox/"+f.recipient+"/snapshot"), true), http.StatusOK, &initial)
			id := controllerNotice(t, f, "senderless-handling", f.recipient, "Fixture controller notice")
			decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/"+action), f.clientA, f.recipient, "fixture-senderless", map[string]any{}), http.StatusOK, nil)
			db := f.store.DB()
			if err := inbox.ValidateSnapshot(t.Context(), db, 4); err != nil {
				t.Fatal("senderless handling rejected:", err)
			}
			event := "message.seen"
			if action == "ack" {
				event = "message.acknowledged"
			}
			// A sent notice intentionally has an explicit empty sender;
			// handling events have no sender (omitted or JSON null).
			for _, invalid := range []string{`""`, `"unexpected"`, `123`} {
				res, err := db.ExecContext(t.Context(), `UPDATE events SET payload_json=json_set(payload_json,'$.sender_worker_id',json(?)) WHERE project_id=? AND resource_id=? AND event_type=?`, invalid, f.a, id, event)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("handling sender fixture: rows=%d err=%v", n, err)
				}
				if err := inbox.ValidateSnapshot(t.Context(), db, 4); err == nil {
					t.Errorf("snapshot accepted present Controller handling sender %s", invalid)
				}
				if _, err := db.ExecContext(t.Context(), `UPDATE events SET payload_json=json_set(payload_json,'$.sender_worker_id',json('null')) WHERE project_id=? AND resource_id=? AND event_type=?`, f.a, id, event); err != nil {
					t.Fatal(err)
				}
				if err := inbox.ValidateSnapshot(t.Context(), db, 4); err != nil {
					t.Fatal("null Controller handling sender rejected:", err)
				}
				var replay core.EventPage
				decode(t, controllerRead(t, f, f.path(f.a, "message-events")+"?cursor="+url.QueryEscape(initial.EventCursor), true), http.StatusOK, &replay)
				if len(replay.Items) != 2 || replay.Items[1].Type != event {
					t.Fatalf("null handling sender prevented replay: %+v", replay)
				}
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(replay.Items[1].Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if _, exists := payload["sender_worker_id"]; exists {
					t.Fatal("handling replay exposed a sender")
				}

			}
		})
	}
}

func TestControllerHandlingRequiresReachableReceiptAndEventRevisions(t *testing.T) {
	f := setup(t)
	id := controllerNotice(t, f, "valid-handling-revision", f.recipient, "Fixture")
	path := f.path(f.a, "messages/"+id)
	decode(t, f.request(http.MethodPost, path+"/ack", f.clientA, f.recipient, "valid-direct-ack", map[string]any{}), http.StatusOK, nil)
	db := f.store.DB()
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("valid direct acknowledgement:", err)
	}
	if _, err := db.Exec(`UPDATE inbox_recipient_state SET revision=1 WHERE project_id=? AND message_id=?`, f.a, id); err != nil {
		t.Fatal(err)
	}
	errorCode(t, controllerRead(t, f, path+"/delivery", true), http.StatusInternalServerError, "storage_unavailable")
	errorCode(t, f.request(http.MethodPost, path+"/ack", f.clientA, f.recipient, "fresh-ack-of-damaged-state", map[string]any{}), http.StatusInternalServerError, "storage_unavailable")
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted a handled initial receipt")
	}
	if _, err := db.Exec(`UPDATE inbox_recipient_state SET revision=2 WHERE project_id=? AND message_id=?`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE events SET revision=1 WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted an acknowledgement at the initial revision")
	}
	if _, err := db.Exec(`UPDATE events SET revision=2 WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("restored canonical acknowledgement:", err)
	}
	if _, err := db.Exec(`INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at)
		SELECT project_id,event_type,resource_id,revision,actor_id,payload_json,created_at FROM events
		WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted duplicate replayable acknowledgement history")
	}
}

func TestInboxSnapshotRequiresPositiveNativeReceiptRevision(t *testing.T) {
	for _, origin := range []string{"worker", "controller"} {
		t.Run(origin, func(t *testing.T) {
			f := setup(t)
			ctx, db := t.Context(), f.store.DB()
			var version int
			if err := db.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='schema:inbox'").Scan(&version); err != nil {
				t.Fatal(err)
			}
			var id string
			if origin == "controller" {
				id = controllerNotice(t, f, "receipt-revision", f.recipient, "Fixture receipt")
			} else {
				id = f.send(f.a, f.clientA, f.sender, f.recipient, "Fixture receipt", "", "").ID
			}
			check := func(want bool) {
				t.Helper()
				if err := inbox.ValidateSnapshot(ctx, db, version); (err == nil) != want {
					t.Fatalf("snapshot valid=%t, want %t: %v", err == nil, want, err)
				}
			}
			set := func(revision any) {
				t.Helper()
				r, err := db.ExecContext(ctx, "UPDATE inbox_recipient_state SET revision=? WHERE project_id=? AND message_id=? AND worker_id=?", revision, f.a, id, f.recipient)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := r.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("receipt mutation: rows=%d err=%v", n, err)
				}
			}
			check(true)
			if _, err := db.ExecContext(ctx, `UPDATE events SET revision=2 WHERE project_id=? AND resource_id=? AND event_type='message.sent'`, f.a, id); err != nil {
				t.Fatal(err)
			}
			check(false)
			if _, err := db.ExecContext(ctx, `UPDATE events SET revision=1 WHERE project_id=? AND resource_id=? AND event_type='message.sent'`, f.a, id); err != nil {
				t.Fatal(err)
			}
			check(true)
			decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/seen"), f.clientA, f.recipient, "receipt-revision-seen", map[string]any{}), http.StatusOK, nil)
			check(true)
			set(1)
			check(false)
			set(2)
			check(true)
		})
	}
}

func TestSnapshotReplayableEventActorAndTimestamp(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	m := f.send(f.a, f.clientA, f.sender, f.recipient, "message", "", "")
	db := f.store.DB()
	var actor, stamp, payload string
	if err := db.QueryRowContext(ctx, `SELECT actor_id,created_at,payload_json FROM events WHERE project_id=? AND resource_id=? AND event_type='message.sent'`, f.a, m.ID).Scan(&actor, &stamp, &payload); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		actor, stamp, payload string
		valid                 bool
	}{
		{actor, stamp, payload, true}, {actor, "2026-12-04", payload, false},
		{actor, "2024-02-03T04:05:06,123Z", payload, false},
		{actor, "2024-02-03T04:05:06,123Z", `{"recipient_worker_id":null}`, true},
		{"", stamp, payload, false}, {"two words", stamp, payload, false},
		{"path/part", stamp, payload, false}, {"", "2026-12-04", `{}`, true},
	} {
		if _, err := db.ExecContext(ctx, `UPDATE events SET actor_id=?,created_at=?,payload_json=? WHERE project_id=? AND resource_id=? AND event_type='message.sent'`, c.actor, c.stamp, c.payload, f.a, m.ID); err != nil {
			t.Fatal(err)
		}
		if err := inbox.ValidateSnapshot(ctx, db, 6); (err == nil) != c.valid {
			t.Fatalf("actor=%q time=%q expected valid=%t: %v", c.actor, c.stamp, c.valid, err)
		}
	}
}

func TestSnapshotNativeHandlingRequiresSenderlessReplay(t *testing.T) {
	f := setup(t)
	ctx, db := t.Context(), f.store.DB()
	m := f.send(f.a, f.clientA, f.sender, f.recipient, "Fixture handling", "", "")
	for _, action := range []struct{ route, event string }{{"seen", "message.seen"}, {"ack", "message.acknowledged"}} {
		decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+m.ID+"/"+action.route), f.clientA, f.recipient, "native-handle-"+action.route, map[string]any{}), http.StatusOK, nil)
		if err := inbox.ValidateSnapshot(ctx, db, 6); err != nil {
			t.Fatal("native handling rejected", err)
		}
		for _, sender := range []struct {
			value string
			valid bool
		}{{`{"id":"sender"}`, false}, {`"agent"`, false}, {`null`, true}} {
			result, err := db.ExecContext(ctx, `UPDATE events SET payload_json=json_set(payload_json,'$.sender_worker_id',json(?)) WHERE project_id=? AND resource_id=? AND event_type=?`, sender.value, f.a, m.ID, action.event)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("handling fixture: rows=%d err=%v", n, err)
			}
			if err := inbox.ValidateSnapshot(ctx, db, 6); (err == nil) != sender.valid {
				t.Errorf("%s sender %s: snapshot valid=%t, want %t (%v)", action.event, sender.value, err == nil, sender.valid, err)
			}
		}
	}
}

func TestSnapshotReplayableRecipientIsText(t *testing.T) {
	for _, origin := range []string{"worker", "controller"} {
		t.Run(origin, func(t *testing.T) {
			f := setup(t)
			ctx, db := t.Context(), f.store.DB()
			// Legacy canonical worker identifiers are not required to have a prefix.
			if _, err := db.ExecContext(ctx, `INSERT INTO workers(project_id,id,name) VALUES(?, '1','Legacy numeric worker')`, f.a); err != nil {
				t.Fatal(err)
			}
			var id string
			if origin == "worker" {
				id = f.send(f.a, f.clientA, f.sender, "1", "Fixture numeric recipient", "", "").ID
			} else {
				id = controllerNotice(t, f, "numeric-recipient", "1", "Fixture numeric recipient")
			}
			if err := inbox.ValidateSnapshot(ctx, db, 6); err != nil {
				t.Fatal("text recipient rejected", err)
			}
			for _, event := range []string{"message.sent", "message.seen"} {
				if event == "message.seen" {
					decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/seen"), f.clientA, "1", "numeric-seen", map[string]any{}), http.StatusOK, nil)
				}
				result, err := db.ExecContext(ctx, `UPDATE events SET payload_json=json_set(payload_json,'$.recipient_worker_id',1) WHERE project_id=? AND resource_id=? AND event_type=?`, f.a, id, event)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("recipient fixture: rows=%d err=%v", n, err)
				}
				if err := inbox.ValidateSnapshot(ctx, db, 6); err == nil {
					t.Errorf("%s accepted numeric recipient", event)
				}
				if _, err := db.ExecContext(ctx, `UPDATE events SET payload_json=json_set(payload_json,'$.recipient_worker_id','1') WHERE project_id=? AND resource_id=? AND event_type=?`, f.a, id, event); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestSnapshotReplayableSentIDsUseJSONText(t *testing.T) {
	f := setup(t)
	ctx, db := t.Context(), f.store.DB()
	if _, err := db.ExecContext(ctx, `INSERT INTO workers(project_id,id,name) VALUES(?, '1','Legacy numeric sender')`, f.a); err != nil {
		t.Fatal(err)
	}
	m := f.send(f.a, f.clientA, "1", f.recipient, "Numeric-looking sender", "", "")
	// Keep the decoded identity unchanged when switching between a JSON
	// string and number. Otherwise an ID mismatch can mask a type failure.
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE inbox_conversations SET id='1' WHERE project_id=? AND id=?", f.a, m.ConversationID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE inbox_messages SET conversation_id='1' WHERE project_id=? AND id=?", f.a, m.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE events SET payload_json=json_set(payload_json,'$.conversation_id','1')
			WHERE project_id=? AND resource_id=? AND event_type='message.sent'`, f.a, m.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := inbox.ValidateSnapshot(ctx, db, 6); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ change, restore string }{
		{`json_set(payload_json,'$.sender_worker_id',1)`, `json_set(payload_json,'$.sender_worker_id','1')`},
		{`json_set(payload_json,'$.conversation_id',1)`, `json_set(payload_json,'$.conversation_id',(SELECT conversation_id FROM inbox_messages WHERE id=events.resource_id))`},
	} {
		set := func(expression string) {
			t.Helper()
			result, err := db.ExecContext(ctx, `UPDATE events SET payload_json=`+expression+` WHERE project_id=? AND resource_id=? AND event_type='message.sent'`, f.a, m.ID)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatal(n, err)
			}
		}
		set(tc.change)
		if err := inbox.ValidateSnapshot(ctx, db, 6); err == nil {
			t.Error("numeric replay ID accepted", tc.change)
		}
		set(tc.restore)
		if err := inbox.ValidateSnapshot(ctx, db, 6); err != nil {
			t.Fatal("valid restored JSON text rejected", err)
		}
	}
}

func TestInboxSnapshotAllowsLegacyAuditButRejectsDuplicateReplay(t *testing.T) {
	f := setup(t)
	item := f.send(f.a, f.clientA, f.sender, f.recipient, "one delivery", "", "")
	db := f.store.DB()
	const copySent = `INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at)
		SELECT project_id,event_type,resource_id,revision,actor_id,
		CASE WHEN ? THEN json_remove(payload_json,'$.recipient_worker_id') ELSE payload_json END,created_at
		FROM events WHERE project_id=? AND resource_id=? AND event_type='message.sent' ORDER BY sequence LIMIT 1`
	if _, err := db.Exec(copySent, true, f.a, item.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("legacy audit must not count as another delivery", err)
	}
	if _, err := db.Exec(copySent, false, f.a, item.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("duplicate replayable send was accepted")
	}
}

func TestInboxSnapshotRequiresCanonicalResyncMarker(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	scope := core.Scope{ProjectID: f.a, PrincipalID: "fixture-principal"}
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return core.AppendInboxResync(ctx, tx, scope, f.recipient, 1)
	}); err != nil {
		t.Fatal(err)
	}
	db := f.store.DB()
	if err := inbox.ValidateSnapshot(ctx, db, 7); err != nil {
		t.Fatal("ordinary producer marker did not validate:", err)
	}
	if err := jobs.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	decode(t, f.request(http.MethodPost, f.path(f.a, "workers/"+f.recipient+"/retire"), f.admin, "", "retire-after-resync", map[string]any{}), http.StatusOK, nil)
	if err := inbox.ValidateSnapshot(ctx, db, 7); err != nil {
		t.Fatal("retirement must preserve the marker's project worker identity:", err)
	}
	for _, tc := range []struct{ name, payload string }{
		{"missing recipient", "{}"},
		{"non-text recipient", `{"recipient_worker_id":1}`},
		{"mismatched recipient", `{"recipient_worker_id":"` + f.sender + `"}`},
		{"truncated record", "{"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.ExecContext(ctx, `UPDATE events SET payload_json=? WHERE project_id=? AND event_type='inbox.resync'`, tc.payload, f.a); err != nil {
				t.Fatal(err)
			}
			if err := inbox.ValidateSnapshot(ctx, db, 7); err == nil {
				t.Fatal("invalid retained resync marker passed backup validation")
			}
		})
	}
}

func seedCurrentEventlessConversation(t *testing.T, f *fixture, id string) {
	t.Helper()
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(ctx, tx, f.a, id, "valid-conversation", "", preparedMessage(f))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("valid imported worker message need not have a send event:", err)
	}
}

func TestInboxSnapshotAcceptsCurrentEventlessPreparedConversation(t *testing.T) {
	seedCurrentEventlessConversation(t, setup(t), "msg_00000000000000000000000000000000")
}

func TestInboxSnapshotRejectsUnreadableConversationWithoutEvent(t *testing.T) {
	f := setup(t)
	const id = "msg_00000000000000000000000000000000"
	seedCurrentEventlessConversation(t, f, id)
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_conversations SET id='' WHERE project_id=? AND id='valid-conversation'`, f.a); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE inbox_messages SET conversation_id='' WHERE project_id=? AND id=?`, f.a, id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), inbox.WorkerCreationSchemaVersion); err == nil {
		t.Fatal("snapshot accepted an unreadable conversation ID without any delivery event")
	}
}

func TestControllerConversationRefusesAnUnexpectedReply(t *testing.T) {
	f := setup(t)
	id := controllerNotice(t, f, "standalone-fixture", f.recipient, "Standalone notice")
	var conversation string
	if err := f.store.DB().QueryRow(`SELECT conversation_id FROM inbox_messages WHERE project_id=? AND id=?`, f.a, id).Scan(&conversation); err != nil {
		t.Fatal(err)
	}
	path := f.path(f.a, "conversations/"+conversation) + "?limit=1"
	bodyPath := f.path(f.a, "messages/"+id)
	listPath := f.path(f.a, "inbox/"+f.recipient) + "?limit=1"
	decode(t, controllerRead(t, f, listPath, true), http.StatusOK, nil)
	decode(t, controllerRead(t, f, path, true), http.StatusOK, nil)
	decode(t, controllerRead(t, f, bodyPath, true), http.StatusOK, nil)
	_, err := f.store.DB().Exec(`INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at)
		VALUES(?,?,?,?,?,?,'fixture reply','2026-01-01T00:00:00Z')`, f.a, core.NewID("msg"), conversation, f.sender, f.recipient, id)
	if err != nil {
		t.Fatal(err)
	}
	decode(t, controllerRead(t, f, path, true), http.StatusInternalServerError, nil)
	decode(t, controllerRead(t, f, bodyPath, true), http.StatusInternalServerError, nil)
	rejected := controllerRead(t, f, listPath, true)
	if rejected.Code != http.StatusInternalServerError || !strings.Contains(rejected.Body.String(), `"code":"storage_unavailable"`) {
		t.Fatal("invalid Controller root remained listable", rejected.Code)
	}
}

func TestInboxSnapshotBoundsReceiptRevisionsAndAssignmentPayloads(t *testing.T) {
	f := setup(t)
	msg := f.send(f.a, f.clientA, f.sender, f.recipient, "Valid retained worker message", "", "")
	db := f.store.DB()
	for _, action := range []string{"seen", "ack"} {
		decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+msg.ID+"/"+action), f.clientA, f.recipient, "bounded-receipt-"+action, map[string]any{}), http.StatusOK, nil)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE inbox_recipient_state SET revision=4 WHERE project_id=? AND message_id=?`, f.a, msg.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted impossible receipt revision")
	}
	if _, err := db.Exec(`UPDATE inbox_recipient_state SET revision=3 WHERE project_id=? AND message_id=?`, f.a, msg.ID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"recipient_worker_id": f.recipient})
	if err != nil {
		t.Fatal(err)
	}
	const event = "job.assigned"
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	jobs.Register(f.mux, f.store)
	var job struct{ ID string }
	decode(t, f.request(http.MethodPost, f.path(f.a, "jobs"), f.admin, "", "assignment-history-fixture", map[string]any{"title": "Fixture", "worker_id": f.recipient}), http.StatusCreated, &job)
	transferWorker := f.create(f.path(f.a, "workers"), map[string]any{"name": "Transfer operator"}, "")
	decode(t, f.request(http.MethodPatch, f.path(f.a, "jobs/"+job.ID), f.clientA, transferWorker, "assignment-history-transfer", map[string]any{"expected_revision": 1, "worker_id": f.sender}), http.StatusOK, nil)
	var senderPair int
	if err := db.QueryRow(`SELECT count(*) FROM events WHERE project_id=? AND resource_id=? AND revision=2
		AND event_type IN ('job.assigned','job.unassigned') AND json_extract(payload_json,'$.sender_worker_id')=?`,
		f.a, job.ID, transferWorker).Scan(&senderPair); err != nil || senderPair != 2 {
		t.Fatalf("expected both transfer notices to identify the same sender: %d, %v", senderPair, err)
	}
	// This test exercises the preserved legacy history and ordering checks.
	// An installed writer fence would correctly prevent its legacy duplicate
	// insert before snapshot inspection could see it.
	if _, err := db.Exec(`DROP TRIGGER job_assignment_provenance_event;
 DROP TABLE job_assignment_provenance; DROP TABLE job_assignment_cutover;
 DELETE FROM metadata WHERE key='schema:job_assignment_provenance'`); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("valid first assignment still applies after the transfer:", err)
	}
	var seq int64
	if err := db.QueryRow(`SELECT sequence FROM events WHERE project_id=? AND event_type=? AND resource_id=? AND revision=1`, f.a, event, job.ID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE events SET payload_json=json_set(payload_json,'$.recipient_worker_id',1) WHERE sequence=?`, seq); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted a non-text assignment recipient")
	}
	// The current assignment index parses the stored JSON on write. Cover
	// supported indexed history here and keep the snapshot checks below on
	// payloads the current schema can actually store.
	if err := core.ValidateEventAssignmentIndex(t.Context(), db, true); err != nil {
		t.Fatal("current assignment index did not validate:", err)
	}
	for _, fixture := range []struct {
		name, payload string
		revision      any
	}{
		{"fractional revision", string(payload), 1.5},
		{"missing exact recipient key", `{"Recipient_Worker_ID":` + string(mustAssignmentRecipient(t, f.recipient)) + `}`, 1},
		{"unexpected origin marker", `{"recipient_worker_id":` + string(mustAssignmentRecipient(t, f.recipient)) + `,"origin_kind":null}`, 1},
		{"nonnative sender", `{"recipient_worker_id":` + string(mustAssignmentRecipient(t, f.recipient)) + `,"sender_worker_id":1}`, 1},
		{"foreign sender", `{"recipient_worker_id":` + string(mustAssignmentRecipient(t, f.recipient)) + `,"sender_worker_id":` + string(mustAssignmentRecipient(t, f.bSender)) + `}`, 1},
		{"recipient from a later job revision", `{"recipient_worker_id":` + string(mustAssignmentRecipient(t, f.sender)) + `}`, 1},
	} {
		if _, err := db.Exec(`UPDATE events SET revision=?,payload_json=? WHERE sequence=?`, fixture.revision, fixture.payload, seq); err != nil {
			t.Fatal(err)
		}
		if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
			t.Fatal("snapshot accepted", fixture.name)
		}
	}
	if _, err := db.Exec(`UPDATE events SET revision=1,payload_json=? WHERE sequence=?`, string(payload), seq); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("canonical assignment did not validate:", err)
	}
	var late int64
	if err := db.QueryRow(`SELECT max(sequence)+1 FROM events`).Scan(&late); err != nil {
		t.Fatal(err)
	}
	reordered, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reordered.Rollback()
	if _, err := reordered.Exec(`UPDATE events SET sequence=? WHERE sequence=?`, late, seq); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), reordered, 7); err == nil {
		t.Fatal("snapshot accepted an assignment moved after its later unassignment")
	}
	if err := reordered.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("ordered real assignment history did not validate:", err)
	}
	if _, err := db.Exec(`INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at)
		SELECT project_id,event_type,resource_id,revision,actor_id,payload_json,created_at
		FROM events WHERE project_id=? AND event_type=? AND resource_id=? AND revision=2`, f.a, event, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted duplicate assignment attention")
	}
}

func TestInboxSnapshotPreservesNativeTransferAttention(t *testing.T) {
	f := setup(t)
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	jobs.Register(f.mux, f.store)
	var job struct{ ID string }
	decode(t, f.request(http.MethodPost, f.path(f.a, "jobs"), f.admin, "", "native-transfer-create", map[string]any{"title": "Fixture", "worker_id": f.recipient}), http.StatusCreated, &job)
	operator := f.create(f.path(f.a, "workers"), map[string]any{"name": "Transfer operator"}, "")
	path := f.path(f.a, "jobs/"+job.ID)
	decode(t, f.request(http.MethodPatch, path, f.clientA, operator, "native-transfer-both", map[string]any{"expected_revision": 1, "worker_id": f.sender}), http.StatusOK, nil)
	decode(t, f.request(http.MethodPatch, path, f.clientA, f.sender, "native-transfer-self", map[string]any{"expected_revision": 2, "worker_id": f.recipient}), http.StatusOK, nil)
	db := f.store.DB()
	var pair, selfTotal, selfAssigned int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FILTER (WHERE revision=2),
  count(*) FILTER (WHERE revision=3),count(*) FILTER (WHERE revision=3 AND event_type='job.assigned')
  FROM events WHERE project_id=? AND resource_id=? AND event_type IN ('job.assigned','job.unassigned')`,
		f.a, job.ID).Scan(&pair, &selfTotal, &selfAssigned); err != nil || pair != 2 || selfTotal != 1 || selfAssigned != 1 {
		t.Fatalf("expected two third-party notices and only job.assigned for self-transfer: pair=%d self=%d selfAssigned=%d (%v)",
			pair, selfTotal, selfAssigned, err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("snapshot lost a supported native assignment history:", err)
	}
}

func TestInboxSnapshotRejectsIncompatibleControllerHandlingHistory(t *testing.T) {
	f := setup(t)
	id := controllerNotice(t, f, "native-handling-pair", f.recipient, "Fixture")
	for _, action := range []string{"seen", "ack"} {
		decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/"+action), f.clientA, f.recipient, "native-handling-pair-"+action, map[string]any{}), http.StatusOK, nil)
	}
	db := f.store.DB()
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("valid seen/ack pair:", err)
	}
	if _, err := db.Exec(`UPDATE events SET revision=2 WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`, f.a, id); err != nil {
		t.Fatal(err)
	}
	// Keep the receipt aligned with the ACK revision so that only the
	// cross-event revision check can reject the pair.
	if _, err := db.Exec(`UPDATE inbox_recipient_state SET revision=2 WHERE project_id=? AND message_id=?`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted two distinct handling events at one revision")
	}
}

func TestControllerSnapshotRetainsNativeHandlingOrderAndPresence(t *testing.T) {
	f := setup(t)
	id := controllerNotice(t, f, "controller-handling-history", f.recipient, "Fixture")
	for _, action := range []string{"seen", "ack"} {
		decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/"+action), f.clientA, f.recipient, "retained-handling-"+action, map[string]any{}), http.StatusOK, nil)
	}
	db := f.store.DB()
	check := func(want bool) {
		t.Helper()
		if err := inbox.ValidateSnapshot(t.Context(), db, 7); (err == nil) != want {
			t.Fatalf("snapshot valid=%t want %t: %v", err == nil, want, err)
		}
	}
	check(true)
	var seen, ack int64
	if err := db.QueryRow(`SELECT MAX(CASE WHEN event_type='message.seen' THEN sequence END),MAX(CASE WHEN event_type='message.acknowledged' THEN sequence END)
		FROM events WHERE project_id=? AND resource_id=?`, f.a, id).Scan(&seen, &ack); err != nil || ack <= seen {
		t.Fatalf("native event order %d/%d: %v", seen, ack, err)
	}
	update := func(kind string, seq int64) {
		t.Helper()
		if _, err := db.Exec(`UPDATE events SET sequence=? WHERE project_id=? AND resource_id=? AND event_type=?`, seq, f.a, id, kind); err != nil {
			t.Fatal(err)
		}
	}
	update("message.seen", ack+1)
	check(false)
	update("message.seen", seen)
	check(true)
	if _, err := db.Exec(`DELETE FROM events WHERE project_id=? AND resource_id=? AND event_type='message.seen'`, f.a, id); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestControllerSnapshotRejectsUnpageableSequenceAndBlankBody(t *testing.T) {
	for _, change := range []string{"sequence=0", "body=char(9)"} {
		t.Run(change, func(t *testing.T) {
			f := setup(t)
			id := controllerNotice(t, f, "valid-pending-body", f.recipient, "Fixture")
			if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 7); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.DB().Exec(`UPDATE inbox_messages SET `+change+` WHERE project_id=? AND id=?`, f.a, id); err != nil {
				t.Fatal(err)
			}
			if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 7); err == nil {
				t.Fatal("snapshot admitted a retained notice that cannot be read")
			}
		})
	}
}

func TestWorkerSnapshotRejectsBlankBodyWithoutChangingValidText(t *testing.T) {
	f := setup(t)
	const body = "  retained text with spacing  "
	id := f.send(f.a, f.clientA, f.sender, f.recipient, body, "", "").ID
	db := f.store.DB()
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("valid nonblank worker message did not validate:", err)
	}
	var stored string
	if err := db.QueryRow(`SELECT body FROM inbox_messages WHERE project_id=? AND id=?`, f.a, id).Scan(&stored); err != nil || stored != body {
		t.Fatalf("validation changed retained body %q: %v", stored, err)
	}
	if _, err := db.Exec(`UPDATE inbox_messages SET body=' ' WHERE project_id=? AND id=?`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("blank worker body was accepted")
	}
}

func TestWorkerSnapshotChecksInitialReceiptAgainstNativeSend(t *testing.T) {
	f := setup(t)
	id := f.send(f.a, f.clientA, f.sender, f.recipient, "Fixture worker initial receipt", "", "").ID
	db := f.store.DB()
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("native initial receipt did not validate:", err)
	}
	if _, err := db.Exec(`UPDATE inbox_recipient_state SET seen=1 WHERE project_id=? AND message_id=?`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted a seen initial receipt inconsistent with its native send")
	}
	for _, suffix := range []string{"messages/" + id + "/delivery", "inbox/" + f.recipient, "outbox/" + f.sender} {
		errorCode(t, f.request(http.MethodGet, f.path(f.a, suffix), f.readonly, "", "", nil),
			http.StatusInternalServerError, "storage_unavailable")
	}
	for _, action := range []string{"seen", "ack"} {
		errorCode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/"+action), f.clientA, f.recipient, "fresh-"+action, struct{}{}),
			http.StatusInternalServerError, "storage_unavailable")
	}
}

func TestWorkerSnapshotRequiresReachableHandlingRevisions(t *testing.T) {
	f := setup(t)
	id := f.send(f.a, f.clientA, f.sender, f.recipient, "Fixture worker message", "", "").ID
	f.transition(f.a, f.clientA, f.recipient, id, "seen", "")
	f.transition(f.a, f.clientA, f.recipient, id, "ack", "")
	db := f.store.DB()
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("native transitions did not validate:", err)
	}
	if _, err := db.Exec(`UPDATE events SET revision=1 WHERE project_id=? AND resource_id=? AND event_type='message.seen'`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("retained worker seen event at initial revision was accepted")
	}
}

func mustAssignmentRecipient(t *testing.T, recipient string) []byte {
	t.Helper()
	raw, err := json.Marshal(recipient)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestInboxSnapshotRejectsIncompatibleWorkerHandlingHistory(t *testing.T) {
	for _, tc := range []struct {
		name, alter string
	}{
		{"same revision", `UPDATE events SET revision=2 WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`},
		{"seen after ack", `UPDATE events SET sequence=(SELECT max(sequence)+1 FROM events) WHERE project_id=? AND resource_id=? AND event_type='message.seen'`},
		{"delivery after handling", `UPDATE events SET sequence=(SELECT max(sequence)+1 FROM events) WHERE project_id=? AND resource_id=? AND event_type='message.sent'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			id := f.send(f.a, f.clientA, f.sender, f.recipient, "Fixture worker handling pair", "", "").ID
			for _, action := range []string{"seen", "ack"} {
				decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/"+action), f.clientA, f.recipient, "worker-handling-"+action, map[string]any{}), http.StatusOK, nil)
			}
			db := f.store.DB()
			if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
				t.Fatal("valid seen/ack pair:", err)
			}
			if _, err := db.Exec(tc.alter, f.a, id); err != nil {
				t.Fatal(err)
			}
			if tc.name == "same revision" {
				if _, err := db.Exec(`UPDATE inbox_recipient_state SET revision=2 WHERE project_id=? AND message_id=?`, f.a, id); err != nil {
					t.Fatal(err)
				}
			}
			if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
				t.Fatal("snapshot accepted an impossible retained handling pair")
			}
		})
	}
}

func TestInboxSnapshotRequiresTerminalWorkerAckRevision(t *testing.T) {
	f := setup(t)
	id := f.send(f.a, f.clientA, f.sender, f.recipient, "Fixture worker direct acknowledgment", "", "").ID
	decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/ack"), f.clientA, f.recipient, "worker-direct-ack", map[string]any{}), http.StatusOK, nil)
	db := f.store.DB()
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("valid direct acknowledgment:", err)
	}
	if _, err := db.Exec(`UPDATE inbox_recipient_state SET revision=3 WHERE project_id=? AND message_id=?`, f.a, id); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("snapshot accepted a revision advanced past a terminal acknowledgment")
	}
}

func TestInboxSnapshotValidatesRetainedMessageTimestamp(t *testing.T) {
	f := setup(t)
	id := f.send(f.a, f.clientA, f.sender, f.recipient, "Timestamp fixture", "", "").ID
	for _, tc := range []struct {
		value   string
		allowed bool
	}{
		{"2024-02-03T04:05:06.123456789123+13:00", true},
		{"0001-01-01T00:00:00,0000000001Z", true},
		{"0001-01-01T00:00:00.0000000000Z", false},
		{"not-a-time", false},
	} {
		if _, err := f.store.DB().Exec(`UPDATE inbox_messages SET created_at=? WHERE project_id=? AND id=?`, tc.value, f.a, id); err != nil {
			t.Fatal(err)
		}
		if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 7); (err == nil) != tc.allowed {
			t.Fatalf("retained message time %q: %v, want valid=%t", tc.value, err, tc.allowed)
		}
	}
}

func TestInboxNativeHandlingCutoverPreservesSeededV7Rows(t *testing.T) {
	// Seed retained messages, receipts and ordered events directly in the
	// canonical v7 layout; no predecessor API request is exercised.
	f := setupWithInboxSchema(t, installInboxSevenForTest)
	ctx := t.Context()
	old := f.seedPredecessorSend("predecessor message")
	f.seedPredecessorHandling(old, false)
	f.seedPredecessorHandling(old, true)
	const workerHistory = `SELECT sequence,resource_id,revision,payload_json
		FROM events WHERE event_type IN ('message.sent','message.seen','message.acknowledged') ORDER BY sequence`
	before := controllerRows(t, f.store.DB(), workerHistory)
	if len(before) != 3 {
		t.Fatal("seeded predecessor did not retain native send/seen/ACK", before)
	}
	if err := inbox.ValidateSnapshot(ctx, f.store.DB(), 7); err != nil {
		t.Fatal("predecessor worker history is not readable", err)
	}

	// Exercise the real shared allocator independently of Inbox. The later
	// history owner can remove a review.observed event, but SQLite preserves
	// the allocator across that bounded historical deletion.
	scope := core.Scope{ProjectID: f.a, PrincipalID: "fixture-retention-owner"}
	reviewSnapshot := "fixture-review-snapshot"
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return core.AppendEvent(ctx, tx, scope, "review.observed", reviewSnapshot, 1,
			map[string]any{"snapshot_id": reviewSnapshot, "queue_count": 0})
	}); err != nil {
		t.Fatal(err)
	}
	var highWater int64
	if err := f.store.DB().QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name='events'`).Scan(&highWater); err != nil {
		t.Fatal(err)
	}
	if result, err := f.store.DB().ExecContext(ctx, `DELETE FROM events
		WHERE project_id=? AND sequence=? AND event_type='review.observed' AND resource_id=?`, f.a, highWater, reviewSnapshot); err != nil {
		t.Fatal(err)
	} else if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("unrelated retention fixture removed %d rows: %v", n, err)
	}
	var retained int64
	if err := f.store.DB().QueryRowContext(ctx, `SELECT MAX(sequence) FROM events`).Scan(&retained); err != nil || retained >= highWater {
		t.Fatalf("retention must leave high-water ahead of rows: retained=%d allocator=%d (%v)", retained, highWater, err)
	}

	// Fail an isolated metadata write to prove the version and witness use one
	// exclusive migration transaction, then drain/reopen the predecessor.
	if _, err := f.store.DB().ExecContext(ctx, `CREATE TRIGGER refuse_inbox_cutover BEFORE INSERT ON metadata
		WHEN NEW.key='`+inbox.NativeWorkerHandlingCutoverKey+`'
		BEGIN SELECT RAISE(ABORT,'fixture metadata write refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(ctx, f.store); err == nil {
		t.Fatal("failed metadata write committed a partial upgrade")
	}
	var version string
	if err := f.store.DB().QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:inbox'`).Scan(&version); err != nil || version != "7" {
		t.Fatalf("failed upgrade left stamp %q: %v", version, err)
	}
	if got := controllerRows(t, f.store.DB(), `SELECT value FROM metadata WHERE key='`+inbox.NativeWorkerHandlingCutoverKey+`'`); len(got) != 0 {
		t.Fatal("failed upgrade left a cutover", got)
	}
	if _, err := f.store.DB().ExecContext(ctx, `DROP TRIGGER refuse_inbox_cutover`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	check := func() {
		t.Helper()
		var raw string
		if err := f.store.DB().QueryRowContext(ctx, `SELECT value FROM metadata WHERE key=?`, inbox.NativeWorkerHandlingCutoverKey).Scan(&raw); err != nil || raw != strconv.FormatInt(highWater, 10) {
			t.Fatalf("cutover must freeze the old allocator %d, got %q (%v)", highWater, raw, err)
		}
		if err := inbox.ValidateSnapshot(ctx, f.store.DB(), inbox.NativeWorkerHandlingSchemaVersion); err != nil {
			t.Fatal("canonical Inbox v8 snapshot was rejected", err)
		}
	}
	check()
	if after := controllerRows(t, f.store.DB(), workerHistory); !reflect.DeepEqual(after, before) {
		t.Fatal("upgrade rewrote predecessor events", before, after)
	}
	var failure *core.Error
	if err := installInboxSevenForTest(ctx, f.store); !errors.As(err, &failure) || failure.Code != "schema_unsupported" {
		t.Fatalf("predecessor migration contract opened the newer schema: %v", err)
	}
	direct := f.send(f.a, f.clientA, f.sender, f.recipient, "post-cutover direct ACK", "", "")
	f.transition(f.a, f.clientA, f.recipient, direct.ID, "ack", "")
	pair := f.send(f.a, f.clientA, f.sender, f.recipient, "post-cutover seen and ACK", "", "")
	f.transition(f.a, f.clientA, f.recipient, pair.ID, "seen", "")
	f.transition(f.a, f.clientA, f.recipient, pair.ID, "ack", "")
	var first int64
	var seen, ack int
	if err := f.store.DB().QueryRowContext(ctx, `SELECT
		MAX(CASE WHEN event_type='message.sent' THEN sequence END),
		SUM(event_type='message.seen'), SUM(event_type='message.acknowledged' AND revision=2)
		FROM events WHERE project_id=? AND resource_id=?`, f.a, direct.ID).Scan(&first, &seen, &ack); err != nil || first <= highWater || seen != 0 || ack != 1 {
		t.Fatalf("new direct ACK must not create a synthetic seen: send=%d seen=%d ack=%d (%v)", first, seen, ack, err)
	}
	check()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	check()

	// Use a transaction for each coverage case so the actual stored
	// cutover and all API-created receipts/events are shared, unmodified
	// between cases.
	for _, tc := range []struct {
		name, messageID string
		wantValid       bool
	}{
		{"predecessor seen history may be absent", old.ID, true},
		{"native seen history is required", pair.ID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := f.store.DB().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			result, err := tx.ExecContext(ctx, `DELETE FROM events
				WHERE project_id=? AND resource_id=? AND event_type='message.seen'`, f.a, tc.messageID)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("removed %d seen events, want 1: %v", n, err)
			}
			err = inbox.ValidateSnapshot(ctx, tx, inbox.NativeWorkerHandlingSchemaVersion)
			if (err == nil) != tc.wantValid {
				t.Fatalf("snapshot validation: %v; want valid=%t", err, tc.wantValid)
			}
		})
	}
	check()
}

func TestInboxStartupChecksRetainedOriginDefault(t *testing.T) {
	for _, defaultValue := range []string{"worker", "controller"} {
		t.Run(defaultValue, func(t *testing.T) {
			ctx := t.Context()
			store, err := core.Open(ctx, filepath.Join(t.TempDir(), "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ddl := inbox.SchemaSQL(8)
			ddl[1] = strings.Replace(ddl[1], "DEFAULT 'worker'", "DEFAULT '"+defaultValue+"'", 1)
			ddl = append(ddl, "INSERT INTO metadata(key,value) VALUES('"+inbox.NativeWorkerHandlingCutoverKey+"','0')")
			if err := store.EnsureSchema(ctx, "inbox", nil, nil, nil, nil, nil, nil, nil, ddl); err != nil {
				t.Fatal(err)
			}
			err = inbox.EnsureSchema(ctx, store)
			if defaultValue == "worker" {
				if err != nil {
					t.Fatal("canonical Inbox v8 was refused:", err)
				}
				return
			}
			var failure *core.Error
			if !errors.As(err, &failure) || failure.Code != "schema_invalid" {
				t.Fatalf("wrong message default: got %v", err)
			}
		})
	}
}

func TestInboxSnapshotRequiresRecipientOnPostCutoverNativeEvents(t *testing.T) {
	for _, tc := range []struct{ action, event string }{
		{"send", "message.sent"},
		{"seen", "message.seen"},
		{"ack", "message.acknowledged"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			f := setupWithInboxSchema(t, installInboxSevenForTest)
			ctx := t.Context()
			removeRecipient := func(id, event string) {
				t.Helper()
				result, err := f.store.DB().ExecContext(ctx, `UPDATE events SET payload_json=json_remove(payload_json,'$.recipient_worker_id')
					WHERE project_id=? AND resource_id=? AND event_type=?`, f.a, id, event)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := result.RowsAffected(); err != nil || n != 1 {
					t.Fatalf("removed recipient from %d events, want 1: %v", n, err)
				}
			}
			audit := f.seedPredecessorSend("predecessor audit")
			if tc.action != "send" {
				f.seedPredecessorHandling(audit, tc.action == "ack")
			}
			removeRecipient(audit.ID, tc.event)
			toHandle := f.seedPredecessorSend("predecessor for new handling")
			if err := inbox.EnsureSchema(ctx, f.store); err != nil {
				t.Fatal(err)
			}
			if err := inbox.ValidateSnapshot(ctx, f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
				t.Fatal("predecessor recipient-less audit was refused:", err)
			}
			current := toHandle
			if tc.action == "send" {
				current = f.send(f.a, f.clientA, f.sender, f.recipient, "current native send", "", "")
			} else {
				f.transition(f.a, f.clientA, f.recipient, current.ID, tc.action, "")
			}
			if err := inbox.ValidateSnapshot(ctx, f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
				t.Fatal("current native event was refused:", err)
			}
			removeRecipient(current.ID, tc.event)
			if err := inbox.ValidateSnapshot(ctx, f.store.DB(), inbox.WorkerCreationSchemaVersion); err == nil {
				t.Fatal("post-cutover event without retained recipient was accepted")
			}
		})
	}
}

func TestInboxSnapshotSeenRevisionCannotProveImportedAcknowledgment(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	const id = "imported-msg"
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(ctx, tx, f.a, id, "imported-conversation", "", preparedMessage(f))
	}); err != nil {
		t.Fatal(err)
	}
	f.transition(f.a, f.clientA, f.recipient, id, "seen", "")
	if err := inbox.ValidateSnapshot(ctx, f.store.DB(), 8); err != nil {
		t.Fatal("seen import was refused:", err)
	}
	setAck := func(ack int) {
		t.Helper()
		if _, err := f.store.DB().ExecContext(ctx, `UPDATE inbox_recipient_state SET acknowledged=? WHERE project_id=? AND message_id=?`, ack, f.a, id); err != nil {
			t.Fatal(err)
		}
	}
	setAck(1)
	if err := inbox.ValidateSnapshot(ctx, f.store.DB(), 8); err == nil {
		t.Fatal("ACK at the independently witnessed seen revision was accepted")
	}
	setAck(0)
	f.transition(f.a, f.clientA, f.recipient, id, "ack", "")
	if err := inbox.ValidateSnapshot(ctx, f.store.DB(), 8); err != nil {
		t.Fatal("valid seen-then-ACK import was refused:", err)
	}
}

func TestPreparedImportsNeedOnlyNativeHandlingAfterTheirInitialReceipt(t *testing.T) {
	for _, startHandled := range []bool{false, true} {
		t.Run(strconv.FormatBool(startHandled), func(t *testing.T) {
			f := setup(t)
			ctx, db := t.Context(), f.store.DB()
			const id = "prepared-handling-witness"
			item := preparedMessage(f)
			if startHandled {
				item.SeenAt, item.AcknowledgedAt = item.CreatedAt, item.CreatedAt
			}
			if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
				return inbox.InsertPreparedMessage(ctx, tx, f.a, id, "prepared-handling-conversation", "", item)
			}); err != nil {
				t.Fatal(err)
			}
			validate := func() error { return inbox.ValidateSnapshot(ctx, db, inbox.WorkerCreationSchemaVersion) }
			if err := validate(); err != nil {
				t.Fatal("original revision-one prepared receipt refused:", err)
			}
			if startHandled {
				got := f.transition(f.a, f.clientA, f.recipient, id, "ack", "")
				if got.Outcome != "unchanged" {
					t.Fatal("revision-one historical ACK was not retained", got)
				}
				return
			}
			f.transition(f.a, f.clientA, f.recipient, id, "ack", "")
			if err := validate(); err != nil {
				t.Fatal("prepared receipt with a native ACK refused:", err)
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM events WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`, f.a, id); err != nil {
				t.Fatal(err)
			}
			if err := validate(); err == nil {
				t.Fatal("post-import native receipt retained without its handling witness")
			}
		})
	}
}

func TestInboxSnapshotRequiresReadableRecipientWithoutEvents(t *testing.T) {
	for _, recipient := range []string{"_legacy-recipient", " "} {
		t.Run(recipient, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			const id = "retained-message"
			if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
				if err := inbox.InsertPreparedMessage(ctx, tx, f.a, id, "retained-conversation", "", preparedMessage(f)); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO workers(project_id,id,name) VALUES(?,?,'Retained Worker')`, f.a, recipient); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE inbox_messages SET recipient_worker_id=? WHERE project_id=? AND id=?`, recipient, f.a, id); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE inbox_recipient_state SET worker_id=? WHERE project_id=? AND message_id=?`, recipient, f.a, id)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			err := inbox.ValidateSnapshot(ctx, f.store.DB(), 8)
			if (err == nil) != (recipient == "_legacy-recipient") {
				t.Fatalf("unexpected retained recipient decision: %v", err)
			}
			want := http.StatusOK
			if recipient == " " {
				want = http.StatusInternalServerError
			}
			decode(t, f.request(http.MethodGet, f.path(f.a, "messages/"+id+"/delivery"), f.readonly, "", "", nil), want, nil)
			var selected struct {
				Recipient string `json:"recipient_worker_id"`
			}
			decode(t, f.request(http.MethodGet, f.path(f.a, "messages/"+id), f.readonly, "", "", nil), want, &selected)
			if want == http.StatusOK && selected.Recipient != recipient {
				t.Fatalf("selected message lost retained recipient: %q", selected.Recipient)
			}
		})
	}
}

func TestMissingPostCutoverCreationProofFailsClosed(t *testing.T) {
	f := setup(t)
	msg := f.send(f.a, f.clientA, f.sender, f.recipient, "retained message", "", "")
	ctx, db := t.Context(), f.store.DB()
	if _, err := db.ExecContext(ctx, `DELETE FROM inbox_worker_creation
		WHERE message_sequence=(SELECT sequence FROM inbox_messages WHERE project_id=? AND id=?)`, f.a, msg.ID); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"inbox/" + f.recipient, "outbox/" + f.sender, "messages/" + msg.ID + "/delivery"} {
		var result struct{ Error struct{ Code string } }
		decode(t, f.request(http.MethodGet, f.path(f.a, route), f.readonly, "", "", nil), http.StatusInternalServerError, &result)
		if result.Error.Code != "storage_unavailable" {
			t.Fatalf("route %s reported %q for missing proof", route, result.Error.Code)
		}
	}
	decode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+msg.ID+"/ack"), f.clientA, f.recipient, "missing-proof-ack", map[string]any{}), http.StatusInternalServerError, nil)
	var revision int64
	if err := db.QueryRowContext(ctx, `SELECT revision FROM inbox_recipient_state WHERE project_id=? AND message_id=?`, f.a, msg.ID).Scan(&revision); err != nil || revision != 1 {
		t.Fatalf("receipt changed despite refused proof: revision=%d err=%v", revision, err)
	}
}

func TestInboxSnapshotRequiresPostCutoverAssignmentWitness(t *testing.T) {
	f := setup(t)
	db := f.store.DB()
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	jobs.Register(f.mux, f.store)
	replay := func(worker string) (core.Scope, string) {
		t.Helper()
		r := httptest.NewRequest("GET", f.path(f.a, "message-events"), nil)
		r.SetPathValue("project_id", f.a)
		r.Header.Set("Authorization", "Bearer "+f.clientA)
		r.Header.Set("X-FC-Instance", f.store.InstanceID())
		r.Header.Set("X-FC-Worker", worker)
		scope, err := f.store.Scope(r, "read")
		if err != nil {
			t.Fatal(err)
		}
		var cursor string
		if err := f.store.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			cursor, err = f.store.MessageEventCursor(ctx, tx, scope)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return scope, cursor
	}
	initialRecipient, initialCursor := replay(f.recipient)
	transferredRecipient, transferredCursor := replay(f.sender)
	var job struct{ ID string }
	decode(t, f.request(http.MethodPost, f.path(f.a, "jobs"), f.clientA, f.sender, "provenance-create",
		map[string]any{"title": "Fixture", "worker_id": f.recipient}), http.StatusCreated, &job)
	path := f.path(f.a, "jobs/"+job.ID)
	decode(t, f.request(http.MethodPatch, path, f.admin, "", "provenance-edit",
		map[string]any{"title": "Edited", "expected_revision": 1}), http.StatusOK, nil)
	decode(t, f.request(http.MethodPatch, path, f.admin, "", "provenance-transfer",
		map[string]any{"worker_id": f.sender, "expected_revision": 2}), http.StatusOK, nil)
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("canonical native post-cutover events did not validate:", err)
	}
	initial, err := f.store.MessageEvents(t.Context(), initialRecipient, initialCursor, 10, 0, true)
	if err != nil || len(initial.Items) != 2 || !strings.Contains(string(initial.Items[0].Payload), `"sender_worker_id":"`+f.sender+`"`) {
		t.Fatalf("bound sender was not projected from the witness: %+v, %v", initial, err)
	}
	transferred, err := f.store.MessageEvents(t.Context(), transferredRecipient, transferredCursor, 10, 0, true)
	if err != nil || len(transferred.Items) != 1 || strings.Contains(string(transferred.Items[0].Payload), "sender_worker_id") {
		t.Fatalf("known unbound transition invented a sender: %+v, %v", transferred, err)
	}
	// Test read-only inspection of already-retained synthetic storage. The
	// event shape and IDs still parse, but an unbound actor cannot acquire
	// a sender when the authoritative record says there was no worker.
	var seq int64
	var raw string
	if err := db.QueryRow(`SELECT sequence,payload_json FROM events WHERE project_id=? AND resource_id=? AND revision=3 AND event_type='job.assigned'`,
		f.a, job.ID).Scan(&seq, &raw); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE events SET payload_json=json_set(payload_json,'$.sender_worker_id',?) WHERE sequence=?`, f.recipient, seq); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("stored payload attempted to supply the absent authenticated sender")
	}
	if _, err := f.store.MessageEvents(t.Context(), transferredRecipient, transferredCursor, 10, 0, true); err == nil {
		t.Fatal("replay trusted a sender contradicted by the witness")
	}
	// A stale recipient also cannot hide the corrupted event from the
	// worker identified by the available witness.
	if _, err := db.Exec(`UPDATE events SET payload_json=json_set(?,'$.recipient_worker_id',?) WHERE sequence=?`, raw, f.recipient, seq); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.MessageEvents(t.Context(), transferredRecipient, transferredCursor, 10, 0, true); err == nil {
		t.Fatal("stored recipient hid the witnessed event from its actual recipient")
	}
	if _, err := db.Exec(`UPDATE events SET payload_json=? WHERE sequence=?`, raw, seq); err != nil {
		t.Fatal(err)
	}
	var prior string
	if err := db.QueryRow(`SELECT state_json FROM job_history WHERE project_id=? AND job_id=? AND revision=2`, f.a, job.ID).Scan(&prior); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE job_history SET state_json=json_set(state_json,'$.worker_id',?) WHERE project_id=? AND job_id=? AND revision=2`,
		f.sender, f.a, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("surviving adjacent history contradicted the witnessed transition")
	}
	if _, err := f.store.MessageEvents(t.Context(), transferredRecipient, transferredCursor, 10, 0, true); err == nil {
		t.Fatal("replay ignored present contradictory job history")
	}
	if _, err := db.Exec(`UPDATE job_history SET state_json=? WHERE project_id=? AND job_id=? AND revision=2`, prior, f.a, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM metadata WHERE key='schema:job_assignment_provenance'`); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("partially installed provenance was treated as legacy")
	}
	if _, err := db.Exec(`INSERT INTO metadata VALUES('schema:job_assignment_provenance','1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM job_history WHERE project_id=? AND job_id=? AND revision=2`, f.a, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("independent transition proof with its surviving exact history was refused:", err)
	}
	if _, err := db.Exec(`DELETE FROM job_assignment_provenance WHERE project_id=? AND job_id=? AND revision=3`, f.a, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("post-cutover assignment without witness reused old payload")
	}
	if _, err := f.store.MessageEvents(t.Context(), transferredRecipient, transferredCursor, 10, 0, true); err == nil {
		t.Fatal("post-cutover replay without witness reused old payload")
	}
	if _, err := db.Exec(`UPDATE events SET payload_json=json_set(?,'$.recipient_worker_id',?) WHERE sequence=?`, raw, f.recipient, seq); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.MessageEvents(t.Context(), transferredRecipient, transferredCursor, 10, 0, true); err == nil {
		t.Fatal("assignment-aware replay crossed an unexplained post-cutover gap")
	}
	if _, err := f.store.MessageEvents(t.Context(), transferredRecipient, transferredCursor, 10, 0, false); err != nil {
		t.Fatal("ordinary message-only replay was affected by assignment proof:", err)
	}
	if _, err := db.Exec(`UPDATE events SET payload_json=? WHERE sequence=?`, raw, seq); err != nil {
		t.Fatal(err)
	}
	var unchanged string
	if err := db.QueryRow(`SELECT payload_json FROM events WHERE sequence=?`, seq).Scan(&unchanged); err != nil || unchanged != raw {
		t.Fatalf("snapshot inspection rewrote retained audit bytes: %v", err)
	}
	if _, err := db.Exec(`DROP TRIGGER job_assignment_provenance_event;
 DROP TABLE job_assignment_provenance; DROP TABLE job_assignment_cutover;
 DELETE FROM metadata WHERE key='schema:job_assignment_provenance'`); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err == nil {
		t.Fatal("legacy validation no longer required the missing adjacent history")
	}
}

func TestInboxSnapshotLegacyTransferSenderAgreementAndSelfSuppression(t *testing.T) {
	f := setup(t)
	db := f.store.DB()
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	jobs.Register(f.mux, f.store)
	dispatcher := f.create(f.path(f.a, "workers"), map[string]any{"name": "Dispatcher"}, "")
	other := f.create(f.path(f.a, "workers"), map[string]any{"name": "Other dispatcher"}, "")
	var job struct{ ID string }
	decode(t, f.request(http.MethodPost, f.path(f.a, "jobs"), f.admin, "", "legacy-provenance-create",
		map[string]any{"title": "Legacy assignment", "worker_id": f.recipient}), http.StatusCreated, &job)
	path := f.path(f.a, "jobs/"+job.ID)
	decode(t, f.request(http.MethodPatch, path, f.admin, "", "legacy-unbound-transfer",
		map[string]any{"worker_id": f.sender, "expected_revision": 1}), http.StatusOK, nil)
	decode(t, f.request(http.MethodPatch, path, f.clientA, dispatcher, "legacy-bound-transfer",
		map[string]any{"worker_id": f.recipient, "expected_revision": 2}), http.StatusOK, nil)
	decode(t, f.request(http.MethodPatch, path, f.clientA, f.recipient, "legacy-self-transfer",
		map[string]any{"worker_id": f.sender, "expected_revision": 3}), http.StatusOK, nil)
	// Make the real native notices above the prefix for a fresh cutover.
	// Do not manufacture a witness from historic payloads or recipients.
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("DROP TRIGGER job_assignment_provenance_event; DROP TABLE job_assignment_provenance; DROP TABLE job_assignment_cutover; DELETE FROM metadata WHERE key='schema:job_assignment_provenance'")
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM job_assignment_provenance").Scan(&count); err != nil || count != 0 {
		t.Fatalf("cutover fabricated legacy provenance: %d, %v", count, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM events WHERE project_id=? AND resource_id=? AND revision=4 AND event_type IN ('job.assigned','job.unassigned')",
		f.a, job.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("native self-transfer did not suppress precisely one notice: %d, %v", count, err)
	}
	check := func(wantValid bool) {
		t.Helper()
		if err := inbox.ValidateSnapshot(t.Context(), db, 7); (err == nil) != wantValid {
			t.Fatalf("valid=%t: %v", wantValid, err)
		}
	}
	check(true) // both omitted, both bound, and the real self-suppressed singleton
	exec("UPDATE events SET payload_json=json_set(payload_json,'$.sender_worker_id',?) WHERE project_id=? AND resource_id=? AND revision=2 AND event_type='job.assigned'",
		other, f.a, job.ID)
	check(false) // omission and a different admissible text ID disagree
	exec("UPDATE events SET payload_json=json_remove(payload_json,'$.sender_worker_id') WHERE project_id=? AND resource_id=? AND revision=2 AND event_type='job.assigned'",
		f.a, job.ID)
	check(true)
	exec("UPDATE events SET payload_json=json_set(payload_json,'$.sender_worker_id',?) WHERE project_id=? AND resource_id=? AND revision=3 AND event_type='job.assigned'",
		other, f.a, job.ID)
	check(false) // two different valid worker IDs disagree
	exec("UPDATE events SET payload_json=json_set(payload_json,'$.sender_worker_id',?) WHERE project_id=? AND resource_id=? AND revision=3 AND event_type='job.assigned'",
		dispatcher, f.a, job.ID)
	check(true)
}

// A retained identity is local membership data, not a URL-like sender locator.
func TestNativeAssignmentRetainsOpaqueWorkerAttribution(t *testing.T) {
	f := setup(t)
	db := f.store.DB()
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	jobs.Register(f.mux, f.store)
	const opaque = "legacy dispatcher"
	if _, err := db.Exec(`INSERT INTO workers(project_id,id,name) VALUES(?,?,?)`, f.a, opaque, "Legacy dispatcher"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", f.path(f.a, "message-events"), nil)
	r.SetPathValue("project_id", f.a)
	r.Header.Set("Authorization", "Bearer "+f.clientA)
	r.Header.Set("X-FC-Instance", f.store.InstanceID())
	r.Header.Set("X-FC-Worker", f.recipient)
	scope, err := f.store.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	var cursor string
	if err := f.store.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		cursor, err = f.store.MessageEventCursor(ctx, tx, scope)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	var prior snapshotResponse
	decode(t, f.request(http.MethodGet, f.path(f.a, "inbox/"+f.recipient+"/snapshot"), f.clientA, f.recipient, "", nil), http.StatusOK, &prior)

	var job struct{ ID string }
	decode(t, f.request(http.MethodPost, f.path(f.a, "jobs"), f.clientA, opaque, "opaque-native-assign",
		map[string]any{"title": "Fixture", "worker_id": f.recipient}), http.StatusCreated, &job)
	var retainedActor, rawSender string
	if err := db.QueryRow(`SELECT p.actor_worker_id,json_extract(e.payload_json,'$.sender_worker_id')
		FROM job_assignment_provenance p JOIN events e ON e.project_id=p.project_id AND e.resource_id=p.job_id AND e.revision=p.revision
		WHERE p.project_id=? AND p.job_id=? AND e.event_type='job.assigned'`, f.a, job.ID).Scan(&retainedActor, &rawSender); err != nil || retainedActor != opaque || rawSender != opaque {
		t.Fatalf("durable attribution was lost: %q, %q, %v", retainedActor, rawSender, err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), db, 7); err != nil {
		t.Fatal("snapshot rejected exact retained worker attribution:", err)
	}
	page, err := f.store.MessageEvents(t.Context(), scope, cursor, 10, 0, true)
	if err != nil || len(page.Items) != 1 || page.Items[0].ResourceID != job.ID || strings.Contains(string(page.Items[0].Payload), "sender_worker_id") {
		t.Fatalf("witnessed attention did not project a safe delivery: %+v, %v", page, err)
	}
	var replay core.EventPage
	decode(t, f.request(http.MethodGet, f.path(f.a, "message-events")+"?include_assignments=true&cursor="+url.QueryEscape(prior.EventCursor), f.clientA, f.recipient, "", nil), http.StatusOK, &replay)
	if len(replay.Items) != 1 || replay.Items[0].Type != "job.assigned" || replay.Items[0].ResourceID != job.ID || replay.Items[0].ActorID == "" || replay.Items[0].ActorID != page.Items[0].ActorID {
		t.Fatalf("mounted replay lost the witnessed assignment or principal: %+v", replay)
	}
	var payload map[string]string
	if err := json.Unmarshal(replay.Items[0].Payload, &payload); err != nil || !reflect.DeepEqual(payload, map[string]string{"recipient_worker_id": f.recipient}) {
		t.Fatalf("mounted replay leaked or lost opaque sender data: %v (%v)", payload, err)
	}
}

func TestAssignmentToRetainedOpaqueWorkerPreservesReplay(t *testing.T) {
	f := setup(t)
	ctx, db := t.Context(), f.store.DB()
	const recipient = "legacy%dispatcher"
	if _, err := db.ExecContext(ctx, `INSERT INTO workers(project_id,id,name) VALUES(?,?,'Retained dispatcher')`, f.a, recipient); err != nil {
		t.Fatal(err)
	}
	if err := jobs.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	jobs.Register(f.mux, f.store)
	var snapshot struct {
		EventCursor string `json:"event_cursor"`
	}
	decode(t, f.request(http.MethodGet, f.path(f.a, "inbox/"+url.PathEscape(recipient)+"/snapshot"), f.clientA, recipient, "", nil), http.StatusOK, &snapshot)
	var job struct{ ID string }
	decode(t, f.request(http.MethodPost, f.path(f.a, "jobs"), f.clientA, f.sender, "retained-recipient-handoff", map[string]any{"title": "Retained recipient handoff", "worker_id": recipient}), http.StatusCreated, &job)
	var page core.EventPage
	decode(t, f.request(http.MethodGet, f.path(f.a, "message-events?include_assignments=true&cursor="+url.QueryEscape(snapshot.EventCursor)), f.clientA, recipient, "", nil), http.StatusOK, &page)
	if len(page.Items) != 1 || page.Items[0].Type != "job.assigned" || page.Items[0].ResourceID != job.ID {
		t.Fatalf("retained recipient assignment was not replayed: %+v", page.Items)
	}
	var payload struct {
		Recipient string `json:"recipient_worker_id"`
	}
	if err := json.Unmarshal(page.Items[0].Payload, &payload); err != nil || payload.Recipient != recipient {
		t.Fatalf("retained recipient changed in replay: %q %v", payload.Recipient, err)
	}
	if err := inbox.ValidateSnapshot(ctx, db, inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("native assignment to retained worker did not validate:", err)
	}
}

func TestSnapshotRequiresAcknowledgmentAfterPostCutoverSeen(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(strconv.FormatBool(after), func(t *testing.T) {
			f := setupWithInboxSchema(t, installInboxSevenForTest)
			ctx := t.Context()
			prior := f.seedPredecessorSend("predecessor send")
			if !after {
				f.seedPredecessorHandling(prior, false)
				f.seedPredecessorHandling(prior, true)
			}
			if err := inbox.EnsureSchema(ctx, f.store); err != nil {
				t.Fatal(err)
			}
			if after {
				f.transition(f.a, f.clientA, f.recipient, prior.ID, "seen", "")
				f.transition(f.a, f.clientA, f.recipient, prior.ID, "ack", "")
			}
			check := func() error {
				return inbox.ValidateSnapshot(ctx, f.store.DB(), inbox.WorkerCreationSchemaVersion)
			}
			if err := check(); err != nil {
				t.Fatalf("complete retained history was refused: %v", err)
			}
			res, err := f.store.DB().ExecContext(ctx, `DELETE FROM events
 WHERE project_id=? AND resource_id=? AND event_type='message.acknowledged'`, f.a, prior.ID)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := res.RowsAffected(); n != 1 || err != nil {
				t.Fatalf("removed %d ACK events: %v", n, err)
			}
			if err := check(); (err != nil) != after {
				t.Fatalf("post-cutover seen=%v, validation=%v", after, err)
			}
		})
	}
}

func TestSnapshotAcceptsPreparedTimestampInUTF16Store(t *testing.T) {
	f := setupWithInboxEncoding(t, inbox.EnsureSchema, true)
	ctx := t.Context()
	p := preparedMessage(f)
	p.Body = "short"
	p.CreatedAt = "2024-02-03T04:05:06.123456789123+13:00"
	const id = "utf16-prepared-message"
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(ctx, tx, f.a, id, "utf16-prepared-conversation", "", p)
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	var retained string
	if err := f.store.DB().QueryRowContext(ctx, `SELECT created_at,length(CAST(created_at AS BLOB))
 FROM inbox_messages WHERE project_id=? AND id=?`, f.a, id).Scan(&retained, &n); err != nil || n != 2*len(p.CreatedAt) || n <= 64 || retained != p.CreatedAt {
		t.Fatalf("UTF-16 fixture not retained exactly: %q %d (%v)", retained, n, err)
	}
	if err := inbox.ValidateSnapshot(ctx, f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatalf("snapshot refused a compatible retained timestamp: %v", err)
	}
	b, err := backup.Create(ctx, f.store, f.directory, filepath.Join(t.TempDir(), "bundles"))
	if err != nil {
		t.Fatalf("backup refused a compatible retained timestamp: %v", err)
	}
	if _, err := backup.Inspect(ctx, b.Path); err != nil {
		t.Fatalf("backup inspection refused a compatible retained timestamp: %v", err)
	}
}

func TestPreparedUTF16MessageAndConversationIDsSurviveReplyAndBackup(t *testing.T) {
	f := setupWithInboxEncoding(t, inbox.EnsureSchema, true)
	ctx := t.Context()
	root, conversation := strings.Repeat("m", 128), strings.Repeat("c", 128)
	item := preparedMessage(f)
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(ctx, tx, f.a, root, conversation, "", item)
	}); err != nil {
		t.Fatal(err)
	}
	var idBytes, conversationBytes int
	if err := f.store.DB().QueryRowContext(ctx, `SELECT length(CAST(id AS BLOB)),length(CAST(conversation_id AS BLOB)) FROM inbox_messages WHERE project_id=? AND id=?`, f.a, root).Scan(&idBytes, &conversationBytes); err != nil || idBytes != 256 || conversationBytes != 256 {
		t.Fatalf("fixture did not retain UTF-16 identities: %d/%d, %v", idBytes, conversationBytes, err)
	}
	verifyBackup := func() {
		t.Helper()
		if err := inbox.ValidateSnapshot(ctx, f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
			t.Fatal(err)
		}
		b, err := backup.Create(ctx, f.store, f.directory, filepath.Join(t.TempDir(), "bundles"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backup.Inspect(ctx, b.Path); err != nil {
			t.Fatal(err)
		}
	}
	verifyBackup()

	// A separate transaction must prove the retained graph without any
	// prepared-batch cache or in-memory root witness.
	const child = "prepared-utf16-reply"
	reply := item
	reply.SourceKey, reply.ReplyToSourceKey = "utf16-child", item.SourceKey
	reply.SenderWorkerID, reply.RecipientWorkerID = item.RecipientWorkerID, item.SenderWorkerID
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(ctx, tx, f.a, child, conversation, root, reply)
	}); err != nil {
		t.Fatal(err)
	}
	f.transition(f.a, f.clientA, f.recipient, root, "ack", "ack-long-root")
	var revision int
	if err := f.store.DB().QueryRowContext(ctx, `SELECT revision FROM inbox_recipient_state WHERE project_id=? AND message_id=? AND worker_id=?`, f.a, root, f.recipient).Scan(&revision); err != nil || revision != 2 {
		t.Fatalf("native ACK did not advance imported root: %d, %v", revision, err)
	}
	actor := strings.Repeat("a", 128)
	notice := controllerNoticeAs(t, f, actor, "long-service-actor", f.recipient, "Controller review is ready")
	var actorBytes int
	if err := f.store.DB().QueryRowContext(ctx, `SELECT length(CAST(actor_id AS BLOB)) FROM events WHERE project_id=? AND resource_id=? AND event_type='message.sent'`, f.a, notice).Scan(&actorBytes); err != nil || actorBytes != 256 {
		t.Fatalf("fixture did not retain UTF-16 actor: %d, %v", actorBytes, err)
	}
	verifyBackup()
}
