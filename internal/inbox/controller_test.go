package inbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
)

func controllerNotice(t *testing.T, f *fixture, key, recipient, body string) string {
	t.Helper()
	return controllerNoticeAs(t, f, "service-lifecycle-sync", key, recipient, body)
}

func controllerNoticeAs(t *testing.T, f *fixture, actor, key, recipient, body string) string {
	t.Helper()
	var id string
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		var err error
		id, err = inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: actor}, key, recipient, body)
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

func TestOptedInPendingContextReadsMixedOrigins(t *testing.T) {
	f := setup(t)
	sent := f.send(f.a, f.clientA, f.sender, f.recipient, "worker message", "", "")
	notice := controllerNotice(t, f, "notice", f.recipient, "controller message")
	scope := pendingContextScope(t, f)
	err := f.store.Read(t.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		page, cursor, err := inbox.ReadPendingContext(core.WithControllerInbox(ctx, true), tx, f.store, scope, 10)
		if err != nil {
			return err
		}
		if cursor == "" || page.HasMore || len(page.Items) != 2 ||
			page.Items[0].ID != sent.ID || page.Items[0].SenderWorkerID != f.sender || page.Items[0].OriginKind != "" ||
			page.Items[1].ID != notice || page.Items[1].SenderWorkerID != "" || page.Items[1].OriginKind != "controller" {
			t.Fatalf("unexpected mixed pending projection: %+v", page)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOptedInJobContextCarriesControllerInboxIntoReplay(t *testing.T) {
	f := setup(t)
	if err := jobs.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	jobs.Register(f.mux, f.store)
	var job struct{ ID string }
	decode(t, f.request(http.MethodPost, f.path(f.a, "jobs"), f.clientA, f.sender, "job-context-fixture", map[string]any{
		"title": "Context fixture", "brief": "Check projected inbox replay", "worker_id": f.recipient,
	}), http.StatusCreated, &job)

	workerMessage := f.send(f.a, f.clientA, f.sender, f.recipient, "Worker message before the first notice", "", "")
	first := controllerNotice(t, f, "job-context-first", f.recipient, "First notice")
	type inboxPage struct {
		Items []struct {
			ID     string `json:"id"`
			Origin string `json:"origin_kind"`
		} `json:"items"`
		Cursor  string `json:"cursor"`
		HasMore bool   `json:"has_more"`
	}
	type jobContext struct {
		Inbox       inboxPage `json:"inbox"`
		EventCursor string    `json:"event_cursor"`
	}
	readContext := func(optedIn bool) jobContext {
		t.Helper()
		var got jobContext
		decode(t, controllerRead(t, f, f.path(f.a, "jobs/"+job.ID+"/context")+"?limit=1", optedIn), http.StatusOK, &got)
		if got.EventCursor == "" {
			t.Fatal("job context lost the replay cursor")
		}
		return got
	}
	if plain := readContext(false); len(plain.Inbox.Items) != 1 || plain.Inbox.Items[0].ID != workerMessage.ID ||
		plain.Inbox.HasMore || plain.Inbox.Cursor != "" {
		t.Fatalf("default job context exposed Controller notices: %+v", plain.Inbox)
	}
	optedIn := readContext(true)
	if len(optedIn.Inbox.Items) != 1 || optedIn.Inbox.Items[0].ID != workerMessage.ID ||
		!optedIn.Inbox.HasMore || optedIn.Inbox.Cursor == "" {
		t.Fatalf("opted-in job context lost its pending continuation: %+v", optedIn.Inbox)
	}
	next := f.path(f.a, "inbox/"+f.recipient) + "?unacknowledged=true&limit=1&cursor=" + url.QueryEscape(optedIn.Inbox.Cursor)
	if response := controllerRead(t, f, next, false); response.Code != http.StatusBadRequest {
		t.Fatalf("opted-in pending cursor crossed origin projections: %d", response.Code)
	}
	var continuation inboxPage
	decode(t, controllerRead(t, f, next, true), http.StatusOK, &continuation)
	if len(continuation.Items) != 1 || continuation.Items[0].ID != first || continuation.Items[0].Origin != "controller" || continuation.HasMore {
		t.Fatalf("opted-in pending continuation lost the Controller notice: %+v", continuation)
	}

	second := controllerNotice(t, f, "job-context-second", f.recipient, "Second notice")
	var replay struct {
		Items []struct {
			ResourceID string `json:"resource_id"`
		} `json:"items"`
	}
	decode(t, controllerRead(t, f, f.path(f.a, "message-events")+"?cursor="+url.QueryEscape(optedIn.EventCursor), true), http.StatusOK, &replay)
	if len(replay.Items) != 1 || replay.Items[0].ResourceID != second {
		t.Fatalf("replay from opted-in context did not recover exactly the next notice: %+v", replay.Items)
	}
}

func TestControllerInboxRejectsMismatchedConversationRoot(t *testing.T) {
	f := setup(t)
	selected := f.send(f.a, f.clientA, f.sender, f.recipient, "selected thread", "", "")
	controllerRoot := controllerNotice(t, f, "unrelated", f.recipient, "independent thread")
	path := f.path(f.a, "conversations/"+selected.ConversationID)
	if response := controllerRead(t, f, path, true); response.Code != http.StatusOK {
		t.Fatal("valid conversation unavailable", response.Code)
	}
	if _, err := f.store.DB().Exec(`UPDATE inbox_conversations SET root_message_id=? WHERE project_id=? AND id=?`, controllerRoot, f.a, selected.ConversationID); err != nil {
		t.Fatal(err)
	}
	response := controllerRead(t, f, path, true)
	body := response.Body.String()
	if response.Code != http.StatusInternalServerError || !strings.Contains(body, `"code":"storage_unavailable"`) ||
		strings.Contains(body, controllerRoot) || strings.Contains(body, "independent thread") {
		t.Fatal("read did not safely reject an inconsistent root", response.Code)
	}
}

func TestConversationDistinguishesInconsistentWorkerRootFromAbsence(t *testing.T) {
	f := setup(t)
	first := f.send(f.a, f.clientA, f.sender, f.recipient, "selected thread", "", "")
	other := f.send(f.a, f.clientA, f.sender, f.recipient, "separate thread", "", "")
	path := f.path(f.a, "conversations/"+first.ConversationID)
	if response := controllerRead(t, f, f.path(f.a, "conversations/missing"), false); response.Code != http.StatusNotFound {
		t.Fatalf("missing conversation: %d", response.Code)
	}
	if response := controllerRead(t, f, path, false); response.Code != http.StatusOK {
		t.Fatalf("valid worker conversation: %d", response.Code)
	}
	if _, err := f.store.DB().Exec(`UPDATE inbox_conversations SET root_message_id=? WHERE project_id=? AND id=?`, other.ID, f.a, first.ConversationID); err != nil {
		t.Fatal(err)
	}
	for _, opted := range []bool{false, true} {
		response := controllerRead(t, f, path, opted)
		body := response.Body.String()
		if response.Code != http.StatusInternalServerError || !strings.Contains(body, `"code":"storage_unavailable"`) || strings.Contains(body, other.ID) || strings.Contains(body, "separate thread") {
			t.Fatalf("inconsistent root (opted=%v): status=%d", opted, response.Code)
		}
	}
}

func TestControllerInboxDurableDedupeOriginProjectionAndOneWay(t *testing.T) {
	f := setup(t)
	id := controllerNotice(t, f, "terminal-pr-2", f.recipient, "PR #2 merged")
	if got := controllerNoticeAs(t, f, "service-lifecycle-rebound", "terminal-pr-2", f.recipient, "PR #2 merged"); got != id {
		t.Fatal("replay changed identity", got, id)
	}
	var messages, events int
	var originalActor string
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE id=?`, id).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DB().QueryRow(`SELECT count(*),COALESCE(MIN(actor_id),'') FROM events WHERE event_type='message.sent' AND resource_id=?`, id).Scan(&events, &originalActor); err != nil || messages != 1 || events != 1 || originalActor != "service-lifecycle-sync" {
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
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal(err)
	}
}

func TestControllerInboxMigrationPreservesRowsReceiptsAndSequence(t *testing.T) {
	for _, mode := range []string{"none", "empty_high", "sparse", "bad_reference", "bad_root_reference", "bad_reply_reference"} {
		t.Run(mode, func(t *testing.T) {
			store, err := core.Open(t.Context(), filepath.Join(t.TempDir(), "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err = store.EnsureSchema(t.Context(), "inbox", inbox.SchemaSQL(1)); err != nil {
				t.Fatal(err)
			}
			_, err = store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('p','Project',1,'example/project');INSERT INTO workers(project_id,id,name) VALUES('p','s','Sender'),('p','r','Recipient')`)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "none" {
				err = store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					_, err := tx.Exec(`INSERT INTO inbox_conversations VALUES('p','c','m');INSERT INTO inbox_messages(sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,body,created_at) VALUES(41,'p','m','c','s','r','retained','2026-11-02T00:00:00Z');INSERT INTO inbox_recipient_state VALUES('p','m','r',1,1,3);UPDATE sqlite_sequence SET seq=99 WHERE name='inbox_messages'`)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				if mode == "empty_high" {
					err = store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON;DELETE FROM inbox_recipient_state;DELETE FROM inbox_conversations;DELETE FROM inbox_messages`)
						return err
					})
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			var repair string
			if strings.HasPrefix(mode, "bad_") {
				conn, err := store.DB().Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				corrupt := `UPDATE inbox_messages SET recipient_worker_id='missing'`
				repair = `UPDATE inbox_messages SET recipient_worker_id='r'`
				child, parent := "inbox_messages", "workers"
				if mode == "bad_root_reference" {
					corrupt = `UPDATE inbox_conversations SET root_message_id='missing'`
					repair = `UPDATE inbox_conversations SET root_message_id='m'`
					child, parent = "inbox_conversations", "inbox_messages"
				} else if mode == "bad_reply_reference" {
					corrupt = `UPDATE inbox_messages SET reply_to_message_id='missing'`
					repair = `UPDATE inbox_messages SET reply_to_message_id=NULL`
					child, parent = "inbox_messages", "inbox_messages"
				}
				_, err = conn.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF;`+corrupt+`;PRAGMA foreign_keys=ON`)
				if err == nil {
					var broken bool
					err = conn.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check WHERE "table"=? AND parent=?)`, child, parent).Scan(&broken)
					if err == nil && !broken {
						err = fmt.Errorf("fixture has no broken reference from %s to %s", child, parent)
					}
				}
				_ = conn.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			before := controllerRows(t, store.DB(), `SELECT sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at FROM inbox_messages`)
			conversations := controllerRows(t, store.DB(), `SELECT * FROM inbox_conversations`)
			states := controllerRows(t, store.DB(), `SELECT * FROM inbox_recipient_state`)
			seq := controllerRows(t, store.DB(), `SELECT seq FROM sqlite_sequence WHERE name='inbox_messages'`)
			err = inbox.EnsureSchema(t.Context(), store)
			if strings.HasPrefix(mode, "bad_") {
				var failure *core.Error
				if !errors.As(err, &failure) || failure.Code != "schema_invalid" {
					t.Fatalf("migration did not reject inconsistent old references: %v", err)
				}
				if got := controllerRows(t, store.DB(), `SELECT value FROM metadata WHERE key='schema:inbox'`); len(got) != 1 || got[0][0] != "1" {
					t.Fatal("failed conversion advanced metadata", got)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, controllerRows(t, store.DB(), `SELECT sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at FROM inbox_messages`)) || !reflect.DeepEqual(conversations, controllerRows(t, store.DB(), `SELECT * FROM inbox_conversations`)) || !reflect.DeepEqual(states, controllerRows(t, store.DB(), `SELECT * FROM inbox_recipient_state`)) || !reflect.DeepEqual(seq, controllerRows(t, store.DB(), `SELECT seq FROM sqlite_sequence WHERE name='inbox_messages'`)) {
				t.Fatal("migration changed retained data/receipts/sequence")
			}
			if got := controllerRows(t, store.DB(), `SELECT name FROM sqlite_schema WHERE name LIKE 'inbox_migration_%'`); len(got) != 0 {
				t.Fatal("migration leaked intermediate schema objects", got)
			}
			if repair != "" {
				// The public classification intentionally hides driver
				// details. Correct only the proven bad reference and
				// show the same migration now completes.
				if _, err := store.DB().ExecContext(t.Context(), repair); err != nil {
					t.Fatal(err)
				}
			}
			if err = inbox.EnsureSchema(t.Context(), store); err != nil {
				t.Fatal(err)
			}
			var version int
			if err := store.DB().QueryRowContext(t.Context(), "SELECT value FROM metadata WHERE key='schema:inbox'").Scan(&version); err != nil || version != inbox.WorkerCreationSchemaVersion {
				t.Fatalf("successful migration did not reach current Inbox schema: %d, %v", version, err)
			}
		})
	}
}

func TestControllerInboxMigrationRetainsPopulatedReplyGraph(t *testing.T) {
	store, err := core.Open(t.Context(), filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err = store.EnsureSchema(t.Context(), "inbox", inbox.SchemaSQL(1)); err != nil {
		t.Fatal(err)
	}
	_, err = store.DB().Exec(`INSERT INTO projects(id,name,github_repository_id,repository) VALUES('p','Project',1,'example/project');
INSERT INTO workers(project_id,id,name) VALUES('p','s','Sender'),('p','r','Recipient');
CREATE INDEX fixture_root_fk ON inbox_conversations(project_id,root_message_id);
CREATE INDEX fixture_reply_fk ON inbox_messages(project_id,reply_to_message_id)`)
	if err != nil {
		t.Fatal(err)
	}
	// Keep several thousand conversations and replies in one project. Without
	// bounded child-key lookups, the DROP/rebuild scans that entire project for
	// each message and can exhaust the ordinary startup migration budget.
	// Synthetic population is not an ordinary background mutation: its 6000
	// inserts can exceed that API's two-second budget under the race detector.
	// Keep fixture construction separate from the unchanged migration deadline.
	tx, err := store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(t.Context(), `
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<3000)
INSERT INTO inbox_conversations SELECT 'p',printf('c%05d',x),printf('m%05d',2*x-1) FROM n;
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<3000)
INSERT INTO inbox_messages(sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,body,created_at)
SELECT 2*x-1,'p',printf('m%05d',2*x-1),printf('c%05d',x),'s','r','retained root','2026-11-02T00:00:00Z' FROM n;
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<3000)
INSERT INTO inbox_messages(sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at)
SELECT 2*x,'p',printf('m%05d',2*x),printf('c%05d',x),'r','s',printf('m%05d',2*x-1),'retained reply','2026-11-02T00:00:01Z' FROM n;
INSERT INTO inbox_recipient_state SELECT project_id,id,recipient_worker_id,1,1,3 FROM inbox_messages;
UPDATE sqlite_sequence SET seq=10000 WHERE name='inbox_messages';
INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json)
SELECT value,'principal','p','message.send','r','retained-key','retained-fingerprint','{"id":"m00001"}' FROM metadata WHERE key='instance_id';
INSERT INTO events(project_id,event_type,resource_id,revision,actor_id,payload_json,created_at)
VALUES('p','message.sent','m00001',1,'principal','{"id":"m00001"}','2026-11-02T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = store.DB().Exec(`DROP INDEX fixture_root_fk;DROP INDEX fixture_reply_fk`); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		`SELECT sequence,project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at FROM inbox_messages ORDER BY sequence`,
		`SELECT * FROM inbox_conversations ORDER BY project_id,id`,
		`SELECT * FROM inbox_recipient_state ORDER BY project_id,message_id,worker_id`,
		`SELECT * FROM receipts`, `SELECT * FROM events`,
		`SELECT seq FROM sqlite_sequence WHERE name='inbox_messages'`,
	}
	before := make([][][]any, len(queries))
	for i, query := range queries {
		before[i] = controllerRows(t, store.DB(), query)
	}
	if len(before[0]) != 6000 {
		t.Fatal("populated fixture incomplete", len(before[0]))
	}
	if err = inbox.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	for i, query := range queries {
		if !reflect.DeepEqual(before[i], controllerRows(t, store.DB(), query)) {
			t.Fatal("migration changed retained graph, receipts, events or sequence", query)
		}
	}
	if got := controllerRows(t, store.DB(), `PRAGMA foreign_key_check`); len(got) != 0 {
		t.Fatal("migrated graph has invalid references", got)
	}
	if got := controllerRows(t, store.DB(), `SELECT name FROM sqlite_schema WHERE name LIKE 'inbox_migration_%'`); len(got) != 0 {
		t.Fatal("migration leaked intermediate schema objects", got)
	}
	if err = inbox.ValidateSnapshot(t.Context(), store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal(err)
	}
	if err = inbox.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal(err)
	}
}
func TestInboxMigrationReplaysPredecessorSendReceipt(t *testing.T) {
	f := setupWithInboxSchema(t, installInboxSevenForTest)
	ctx := t.Context()
	const key, body = "retained-predecessor-send", "retained predecessor message"
	const sender, recipient = "worker-predecessor-golden-sender", "worker-predecessor-golden-recipient"
	// Captured from the mounted send handler at predecessor main 5fd0f7ba
	// with the stable sender, recipient, body and key above. Keep these bytes
	// frozen: using current Store.Mutate to mint the fixture masks changes
	// in either the fingerprint or the predecessor result wire format.
	const fingerprint = "19df2e8dfdbcecf97dbfb10566d31715d6d030aea16aa6a26816b05a52120c8d"
	const response = `{"id":"msg_459b0473f618a2be7d036a203f35192f","conversation_id":"conv_a9f82d1e8fadc78ccaf1fd5b866fc88b","outcome":"sent"}`
	var prior receipt
	if err := json.Unmarshal([]byte(response), &prior); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().ExecContext(ctx, "INSERT INTO workers(project_id,id,name) VALUES (?,?,?),(?,?,?)", f.a, sender, "Golden sender", f.a, recipient, "Golden recipient"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, f.path(f.a, "messages"), nil)
	req.SetPathValue("project_id", f.a)
	req.Header.Set("Authorization", "Bearer "+f.clientA)
	req.Header.Set("X-FC-Worker", sender)
	scope, err := f.store.Scope(req, "write")
	if err != nil {
		t.Fatal(err)
	}
	const created = "2026-11-02T00:00:00Z"
	if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_conversations(project_id,id,root_message_id) VALUES(?,?,?)", f.a, prior.ConversationID, prior.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,body,created_at) VALUES(?,?,?,?,?,?,?)", f.a, prior.ID, prior.ConversationID, sender, recipient, body, created); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_recipient_state(project_id,message_id,worker_id) VALUES(?,?,?)", f.a, prior.ID, recipient); err != nil {
			return err
		}
		if err := core.AppendEvent(ctx, tx, scope, "message.sent", prior.ID, 1, map[string]string{
			"conversation_id": prior.ConversationID, "sender_worker_id": sender, "recipient_worker_id": recipient,
		}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO receipts(instance_id,principal_id,project_id,operation,target,key,fingerprint,response_json,created_at)
 VALUES(?,?,?,'messages.send','collection',?,?,?,?)`, f.store.InstanceID(), scope.PrincipalID, f.a, key, fingerprint, response, created)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	before := f.eventCount(f.a)
	originalRows := controllerRows(t, f.store.DB(), "SELECT * FROM inbox_messages")
	got := f.request("POST", f.path(f.a, "messages"), f.clientA, sender, key, map[string]any{"recipient_worker_id": recipient, "body": body})
	if got.Code != http.StatusCreated || strings.TrimSuffix(got.Body.String(), "\n") != response || f.eventCount(f.a) != before ||
		!reflect.DeepEqual(originalRows, controllerRows(t, f.store.DB(), "SELECT * FROM inbox_messages")) {
		t.Fatalf("retry did not return the unchanged predecessor send receipt: %d %s", got.Code, got.Body.String())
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
	mixed := controllerRead(t, f, f.path(f.a, "message-events")+"?cursor="+url.QueryEscape(snapshot.EventCursor)+"&limit=1", false)
	var mixedFeed struct {
		Items   []map[string]any `json:"items"`
		Cursor  string           `json:"cursor"`
		HasMore bool             `json:"has_more"`
	}
	if mixed.Code != http.StatusOK || json.Unmarshal(mixed.Body.Bytes(), &mixedFeed) != nil || len(mixedFeed.Items) != 1 ||
		mixedFeed.Items[0]["resource_id"] != first.ID || !mixedFeed.HasMore || mixedFeed.Cursor == "" || mixedFeed.Cursor == snapshot.EventCursor {
		t.Fatal("event feed did not filter before limiting the mixed page", mixed.Code, mixed.Body.String())
	}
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
	start = mixedFeed.Cursor
	oldFeed.Items, oldFeed.Cursor = nil, ""
	oldEvents = controllerRead(t, f, f.path(f.a, "message-events")+"?cursor="+url.QueryEscape(start)+"&limit=1", false)
	if oldEvents.Code != 200 || json.Unmarshal(oldEvents.Body.Bytes(), &oldFeed) != nil || len(oldFeed.Items) != 1 || oldFeed.Items[0]["resource_id"] != second.ID {
		t.Fatal("mixed event feed did not resume at second worker event", oldEvents.Code, oldEvents.Body.String())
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

func TestOutboxUnfilteredPagingUsesProductionSenderSeek(t *testing.T) {
	f := setup(t)
	for _, newest := range []bool{false, true} {
		op := ">"
		if newest {
			op = "<"
		}
		query, args := inbox.OutboxPageSQLForTest(t.Context(), f.a, f.sender, false, false, newest, 20, 100)
		rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		var seek bool
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
			seek = seek || strings.HasPrefix(detail, "SEARCH m ") &&
				strings.Contains(detail, "USING INDEX inbox_sender_page (") &&
				strings.Contains(detail, "project_id=?") && strings.Contains(detail, "sender_worker_id=?") &&
				strings.Contains(detail, "sequence"+op+"?")
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if !seek || strings.Contains(plan.String(), "TEMP B-TREE") {
			t.Fatalf("outbox production query did not seek without sorting (newest=%v): %s", newest, plan.String())
		}
	}
}

func TestInboxSenderIndexMigrationAndSnapshot(t *testing.T) {
	store, err := core.Open(t.Context(), filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.EnsureSchema(t.Context(), "inbox", inbox.SchemaSQL(1), []string{
		"DROP TABLE inbox_messages", inbox.SchemaSQL(2)[1], inbox.SchemaSQL(2)[3], inbox.SchemaSQL(2)[4],
	}); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), store.DB(), 2); err != nil {
		t.Fatal("original v2 snapshot", err)
	}
	if err := inbox.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal("migrate v2 to current Inbox schema", err)
	}
	if got := controllerRows(t, store.DB(), `SELECT value FROM metadata WHERE key='schema:inbox'`); len(got) != 1 || got[0][0] != strconv.Itoa(inbox.WorkerCreationSchemaVersion) {
		t.Fatal("missing current Inbox metadata", got)
	}
	var id, parent, unused int
	var plan string
	if err := store.DB().QueryRow(`EXPLAIN QUERY PLAN SELECT sequence,id FROM inbox_messages WHERE project_id=? AND sender_worker_id=? AND sequence<? ORDER BY sequence DESC LIMIT 20`, "p", "s", 100).Scan(&id, &parent, &unused, &plan); err != nil || !strings.Contains(plan, "USING INDEX inbox_sender_page") {
		t.Fatalf("outbox lookup misses sender index: %q (%v)", plan, err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("canonical current snapshot", err)
	}
	if _, err := store.DB().Exec("DROP INDEX inbox_recipient_worker_page"); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), store.DB(), inbox.WorkerCreationSchemaVersion); err == nil {
		t.Fatal("accepted current snapshot missing worker recipient index")
	}
	const workerRecipientIndex = "CREATE INDEX inbox_recipient_worker_page ON inbox_messages(project_id,recipient_worker_id,sequence) WHERE origin_kind='worker'"
	if _, err := store.DB().Exec(workerRecipientIndex); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("snapshot rejected the restored recipient index before sender corruption:", err)
	}
	if err := inbox.EnsureSchema(t.Context(), store); err != nil {
		t.Fatal("stamped startup rejected the restored recipient index before sender corruption:", err)
	}
	for _, ddl := range []string{
		"DROP INDEX inbox_sender_page",
		"CREATE INDEX inbox_sender_page ON inbox_messages(project_id,recipient_worker_id,sequence)",
	} {
		if _, err := store.DB().Exec(ddl); err != nil {
			t.Fatal(err)
		}
		if err := inbox.ValidateSnapshot(t.Context(), store.DB(), inbox.WorkerCreationSchemaVersion); err == nil {
			t.Fatalf("accepted a noncanonical current snapshot after %q", ddl)
		}
		var failure *core.Error
		if err := inbox.EnsureSchema(t.Context(), store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
			t.Fatalf("stamped startup after %q did not refuse the noncanonical sender index: %v", ddl, err)
		}
	}
}

func TestInboxStartupRejectsMalformedRetainedReceiptTable(t *testing.T) {
	for _, version := range []int{1, 7} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			ctx := t.Context()
			store, err := core.Open(ctx, filepath.Join(t.TempDir(), "private-state"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			ddl := append([]string(nil), inbox.SchemaSQL(version)...)
			original := ddl[2]
			ddl[2] = strings.Replace(original, " AND acknowledged <= seen", "", 1)
			if ddl[2] == original {
				t.Fatal("fixture did not remove the receipt constraint")
			}
			migrations := make([][]string, version)
			migrations[version-1] = ddl
			if err := store.EnsureSchema(ctx, "inbox", migrations...); err != nil {
				t.Fatal(err)
			}
			var failure *core.Error
			if err := inbox.EnsureSchema(ctx, store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
				t.Fatalf("startup admitted malformed v%d receipt layout: %v", version, err)
			}
			var actual string
			if err := store.DB().QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:inbox'`).Scan(&actual); err != nil || actual != strconv.Itoa(version) {
				t.Fatalf("startup changed the stamp after refusal: %q, %v", actual, err)
			}
		})
	}
}

func TestControllerNoticeRequiresItsManagedWriteBoundary(t *testing.T) {
	f := setup(t)
	scope := core.Scope{ProjectID: f.a, PrincipalID: "service-lifecycle-sync"}
	assertRefused := func(ctx context.Context, tx *sql.Tx) {
		t.Helper()
		id, err := inbox.PublishControllerMessage(ctx, tx, scope, "requires-managed-write", f.recipient, "A Controller notice")
		var failure *core.Error
		if id != "" || !errors.As(err, &failure) || failure.Code != "validation_failed" {
			t.Fatalf("unbound write was not refused: id=%q, err=%v", id, err)
		}
	}
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	assertRefused(t.Context(), tx)
	// Even an actual managed context is valid only for its own transaction.
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, managed *sql.Tx) error {
		assertRefused(ctx, tx)
		assertRefused(t.Context(), managed)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if rows := controllerRows(t, f.store.DB(), `SELECT id FROM inbox_messages WHERE origin_kind='controller'`); len(rows) != 0 {
		t.Fatal("refused write retained a notice", rows)
	}
	var events int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE project_id=? AND event_type='message.sent'`, f.a).Scan(&events); err != nil || events != 0 {
		t.Fatalf("refused write retained an event: count=%d, err=%v", events, err)
	}
	id := controllerNotice(t, f, "requires-managed-write", f.recipient, "A Controller notice")
	if id == "" {
		t.Fatal("valid managed retry did not publish")
	}
}

func TestControllerNoticeRejectsActorOutsideReplayContract(t *testing.T) {
	f := setup(t)
	err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: "service/lifecycle-sync"}, "test-invalid-service-actor", f.recipient, "A notice")
		return err
	})
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "validation_failed" {
		t.Fatalf("invalid actor error = %v", err)
	}
	if rows := controllerRows(t, f.store.DB(), `SELECT id FROM inbox_messages WHERE origin_kind='controller'`); len(rows) != 0 {
		t.Fatal("invalid actor retained a notice")
	}
	controllerNotice(t, f, "test-valid-service-actor", f.recipient, "A notice")
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("valid actor must produce a replayable notice", err)
	}
}

func requireInboxStamp(t *testing.T, f *fixture, want string) {
	t.Helper()
	var got string
	if err := f.store.DB().QueryRowContext(t.Context(), `SELECT value FROM metadata WHERE key='schema:inbox'`).Scan(&got); err != nil || got != want {
		t.Fatalf("inbox stamp = %q, want %q (%v)", got, want, err)
	}
}

func assertInboxV7UpgradeRefused(t *testing.T, f *fixture) {
	t.Helper()
	var failure *core.Error
	if err := inbox.EnsureSchema(t.Context(), f.store); !errors.As(err, &failure) || failure.Code != "schema_invalid" {
		t.Fatalf("incompatible inbox v7 upgrade returned %v", err)
	}
	requireInboxStamp(t, f, "7")
}

func TestInboxStampedV7ChecksRecipientFilterDefinition(t *testing.T) {
	f := setupWithInboxSchema(t, installInboxSevenForTest)
	requireInboxStamp(t, f, "7")
	const name = "inbox_recipient_pending_page"
	if _, err := f.store.DB().Exec("DROP INDEX " + name); err != nil {
		t.Fatal(err)
	}
	assertInboxV7UpgradeRefused(t, f)
	if _, err := f.store.DB().Exec("CREATE INDEX " + name + " ON inbox_messages(project_id,recipient_worker_id,sequence) WHERE outbox_state<2"); err != nil {
		t.Fatal(err)
	}
	assertInboxV7UpgradeRefused(t, f)
}

func TestInboxStampedV7ChecksWorkerPageIndex(t *testing.T) {
	f := setupWithInboxSchema(t, installInboxSevenForTest)
	requireInboxStamp(t, f, "7")
	if _, err := f.store.DB().Exec("DROP INDEX inbox_recipient_worker_page"); err != nil {
		t.Fatal(err)
	}
	assertInboxV7UpgradeRefused(t, f)
	if _, err := f.store.DB().Exec("CREATE INDEX inbox_recipient_worker_page ON inbox_messages(project_id,recipient_worker_id,sequence) WHERE origin_kind='worker'"); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal("restored canonical index was refused:", err)
	}
	requireInboxStamp(t, f, strconv.Itoa(inbox.WorkerCreationSchemaVersion))
}

func TestInboxStampedV1MessageLayoutIsPreservedOrRefused(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(strconv.FormatBool(extra), func(t *testing.T) {
			f := setupWithInboxSchema(t, func(ctx context.Context, store *core.Store) error {
				return store.EnsureSchema(ctx, "inbox", inbox.SchemaSQL(1))
			})
			ctx := t.Context()
			requireInboxStamp(t, f, "1")
			if extra {
				if _, err := f.store.DB().ExecContext(ctx, "ALTER TABLE inbox_messages ADD COLUMN retained_note TEXT NOT NULL DEFAULT 'keep'"); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_conversations(project_id,id,root_message_id) VALUES(?,'prior','prior-root')", f.a); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,body,created_at)
					VALUES(?,'prior-root','prior',?,?,'prior body','2026-01-01T00:00:00Z')`, f.a, f.sender, f.recipient)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, "INSERT INTO inbox_recipient_state(project_id,message_id,worker_id) VALUES(?,'prior-root',?)", f.a, f.recipient)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			err := inbox.EnsureSchema(ctx, f.store)
			if extra {
				var failure *core.Error
				if !errors.As(err, &failure) || failure.Code != "schema_invalid" {
					t.Fatalf("unexpected v1 layout was not refused: %v", err)
				}
				requireInboxStamp(t, f, "1")
				var note string
				if err := f.store.DB().QueryRowContext(ctx, "SELECT retained_note FROM inbox_messages WHERE id='prior-root'").Scan(&note); err != nil || note != "keep" {
					t.Fatalf("preserved predecessor field = %q: %v", note, err)
				}
			} else {
				if err != nil {
					t.Fatal("canonical v1 layout failed migration:", err)
				}
				requireInboxStamp(t, f, strconv.Itoa(inbox.WorkerCreationSchemaVersion))
			}
			var body string
			if err := f.store.DB().QueryRowContext(ctx, "SELECT body FROM inbox_messages WHERE id='prior-root'").Scan(&body); err != nil || body != "prior body" {
				t.Fatalf("retained message body = %q: %v", body, err)
			}
		})
	}
}

func TestControllerInboxDeliveryAndHandlingRefuseInconsistentNoticeRoot(t *testing.T) {
	f := setup(t)
	id := controllerNotice(t, f, "selected-notice", f.recipient, "Fixture selected notice")
	other := f.send(f.a, f.clientA, f.sender, f.recipient, "Separate conversation", "", "")
	ctx, db := t.Context(), f.store.DB()
	var conversation string
	if err := db.QueryRowContext(ctx, "SELECT conversation_id FROM inbox_messages WHERE project_id=? AND id=?", f.a, id).Scan(&conversation); err != nil {
		t.Fatal(err)
	}
	root := func(message string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, "UPDATE inbox_conversations SET root_message_id=? WHERE project_id=? AND id=?", message, f.a, conversation); err != nil {
			t.Fatal(err)
		}
	}
	deliveryPath := f.path(f.a, "messages/"+id+"/delivery")
	decode(t, controllerRead(t, f, deliveryPath, true), http.StatusOK, nil)
	root(other.ID)
	errorCode(t, controllerRead(t, f, deliveryPath, true), http.StatusInternalServerError, "storage_unavailable")
	decode(t, controllerRead(t, f, f.path(f.a, "messages/"+other.ID+"/delivery"), true), http.StatusOK, nil)
	before := f.eventCount(f.a)
	for _, action := range []string{"seen", "ack"} {
		errorCode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+id+"/"+action), f.clientA, f.recipient, "retained-"+action, map[string]any{}), http.StatusInternalServerError, "storage_unavailable")
	}
	var revision int
	var seen, acknowledged bool
	if err := db.QueryRowContext(ctx, "SELECT revision,seen,acknowledged FROM inbox_recipient_state WHERE project_id=? AND message_id=?", f.a, id).Scan(&revision, &seen, &acknowledged); err != nil || revision != 1 || seen || acknowledged || f.eventCount(f.a) != before {
		t.Fatalf("corrupt root changed notice receipt or emitted an event: revision=%d seen=%t ack=%t (%v)", revision, seen, acknowledged, err)
	}
	root(id)
	decode(t, controllerRead(t, f, deliveryPath, true), http.StatusOK, nil)
	f.transition(f.a, f.clientA, f.recipient, id, "seen", "retained-seen")
	f.transition(f.a, f.clientA, f.recipient, id, "ack", "retained-ack")
	if err := db.QueryRowContext(ctx, "SELECT revision,seen,acknowledged FROM inbox_recipient_state WHERE project_id=? AND message_id=?", f.a, id).Scan(&revision, &seen, &acknowledged); err != nil || revision != 3 || !seen || !acknowledged || f.eventCount(f.a) != before+2 {
		t.Fatalf("repaired notice failed valid transitions: revision=%d seen=%t ack=%t (%v)", revision, seen, acknowledged, err)
	}
}

func TestControllerInboxEventInsertFailureRollsBackEveryNoticeRow(t *testing.T) {
	f := setup(t)
	ctx, db := t.Context(), f.store.DB()
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER refuse_fixture_notice_event BEFORE INSERT ON events
		WHEN NEW.event_type='message.sent' BEGIN SELECT RAISE(ABORT,'fixture notice event rejected'); END`); err != nil {
		t.Fatal(err)
	}
	tables := []string{"inbox_conversations", "inbox_messages", "inbox_recipient_state"}
	err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := inbox.PublishControllerMessage(ctx, tx, core.Scope{ProjectID: f.a, PrincipalID: "service-lifecycle-sync"}, "fixture-atomic-notice", f.recipient, "Fixture notice")
		// Confirm the failure came after all preceding inserts, not from
		// admission or a missing fixture. SQLite ABORT leaves these writes
		// visible inside the transaction until the caller rolls it back.
		for _, table := range tables {
			var count int
			if readErr := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE project_id=?", f.a).Scan(&count); readErr != nil || count != 1 {
				t.Fatalf("did not reach the final event step: %s count=%d (%v)", table, count, readErr)
			}
		}
		return err
	})
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "storage_unavailable" {
		t.Fatalf("did not get the event insert storage failure: %v", err)
	}
	for _, table := range tables {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE project_id=?", f.a).Scan(&count); err != nil || count != 0 {
			t.Fatalf("notice row escaped transaction in %s: %d (%v)", table, count, err)
		}
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER refuse_fixture_notice_event`); err != nil {
		t.Fatal(err)
	}
	id := controllerNotice(t, f, "fixture-atomic-notice", f.recipient, "Fixture notice")
	if replay := controllerNotice(t, f, "fixture-atomic-notice", f.recipient, "Fixture notice"); replay != id {
		t.Fatalf("same-key retry disagreed: %s vs %s", id, replay)
	}
	var events int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE resource_id=? AND event_type='message.sent'", id).Scan(&events); err != nil || events != 1 {
		t.Fatalf("successful retry must publish one event: %d (%v)", events, err)
	}
	if err := inbox.ValidateSnapshot(ctx, db, inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatal("retry did not commit a complete notice:", err)
	}
}

func TestControllerNoticeRetryAndSnapshotAcrossSQLiteEncodings(t *testing.T) {
	for _, encoding := range []string{"UTF-8", "UTF-16LE", "UTF-16BE"} {
		t.Run(encoding, func(t *testing.T) {
			f := setupInboxEncoding(t, inbox.EnsureSchema, encoding)
			id := controllerNotice(t, f, "encoding-check", f.recipient, "Ordinary lifecycle status")
			if replay := controllerNoticeAs(t, f, "service-lifecycle-rebound", "encoding-check", f.recipient, "Ordinary lifecycle status"); replay != id {
				t.Fatalf("retry changed notice ID: %q, want %q", replay, id)
			}
			f.transition(f.a, f.clientA, f.recipient, id, "ack", "")
			if replay := controllerNoticeAs(t, f, "service-lifecycle-rebound", "encoding-check", f.recipient, "Ordinary lifecycle status"); replay != id {
				t.Fatalf("acknowledgment changed replay notice ID: %q, want %q", replay, id)
			}
			if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
				t.Fatalf("validate snapshot with an acknowledged Controller notice: %v", err)
			}
		})
	}
}

func TestControllerNoticeReplayRemainsAvailableAfterRetirement(t *testing.T) {
	f := setup(t)
	const key, body = "existing-retired-notice", "Retained notice"
	id := controllerNotice(t, f, key, f.recipient, body)
	f.transition(f.a, f.clientA, f.recipient, id, "ack", "")
	if _, err := f.store.DB().Exec(`INSERT INTO worker_retirements VALUES(?,?,'2026-11-02T00:00:00Z','service-lifecycle-sync')`, f.a, f.recipient); err != nil {
		t.Fatal(err)
	}
	if got := controllerNoticeAs(t, f, "service-lifecycle-rebound", key, f.recipient, body); got != id {
		t.Fatalf("retirement changed existing notice ID: %q, want %q", got, id)
	}
	if got := controllerNotice(t, f, "new-retired-notice", f.recipient, "No new notification"); got != "" {
		t.Fatal("retired recipient received a new notice", got)
	}
	var events int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE project_id=? AND event_type='message.sent'`, f.a).Scan(&events); err != nil || events != 1 {
		t.Fatal("replay or retirement skip changed send count", events, err)
	}
}
