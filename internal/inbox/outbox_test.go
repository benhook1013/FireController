package inbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
)

func outbox(t *testing.T, f *fixture, worker, query string) page {
	t.Helper()
	var result page
	decode(t, f.request(http.MethodGet, f.path(f.a, "outbox/"+worker)+query, f.readonly, "", "", nil), http.StatusOK, &result)
	return result
}

func delivery(t *testing.T, f *fixture, id string) map[string]any {
	t.Helper()
	var result map[string]any
	decode(t, f.request(http.MethodGet, f.path(f.a, "messages/"+id+"/delivery"), f.readonly, "", "", nil), http.StatusOK, &result)
	return result
}

func TestOutboxDiscoveryAndSelectedDeliveryKeepRecipientStateExplicit(t *testing.T) {
	f := setup(t)
	first := f.send(f.a, f.clientA, f.sender, f.recipient, strings.Repeat("é", 161), "", "")
	seen := f.send(f.a, f.clientA, f.sender, f.recipient, "seen but not handled", "", "")
	handled := f.send(f.a, f.clientA, f.sender, f.recipient, "handled", "", "")
	f.send(f.a, f.clientA, f.recipient, f.sender, "incoming reply", first.ID, "")
	f.send(f.b, f.clientB, f.bSender, f.bRecipient, "foreign outgoing", "", "")
	f.transition(f.a, f.clientA, f.recipient, seen.ID, "seen", "")
	f.transition(f.a, f.clientA, f.recipient, handled.ID, "ack", "")
	incoming := f.request(http.MethodGet, f.path(f.a, "inbox/"+f.sender), f.readonly, "", "", nil)
	if incoming.Code != http.StatusOK {
		t.Fatalf("initial inbox read = HTTP %d, want %d", incoming.Code, http.StatusOK)
	}
	events := f.eventCount(f.a)
	response := f.request(http.MethodGet, f.path(f.a, "outbox/"+f.sender), f.readonly, "", "", nil)
	var all page
	decode(t, response, http.StatusOK, &all)
	if len(all.Items) != 3 || all.HasMore || all.Items[0].ID != first.ID || all.Items[1].ID != seen.ID || all.Items[2].ID != handled.ID || all.Items[0].Preview != strings.Repeat("é", 160) || !all.Items[0].PreviewTruncated {
		t.Fatal("sender discovery lost original order or bounded preview", all)
	}
	for _, item := range all.Items {
		if item.SenderWorkerID != f.sender || item.RecipientWorkerID != f.recipient || item.ConversationID == "" || item.Body != "" {
			t.Fatal("outbox leaked full text or lost identities", item)
		}
	}
	var flags struct {
		Items []struct {
			Seen         *bool `json:"seen"`
			Acknowledged *bool `json:"acknowledged"`
		} `json:"items"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &flags); err != nil || len(flags.Items) != len(all.Items) {
		t.Fatalf("read raw outbox receipt flags: %v", err)
	}
	for i, want := range [][2]bool{{false, false}, {true, false}, {true, true}} {
		item := flags.Items[i]
		if item.Seen == nil || item.Acknowledged == nil || *item.Seen != want[0] || *item.Acknowledged != want[1] {
			t.Fatalf("outbox item %d lost explicit receipt flags", i)
		}
	}
	unread := outbox(t, f, f.sender, "?unread=true")
	pending := outbox(t, f, f.sender, "?unacknowledged=true&newest=true")
	if len(unread.Items) != 1 || unread.Items[0].ID != first.ID || len(pending.Items) != 2 || pending.Items[0].ID != seen.ID || pending.Items[1].ID != first.ID {
		t.Fatal("outgoing receipt filters select the wrong state")
	}
	for _, pair := range []struct {
		id                 string
		seen, acknowledged bool
	}{{first.ID, false, false}, {seen.ID, true, false}, {handled.ID, true, true}} {
		value := delivery(t, f, pair.id)
		if len(value) != 5 || value["id"] != pair.id || value["sender_worker_id"] != f.sender || value["recipient_worker_id"] != f.recipient || value["seen"] != pair.seen || value["acknowledged"] != pair.acknowledged {
			t.Fatal("selected receipt must be compact and complete", value)
		}
	}
	after := f.request(http.MethodGet, f.path(f.a, "inbox/"+f.sender), f.readonly, "", "", nil)
	if after.Code != http.StatusOK {
		t.Fatalf("inbox read after outbox discovery = HTTP %d, want %d", after.Code, http.StatusOK)
	}
	if after.Body.String() != incoming.Body.String() || f.eventCount(f.a) != events || f.providerCalls != 2 {
		t.Fatal("outgoing reads changed incoming wire output, events or providers")
	}
	for _, fixture := range []struct {
		id                 string
		seen, acknowledged bool
		revision           int
	}{{first.ID, false, false, 1}, {seen.ID, true, false, 2}, {handled.ID, true, true, 2}} {
		var seen, acknowledged bool
		var revision int
		err := f.store.DB().QueryRow(`SELECT seen,acknowledged,revision FROM inbox_recipient_state WHERE project_id=? AND message_id=? AND worker_id=?`, f.a, fixture.id, f.recipient).Scan(&seen, &acknowledged, &revision)
		if err != nil || seen != fixture.seen || acknowledged != fixture.acknowledged || revision != fixture.revision {
			t.Fatalf("outgoing reads changed the recipient receipt: %v", err)
		}
	}
	// Recipient writes remain explicit. A sender cannot acknowledge its handoff.
	errorCode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+first.ID+"/ack"), f.clientA, f.sender, "sender-ack-refused", struct{}{}), http.StatusForbidden, "forbidden")
	f.transition(f.a, f.clientA, f.recipient, first.ID, "ack", "")
	if value := delivery(t, f, first.ID); value["seen"] != true || value["acknowledged"] != true {
		t.Fatal("selected delivery did not observe later recipient handling")
	}
	// Durable discovery survives restart without retaining the send receipt in a client.
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if page := outbox(t, f, f.sender, ""); len(page.Items) != 3 || !page.Items[0].Acknowledged {
		t.Fatal("outgoing discovery or handling state was lost on reopen")
	}
}

func TestOutboxContinuationIsBoundToSenderDirectionFiltersAndPrincipal(t *testing.T) {
	f := setup(t)
	first := f.send(f.a, f.clientA, f.sender, f.recipient, "first", "", "")
	second := f.send(f.a, f.clientA, f.sender, f.recipient, "second", "", "")
	third := f.send(f.a, f.clientA, f.sender, f.recipient, "third", "", "")
	f.send(f.a, f.clientA, f.recipient, f.sender, "incoming one", "", "")
	f.send(f.a, f.clientA, f.recipient, f.sender, "incoming two", "", "")
	oldest := outbox(t, f, f.sender, "?limit=1")
	if len(oldest.Items) != 1 || oldest.Items[0].ID != first.ID || !oldest.HasMore {
		t.Fatal(oldest)
	}
	newest := outbox(t, f, f.sender, "?limit=1&newest=true&unacknowledged=true")
	if len(newest.Items) != 1 || newest.Items[0].ID != third.ID || !newest.HasMore {
		t.Fatal(newest)
	}
	f.send(f.a, f.clientA, f.sender, f.recipient, "arrived later", "", "")
	next := outbox(t, f, f.sender, "?limit=1&newest=true&unacknowledged=true&cursor="+url.QueryEscape(newest.Cursor))
	if len(next.Items) != 1 || next.Items[0].ID != second.ID || !next.HasMore {
		t.Fatal(next)
	}
	last := outbox(t, f, f.sender, "?limit=1&newest=true&unacknowledged=true&cursor="+url.QueryEscape(next.Cursor))
	if len(last.Items) != 1 || last.Items[0].ID != first.ID || last.HasMore || last.Cursor != "" {
		t.Fatal(last)
	}
	incoming := f.inbox(f.a, f.readonly, f.sender, "?limit=1")
	for _, path := range []string{
		f.path(f.a, "inbox/"+f.sender) + "?cursor=" + url.QueryEscape(oldest.Cursor),
		f.path(f.a, "outbox/"+f.sender) + "?cursor=" + url.QueryEscape(incoming.Cursor),
		f.path(f.a, "outbox/"+f.recipient) + "?cursor=" + url.QueryEscape(oldest.Cursor),
		f.path(f.a, "outbox/"+f.sender) + "?newest=true&cursor=" + url.QueryEscape(oldest.Cursor),
		f.path(f.a, "outbox/"+f.sender) + "?unread=true&cursor=" + url.QueryEscape(oldest.Cursor),
		f.path(f.a, "outbox/"+f.sender) + "?unacknowledged=true&cursor=" + url.QueryEscape(oldest.Cursor),
	} {
		decode(t, f.request(http.MethodGet, path, f.readonly, "", "", nil), http.StatusBadRequest, nil)
	}
	decode(t, f.request(http.MethodGet, f.path(f.a, "outbox/"+f.sender)+"?cursor="+url.QueryEscape(oldest.Cursor), f.clientA, "", "", nil), http.StatusBadRequest, nil)
	decode(t, f.request(http.MethodGet, f.path(f.b, "outbox/"+f.bSender)+"?cursor="+url.QueryEscape(oldest.Cursor), f.clientB, "", "", nil), http.StatusBadRequest, nil)
	// Vary only the signed project, leaving the authenticated principal,
	// sender filter, ordering and continuation unchanged.
	request := httptest.NewRequest(http.MethodGet, f.path(f.a, "outbox/"+f.sender), nil)
	request.SetPathValue("project_id", f.a)
	request.Header.Set("Authorization", "Bearer "+f.readonly)
	scope, err := f.store.Scope(request, "read")
	if err != nil {
		t.Fatal(err)
	}
	filter := "outbox:" + f.sender + ":unread=false:unacknowledged=false"
	after, err := f.store.ParseCursor(scope, filter, oldest.Cursor)
	if err != nil || after == "" {
		t.Fatalf("get exact signed continuation: %v", err)
	}
	scope.ProjectID = f.b
	otherProject := f.store.Cursor(scope, filter, after)
	decode(t, f.request(http.MethodGet, f.path(f.a, "outbox/"+f.sender)+"?cursor="+url.QueryEscape(otherProject), f.readonly, "", "", nil), http.StatusBadRequest, nil)
}

func TestNewPreparedMessageRequiresBrowserWorkerIDsWithoutRenamingLegacy(t *testing.T) {
	f := setup(t)
	item := preparedMessage(f)
	item.SenderWorkerID, item.RecipientWorkerID = "sender_1", "receiver-2"
	if got, err := inbox.NormalizeNewPreparedMessage(item); err != nil || got != item {
		t.Fatalf("valid worker IDs changed: %+v %v", got, err)
	}
	for _, tc := range []struct {
		name, sender, recipient string
	}{
		{"legacy sender", "_sender", item.RecipientWorkerID},
		{"legacy recipient", item.SenderWorkerID, "_recipient"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := item
			legacy.SenderWorkerID, legacy.RecipientWorkerID = tc.sender, tc.recipient
			if got, err := inbox.NormalizePreparedMessage(legacy); err != nil || got != legacy {
				t.Fatalf("retained fact no longer normalizes exactly: %+v %v", got, err)
			}
			var fault *core.Error
			if _, err := inbox.NormalizeNewPreparedMessage(legacy); !errors.As(err, &fault) || fault.Code != "validation_failed" {
				t.Fatalf("new admission did not require explicit worker mapping: %v", err)
			}
		})
	}
}

func TestOutgoingReadAuthorizationAdmissionAndMissingReceiptRefusal(t *testing.T) {
	f := setup(t)
	sent := f.send(f.a, f.clientA, f.sender, f.recipient, "private handoff", "", "")
	for _, suffix := range []string{"outbox/" + f.sender, "messages/" + sent.ID + "/delivery"} {
		path := f.path(f.a, suffix)
		errorCode(t, f.request(http.MethodGet, path, "", "", "", nil), http.StatusUnauthorized, "unauthorized")
		errorCode(t, f.request(http.MethodGet, path, f.clientB, "", "", nil), http.StatusForbidden, "forbidden")
		errorCode(t, f.request(http.MethodGet, f.path(f.b, suffix), f.clientB, "", "", nil), http.StatusNotFound, "not_found")
		for _, query := range []string{"?unexpected=true", "?limit=1&limit=2"} {
			errorCode(t, f.request(http.MethodGet, path+query, f.readonly, "", "", nil), http.StatusBadRequest, "validation_failed")
		}
	}
	for _, query := range []string{"?limit=0", "?limit=101", "?unread=maybe", "?newest=true&newest=false", "?cursor=invalid"} {
		decode(t, f.request(http.MethodGet, f.path(f.a, "outbox/"+f.sender)+query, f.readonly, "", "", nil), http.StatusBadRequest, nil)
	}
	errorCode(t, f.request(http.MethodGet, f.path(f.a, "messages/missing/delivery"), f.readonly, "", "", nil), http.StatusNotFound, "not_found")
	// A missing recipient row must not disappear behind an inner join or become
	// a fabricated false receipt, including the unread/pending filtered views.
	if _, err := f.store.DB().Exec("DELETE FROM inbox_recipient_state WHERE project_id=? AND message_id=?", f.a, sent.ID); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"outbox/" + f.sender, "outbox/" + f.sender + "?unread=true", "outbox/" + f.sender + "?unacknowledged=true", "messages/" + sent.ID + "/delivery"} {
		errorCode(t, f.request(http.MethodGet, f.path(f.a, suffix), f.readonly, "", "", nil), http.StatusInternalServerError, "storage_unavailable")
	}
	for _, action := range []string{"seen", "ack"} {
		errorCode(t, f.request(http.MethodPost, f.path(f.a, "messages/"+sent.ID+"/"+action), f.clientA, f.recipient, "missing-receipt-"+action, map[string]any{}), http.StatusInternalServerError, "storage_unavailable")
	}
	decode(t, f.request(http.MethodDelete, f.path(f.a, "credentials/"+f.credentialA), f.admin, "", "outbox-revoke", nil), http.StatusOK, nil)
	errorCode(t, f.request(http.MethodGet, f.path(f.a, "outbox/"+f.sender), f.clientA, "", "", nil), http.StatusUnauthorized, "unauthorized")
}

func TestOutboxProjectedMigrationAndCursor(t *testing.T) {
	f := setup(t)
	// Seed through ordinary entry points with the exact predecessor layout.
	for _, ddl := range []string{
		"DROP INDEX inbox_recipient_unread_page", "DROP INDEX inbox_recipient_pending_page",
		"DROP INDEX inbox_recipient_worker_unread_page", "DROP INDEX inbox_recipient_worker_pending_page",
		"DROP INDEX inbox_conversation_roots",
		"DROP INDEX inbox_recipient_worker_page", "DROP TRIGGER inbox_outbox_receipt_insert", "DROP TRIGGER inbox_outbox_receipt_update", "DROP TRIGGER inbox_outbox_receipt_delete",
		"DROP INDEX inbox_sender_unread_page", "DROP INDEX inbox_sender_unacknowledged_page", "ALTER TABLE inbox_messages DROP COLUMN outbox_state",
		`DELETE FROM metadata WHERE key='` + inbox.NativeWorkerHandlingCutoverKey + `'`,
		"UPDATE metadata SET value='3' WHERE key='schema:inbox'",
	} {
		if _, err := f.store.DB().Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	first := f.send(f.a, f.clientA, f.sender, f.recipient, "first pending", "", "")
	finished := f.send(f.a, f.clientA, f.sender, f.recipient, "handled", "", "")
	f.transition(f.a, f.clientA, f.recipient, finished.ID, "ack", "")
	last := f.send(f.a, f.clientA, f.sender, f.recipient, "remaining pending", "", "")
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 3); err != nil {
		t.Fatal("exact predecessor", err)
	}
	path := f.path(f.a, "outbox/"+f.sender)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.SetPathValue("project_id", f.a)
	req.Header.Set("Authorization", "Bearer "+f.readonly)
	scope, err := f.store.Scope(req, "read")
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	if err := f.store.DB().QueryRow(`SELECT m.sequence FROM inbox_messages m LEFT JOIN inbox_recipient_state s ON s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=m.recipient_worker_id WHERE m.project_id=? AND m.sender_worker_id=? AND m.origin_kind='worker' AND COALESCE(s.acknowledged,0)=0 ORDER BY m.sequence ASC LIMIT 1`, f.a, f.sender).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	cursor := f.store.Cursor(scope, "outbox:"+f.sender+":unread=false:unacknowledged=true", strconv.FormatInt(seq, 10))
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	var version int
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:inbox'`).Scan(&version); err != nil || version != inbox.NativeWorkerHandlingSchemaVersion {
		t.Fatalf("migrated inbox stamp=%d, err=%v", version, err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), version); err != nil {
		t.Fatal("migrated snapshot", err)
	}
	for _, spec := range []struct {
		unread, pending bool
		index           string
	}{
		{true, false, "inbox_sender_unread_page"},
		{false, true, "inbox_sender_unacknowledged_page"},
	} {
		for _, order := range []struct{ op, direction string }{{">", "ASC"}, {"<", "DESC"}} {
			query, args := inbox.OutboxPageSQLForTest(t.Context(), f.a, f.sender, spec.unread, spec.pending, order.op == "<", 1, seq)
			rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			if err != nil {
				t.Fatal(err)
			}
			var plan string
			var sequenceSeek bool
			for rows.Next() {
				var id, parent, spare int
				var detail string
				if err = rows.Scan(&id, &parent, &spare, &detail); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				plan += detail + "\n"
				if strings.HasPrefix(detail, "SEARCH m ") && strings.Contains(detail, "USING INDEX "+spec.index+" (") &&
					strings.Contains(detail, "project_id=?") && strings.Contains(detail, "sender_worker_id=?") &&
					strings.Contains(detail, "sequence"+order.op+"?") {
					sequenceSeek = true
				}
			}
			if err = rows.Err(); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if err = rows.Close(); err != nil {
				t.Fatal(err)
			}
			if !sequenceSeek || strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("filtered %s plan does not seek the sparse %s index: %s", order.direction, spec.index, plan)
			}
		}
	}

	page := outbox(t, f, f.sender, "?limit=1&unacknowledged=true&cursor="+url.QueryEscape(cursor))
	if len(page.Items) != 1 || page.Items[0].ID != last.ID || page.HasMore {
		t.Fatal(page)
	}
	for _, msg := range []string{first.ID, last.ID} {
		f.transition(f.a, f.clientA, f.recipient, msg, "ack", "")
	}
	page = outbox(t, f, f.sender, "?limit=1&unacknowledged=true")
	if len(page.Items) != 0 || page.HasMore {
		t.Fatal(page)
	}
	if _, err := f.store.DB().Exec("DELETE FROM inbox_recipient_state WHERE project_id=? AND message_id=?", f.a, finished.ID); err != nil {
		t.Fatal(err)
	}
	for _, filter := range []string{"unread=true", "unacknowledged=true"} {
		errorCode(t, f.request(http.MethodGet, path+"?"+filter, f.readonly, "", "", nil), http.StatusInternalServerError, "storage_unavailable")
	}
}

func TestOutboxStartupRejectsHiddenPendingProjection(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	pending := f.send(f.a, f.clientA, f.sender, f.recipient, "pending", "", "")
	if _, err := f.store.DB().ExecContext(ctx, "UPDATE inbox_messages SET outbox_state=3 WHERE project_id=? AND id=?", f.a, pending.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(ctx, f.store); err == nil {
		t.Fatal("current-version startup accepted a stale projection hiding a pending message")
	}
	if _, err := f.store.DB().ExecContext(ctx, "UPDATE inbox_messages SET outbox_state=1 WHERE project_id=? AND id=?", f.a, pending.ID); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal("valid projection was rejected:", err)
	}
}

func TestMessageReadPreservesFullBodyAndReceiptState(t *testing.T) {
	f := setup(t)
	root := f.send(f.a, f.clientA, f.sender, f.recipient, "root", "", "")
	body := "\n  ## Selected reply\n" + strings.Repeat("é", 7000) + "\n  "
	reply := f.send(f.a, f.clientA, f.recipient, f.sender, body, root.ID, "")
	events := f.eventCount(f.a)
	for _, worker := range []string{"", f.sender, f.recipient} {
		// Match the ordinary full conversation message shape, without receipt fields.
		var fields map[string]any
		w := f.request("GET", f.path(f.a, "messages/"+reply.ID), f.readonly, worker, "", nil)
		decode(t, w, http.StatusOK, &fields)
		createdAt, ok := fields["created_at"].(string)
		if len(fields) != 7 || fields["id"] != reply.ID || fields["conversation_id"] != root.ConversationID || fields["sender_worker_id"] != f.recipient || fields["recipient_worker_id"] != f.sender || fields["reply_to_message_id"] != root.ID || fields["body"] != body || !ok || createdAt == "" {
			t.Fatalf("incorrect selected message shape: keys=%d", len(fields))
		}
	}
	var seen, acknowledged bool
	var revision int
	if err := f.store.DB().QueryRow("SELECT seen,acknowledged,revision FROM inbox_recipient_state WHERE project_id=? AND message_id=?", f.a, reply.ID).Scan(&seen, &acknowledged, &revision); err != nil {
		t.Fatal(err)
	}
	if seen || acknowledged || revision != 1 || f.eventCount(f.a) != events || f.providerCalls != 2 {
		t.Fatal("read changed receipt state, events or provider work")
	}
	var rootFields map[string]any
	decode(t, f.request("GET", f.path(f.a, "messages/"+root.ID), f.readonly, "", "", nil), http.StatusOK, &rootFields)
	if _, ok := rootFields["reply_to_message_id"]; ok || len(rootFields) != 6 {
		t.Fatal("root message must retain existing optional reply field semantics")
	}
}

func TestDeliveryAndTransitionAgreeOnReceiptRevision(t *testing.T) {
	f := setup(t)
	sent := f.send(f.a, f.clientA, f.sender, f.recipient, "receipt fixture", "", "")
	path := f.path(f.a, "messages/"+sent.ID)
	decode(t, f.request(http.MethodGet, path+"/delivery", f.readonly, "", "", nil), http.StatusOK, nil)
	checkInvalidPages := func() {
		t.Helper()
		for _, filter := range []string{"?unread=true", "?unacknowledged=true"} {
			errorCode(t, f.request(http.MethodGet, f.path(f.a, "inbox/"+f.recipient)+filter, f.clientA, f.recipient, "", nil), http.StatusInternalServerError, "storage_unavailable")
			errorCode(t, f.request(http.MethodGet, f.path(f.a, "outbox/"+f.sender)+filter, f.clientA, f.sender, "", nil), http.StatusInternalServerError, "storage_unavailable")
		}
	}
	// A locally damaged unread receipt cannot already have advanced a revision.
	if _, err := f.store.DB().Exec(`UPDATE inbox_recipient_state SET revision=2 WHERE project_id=? AND message_id=?`, f.a, sent.ID); err != nil {
		t.Fatal(err)
	}
	errorCode(t, f.request(http.MethodGet, path+"/delivery", f.readonly, "", "", nil), http.StatusInternalServerError, "storage_unavailable")
	errorCode(t, f.request(http.MethodPost, path+"/seen", f.clientA, f.recipient, "damaged-receipt", map[string]any{}), http.StatusInternalServerError, "storage_unavailable")
	checkInvalidPages()
	if _, err := f.store.DB().Exec(`UPDATE inbox_recipient_state SET revision=? WHERE project_id=? AND message_id=?`, []byte("1"), f.a, sent.ID); err != nil {
		t.Fatal(err)
	}
	errorCode(t, f.request(http.MethodGet, path+"/delivery", f.readonly, "", "", nil), http.StatusInternalServerError, "storage_unavailable")
	errorCode(t, f.request(http.MethodPost, path+"/seen", f.clientA, f.recipient, "damaged-receipt-type", map[string]any{}), http.StatusInternalServerError, "storage_unavailable")
	checkInvalidPages()
}

func TestInboxStartupRequiresCanonicalConversationRootIndex(t *testing.T) {
	f := setup(t)
	if err := inbox.EnsureSchema(t.Context(), f.store); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DB().Exec(`DROP INDEX inbox_conversation_roots`); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(t.Context(), f.store); err == nil {
		t.Fatal("stamped inbox without its root index was accepted")
	}
}

func TestInboxStartupClassifiesOversizedIndexDefinition(t *testing.T) {
	f := setup(t)
	ddl := `DROP INDEX inbox_recipient_unread_page; CREATE INDEX inbox_recipient_unread_page ON inbox_messages(` +
		strings.Repeat(" ", 17000) + `project_id,recipient_worker_id,sequence) WHERE outbox_state<2`
	if _, err := f.store.DB().Exec(ddl); err != nil {
		t.Fatal(err)
	}
	err := inbox.EnsureSchema(t.Context(), f.store)
	var failure *core.Error
	if !errors.As(err, &failure) || failure.Code != "schema_invalid" {
		t.Fatalf("oversized index definition did not get the schema error: %v", err)
	}
}

func TestMessageReadScopesAndAdmission(t *testing.T) {
	f := setup(t)
	sent := f.send(f.a, f.clientA, f.sender, f.recipient, "selected", "", "")
	path := f.path(f.a, "messages/"+sent.ID)
	errorCode(t, f.request("GET", path, "", "", "", nil), http.StatusUnauthorized, "unauthorized")
	errorCode(t, f.request("GET", path, f.clientB, "", "", nil), http.StatusForbidden, "forbidden")
	errorCode(t, f.request("GET", f.path(f.b, "messages/"+sent.ID), f.clientB, "", "", nil), http.StatusNotFound, "not_found")
	errorCode(t, f.request("GET", f.path(f.a, "messages/missing"), f.readonly, "", "", nil), http.StatusNotFound, "not_found")
	errorCode(t, f.request("GET", path+"?limit=1", f.readonly, "", "", nil), http.StatusBadRequest, "validation_failed")
	errorCode(t, f.request("GET", path+"?cursor=unused", f.readonly, "", "", nil), http.StatusBadRequest, "validation_failed")
	decode(t, f.request("DELETE", f.path(f.a, "credentials/"+f.credentialA), f.admin, "", "revoke-message-reader", nil), http.StatusOK, nil)
	errorCode(t, f.request("GET", path, f.clientA, "", "", nil), http.StatusUnauthorized, "unauthorized")
}

func TestMessageReadRetainsValidHistoricalTimestampAndRejectsMalformedTimestamp(t *testing.T) {
	f := setup(t)
	sent := f.send(f.a, f.clientA, f.sender, f.recipient, "selected", "", "")
	path := f.path(f.a, "messages/"+sent.ID)
	changeTime := func(value string) {
		t.Helper()
		if _, err := f.store.DB().Exec("UPDATE inbox_messages SET created_at=? WHERE project_id=? AND id=?", value, f.a, sent.ID); err != nil {
			t.Fatal(err)
		}
	}
	const original = "2024-02-03T04:05:06.123456789123+13:00"
	changeTime(original)
	var selected struct {
		CreatedAt string `json:"created_at"`
	}
	decode(t, f.request(http.MethodGet, path, f.readonly, "", "", nil), http.StatusOK, &selected)
	if selected.CreatedAt != original {
		t.Fatalf("timestamp got %q, want original %q", selected.CreatedAt, original)
	}
	changeTime("yesterday")
	errorCode(t, f.request(http.MethodGet, path, f.readonly, "", "", nil), http.StatusInternalServerError, "storage_unavailable")
}

// An opted-in Controller notice is selected as its conversation's root without
// consuming its delivery state.
func TestSelectedControllerNoticeKeepsConversationRootAndDelivery(t *testing.T) {
	f := setup(t)
	const body = "completed synthetic task"
	id := controllerNotice(t, f, "selected-controller-root", f.recipient, body)
	path := f.path(f.a, "messages/"+id)
	errorCode(t, controllerRead(t, f, path, false), http.StatusNotFound, "not_found")
	var selected struct {
		ID             string `json:"id"`
		ConversationID string `json:"conversation_id"`
		OriginKind     string `json:"origin_kind"`
		Body           string `json:"body"`
	}
	decode(t, controllerRead(t, f, path, true), http.StatusOK, &selected)
	if selected.ID != id || selected.OriginKind != "controller" || selected.Body != body {
		t.Fatal("opted-in selected notice lost its identity, origin or body")
	}
	var conversation struct {
		RootMessageID string `json:"root_message_id"`
	}
	decode(t, controllerRead(t, f, f.path(f.a, "conversations/"+selected.ConversationID), true), http.StatusOK, &conversation)
	if conversation.RootMessageID != id {
		t.Fatal("selected notice and conversation disagree on root identity")
	}
	var delivery struct {
		Seen         *bool `json:"seen"`
		Acknowledged *bool `json:"acknowledged"`
	}
	decode(t, controllerRead(t, f, path+"/delivery", true), http.StatusOK, &delivery)
	if delivery.Seen == nil || delivery.Acknowledged == nil || *delivery.Seen || *delivery.Acknowledged {
		t.Fatal("selected notice read consumed delivery state")
	}
	var seen, acknowledged bool
	var revision int64
	if err := f.store.DB().QueryRow(`SELECT seen,acknowledged,revision FROM inbox_recipient_state WHERE project_id=? AND message_id=? AND worker_id=?`, f.a, id, f.recipient).Scan(&seen, &acknowledged, &revision); err != nil || seen || acknowledged || revision != 1 {
		t.Fatalf("delivery read changed stored receipt: seen=%t acknowledged=%t revision=%d err=%v", seen, acknowledged, revision, err)
	}
}

func TestNewestPendingInboxKeepsSeenWorkAndScopedContinuation(t *testing.T) {
	f := setup(t)
	first := f.send(f.a, f.clientA, f.sender, f.recipient, "old pending", "", "")
	second := f.send(f.a, f.clientA, f.sender, f.recipient, "seen pending", "", "")
	f.transition(f.a, f.clientA, f.recipient, second.ID, "seen", "")
	handled := f.send(f.a, f.clientA, f.sender, f.recipient, "handled", "", "")
	f.transition(f.a, f.clientA, f.recipient, handled.ID, "ack", "")
	third := f.send(f.a, f.clientA, f.sender, f.recipient, "new pending", "", "")
	f.send(f.b, f.clientB, f.bSender, f.bRecipient, "foreign", "", "")
	before := f.eventCount(f.a)
	query := "?newest=true&unacknowledged=true&limit=1"
	page1 := f.inbox(f.a, f.clientA, f.recipient, query)
	if len(page1.Items) != 1 || page1.Items[0].ID != third.ID || !page1.HasMore {
		t.Fatal("newest pending selection failed")
	}
	if f.eventCount(f.a) != before {
		t.Fatal("listing changed durable state")
	}
	// An arrival after the first page belongs to a fresh read/event feed, not an
	// overlapping or reversed continuation through older pending work.
	base := f.path(f.a, "inbox/"+f.recipient)
	var initial snapshotResponse
	decode(t, f.request(http.MethodGet, base+"/snapshot"+query, f.clientA, f.recipient, "", nil), http.StatusOK, &initial)
	if initial.Inbox.Cursor == "" || len(initial.Inbox.Items) != 1 || initial.Inbox.Items[0].ID != third.ID {
		t.Fatalf("expected first snapshot with inbox continuation: %+v", initial)
	}
	later := f.send(f.a, f.clientA, f.sender, f.recipient, "later arrival", "", "")
	eventPath := f.path(f.a, "message-events") + "?cursor="
	var replay struct{ Items []core.Event }
	decode(t, f.request(http.MethodGet, eventPath+url.QueryEscape(initial.EventCursor), f.clientA, f.recipient, "", nil), http.StatusOK, &replay)
	if len(replay.Items) != 1 || replay.Items[0].Type != "message.sent" || replay.Items[0].ResourceID != later.ID {
		t.Fatalf("first snapshot cursor did not replay only the later arrival: %+v", replay)
	}
	decode(t, f.request(http.MethodGet, eventPath+url.QueryEscape(initial.Inbox.Cursor), f.clientA, f.recipient, "", nil), http.StatusBadRequest, nil)
	page2 := f.inbox(f.a, f.clientA, f.recipient, query+"&cursor="+url.QueryEscape(page1.Cursor))
	if len(page2.Items) != 1 || page2.Items[0].ID != second.ID || !page2.Items[0].Seen || page2.Items[0].Acknowledged || !page2.HasMore {
		t.Fatal("seen-but-unhandled work lost from continuation")
	}
	page3 := f.inbox(f.a, f.clientA, f.recipient, query+"&cursor="+url.QueryEscape(page2.Cursor))
	if len(page3.Items) != 1 || page3.Items[0].ID != first.ID || page3.HasMore {
		t.Fatal("oldest pending work lost")
	}
	for _, suffix := range []string{
		"?unacknowledged=true&cursor=" + url.QueryEscape(page1.Cursor),
		"?newest=false&unacknowledged=true&cursor=" + url.QueryEscape(page1.Cursor),
		"?newest=true&cursor=" + url.QueryEscape(page1.Cursor),
		"?newest=recent", "?newest=true&newest=true",
	} {
		decode(t, f.request(http.MethodGet, base+suffix, f.clientA, "", "", nil), 400, nil)
	}
	// Default ordering and existing cursors retain their meaning.
	oldest := f.inbox(f.a, f.clientA, f.recipient, "?unacknowledged=true&limit=1")
	if len(oldest.Items) != 1 || oldest.Items[0].ID != first.ID {
		t.Fatal("default ordering changed")
	}
	// Generate a token with the exact pre-newest filter and the first row's
	// sequence, then let the public handler verify the original signed token.
	var principal string
	if err := f.store.DB().QueryRow(`SELECT principal_id FROM credentials WHERE id=?`, f.credentialA).Scan(&principal); err != nil {
		t.Fatal(err)
	}
	var sequence int64
	if err := f.store.DB().QueryRow(`SELECT sequence FROM inbox_messages WHERE project_id=? AND id=?`, f.a, first.ID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	legacy := f.store.Cursor(core.Scope{ProjectID: f.a, PrincipalID: principal}, "inbox:"+f.recipient+":unread=false:unacknowledged=true", strconv.FormatInt(sequence, 10))
	next := f.inbox(f.a, f.clientA, f.recipient, "?unacknowledged=true&limit=1&cursor="+url.QueryEscape(legacy))
	if len(next.Items) != 1 || next.Items[0].ID != second.ID || !next.HasMore {
		t.Fatalf("legacy cursor returned wrong continuation: %+v", next)
	}

	var snapshot snapshotResponse
	decode(t, f.request(http.MethodGet, base+"/snapshot"+query+"&cursor="+url.QueryEscape(page1.Cursor), f.clientA, f.recipient, "", nil), 200, &snapshot)
	if snapshot.EventCursor == "" || len(snapshot.Inbox.Items) != 1 || snapshot.Inbox.Items[0].ID != second.ID {
		t.Fatal("snapshot cannot continue newest inbox with an independent event watermark")
	}
	var fromContinuation struct{ Items []core.Event }
	decode(t, f.request(http.MethodGet, eventPath+url.QueryEscape(snapshot.EventCursor), f.clientA, f.recipient, "", nil), 200, &fromContinuation)
	if len(fromContinuation.Items) != 0 {
		t.Fatalf("continuation watermark did not skip the earlier arrival: %+v", fromContinuation)
	}
	replay.Items = nil
	decode(t, f.request(http.MethodGet, eventPath+url.QueryEscape(initial.EventCursor), f.clientA, f.recipient, "", nil), 200, &replay)
	if len(replay.Items) != 1 || replay.Items[0].ResourceID != later.ID {
		t.Fatalf("continuation changed the original snapshot watermark: %+v", replay)
	}

}

func TestWorkerOnlyInboxMigrationUsesPartialSequenceSeek(t *testing.T) {
	f := setup(t)
	oldest := f.send(f.a, f.clientA, f.sender, f.recipient, "ordinary worker message", "", "")
	f.send(f.a, f.clientA, f.sender, f.recipient, "another ordinary worker message", "", "")
	if _, err := f.store.DB().Exec("DROP INDEX inbox_recipient_unread_page; DROP INDEX inbox_recipient_pending_page; DROP INDEX inbox_recipient_worker_unread_page; DROP INDEX inbox_recipient_worker_pending_page; DROP INDEX inbox_recipient_worker_page; DELETE FROM metadata WHERE key='" + inbox.NativeWorkerHandlingCutoverKey + "'; UPDATE metadata SET value='5' WHERE key='schema:inbox'"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	var version int
	if err := f.store.DB().QueryRow(`SELECT value FROM metadata WHERE key='schema:inbox'`).Scan(&version); err != nil || version != inbox.NativeWorkerHandlingSchemaVersion {
		t.Fatalf("index-only migration stamp=%d, err=%v", version, err)
	}
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), version); err != nil {
		t.Fatal("index-only v5 migration", err)
	}
	var sequence int64
	if err := f.store.DB().QueryRow("SELECT sequence FROM inbox_messages WHERE project_id=? AND id=?", f.a, oldest.ID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	for _, newest := range []bool{false, true} {
		query, args := inbox.InboxPageSQLForTest(t.Context(), f.a, f.recipient, newest, 1, sequence)
		rows, err := f.store.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var seek bool
		for rows.Next() {
			var a, b, c int
			var detail string
			if err := rows.Scan(&a, &b, &c, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if strings.HasPrefix(detail, "SEARCH m ") && strings.Contains(detail, "USING INDEX inbox_recipient_worker_page") &&
				strings.Contains(detail, "project_id=?") && strings.Contains(detail, "recipient_worker_id=?") && strings.Contains(detail, "sequence") {
				seek = true
			}
			if strings.Contains(detail, "TEMP B-TREE") {
				rows.Close()
				t.Fatal("worker-only inbox required a temporary sort", detail)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil || !seek {
			t.Fatal("worker-only inbox did not seek its partial sequence index", newest, err)
		}
	}
	page := f.inbox(f.a, f.clientA, f.recipient, "?limit=1")
	if len(page.Items) != 1 || page.Items[0].ID != oldest.ID || !page.HasMore {
		t.Fatal("index migration changed worker-only message order")
	}
}

func TestInboxPendingNewestSkipsAcknowledgedHistory(t *testing.T) {
	f := setup(t)
	oldest := f.send(f.a, f.clientA, f.sender, f.recipient, "first pending", "", "")
	second := f.send(f.a, f.clientA, f.sender, f.recipient, "second pending", "", "")
	err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		item := preparedMessage(f)
		item.SeenAt, item.AcknowledgedAt = item.CreatedAt, item.CreatedAt
		for n := 0; n < 120; n++ {
			key := strconv.Itoa(n)
			if err := inbox.InsertPreparedMessage(t.Context(), tx, f.a, "history-"+key, "thread-"+key, "", item); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		allOrigins, unread bool
		index              string
	}{
		{false, false, "inbox_recipient_worker_pending_page"},
		{false, true, "inbox_recipient_worker_unread_page"},
		{true, false, "inbox_recipient_pending_page"},
		{true, true, "inbox_recipient_unread_page"},
	} {
		ctx := core.WithControllerInbox(t.Context(), check.allOrigins)
		query, args := inbox.FilteredInboxPageSQLForTest(ctx, f.a, f.recipient, check.unread, true, true, 1, 10000)
		rows, err := f.store.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		err = rows.Err()
		rows.Close()
		plan := strings.Join(details, " ")
		if err != nil || !strings.Contains(plan, "USING INDEX "+check.index+" (project_id=? AND recipient_worker_id=? AND sequence<?)") || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("filtered page lacked a bounded seek: %s (%v)", plan, err)
		}
	}
	path := "?unacknowledged=true&newest=true&limit=1"
	first := f.inbox(f.a, f.clientA, f.recipient, path)
	if len(first.Items) != 1 || first.Items[0].ID != second.ID || !first.HasMore || first.Cursor == "" {
		t.Fatal(first)
	}
	last := f.inbox(f.a, f.clientA, f.recipient, path+"&cursor="+url.QueryEscape(first.Cursor))
	if len(last.Items) != 1 || last.Items[0].ID != oldest.ID || last.HasMore {
		t.Fatal(last)
	}
	if _, err := f.store.DB().Exec(`DELETE FROM inbox_recipient_state WHERE project_id=? AND message_id=?`, f.a, second.ID); err != nil {
		t.Fatal(err)
	}
	response := f.request("GET", f.path(f.a, "inbox/"+f.recipient)+path, f.clientA, f.recipient, "", nil)
	if response.Code < 500 || !strings.Contains(response.Body.String(), "storage_unavailable") {
		t.Fatal("missing recipient receipt disappeared from a filtered page", response.Code)
	}
}

func preparedMessage(f *fixture) inbox.PreparedMessage {
	return inbox.PreparedMessage{SourceKey: " original source 雪 ", SenderWorkerID: f.sender, RecipientWorkerID: f.recipient, Body: "  Original <literal> body 雪\n\twith spaces  ", CreatedAt: "2024-02-03T04:05:06.123456789+13:00"}
}
func preparedMessageTx(t *testing.T, f *fixture, fn func(*sql.Tx) error) error {
	t.Helper()
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type preparedCounts struct {
	conversations, messages, recipientStates, events, receipts int
}

func preparedMessageCounts(t *testing.T, f *fixture) preparedCounts {
	t.Helper()
	return preparedMessageCountsOn(t, f.store.DB())
}

func preparedMessageCountsOn(t *testing.T, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) preparedCounts {
	t.Helper()
	var n preparedCounts
	for table, count := range map[string]*int{
		"inbox_conversations":   &n.conversations,
		"inbox_messages":        &n.messages,
		"inbox_recipient_state": &n.recipientStates,
		"events":                &n.events,
		"receipts":              &n.receipts,
	} {
		if err := q.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table).Scan(count); err != nil {
			t.Fatal(err)
		}
	}
	return n
}
func preparedMessageValidate(t *testing.T, f *fixture, id, conversation, reply string, item inbox.PreparedMessage) {
	t.Helper()
	if err := inbox.ValidatePreparedMessageSnapshot(t.Context(), f.store.DB(), f.a, id, conversation, reply, item); err != nil {
		t.Fatal("prepared snapshot invalid", err)
	}
}

func TestPreparedMessageNormalizationPreservesTextAndTimes(t *testing.T) {
	original := inbox.PreparedMessage{SourceKey: " literal source 雪 ", ReplyToSourceKey: " parent ", SenderWorkerID: "sender", RecipientWorkerID: "recipient", Body: "  Body 雪 <literal>\n\t  ", CreatedAt: "2024-02-03T04:05:06.123456789+13:00", SeenAt: "2024-02-02T15:05:06.123456789Z", AcknowledgedAt: "2024-02-03T04:05:06.123456789+13:00"}
	// Exact equal instants with distinct offsets are legitimate original facts.
	normalized, err := inbox.NormalizePreparedMessage(original)
	if err != nil || normalized != original {
		t.Fatal("rewrote historical bytes", err)
	}
	original.SourceKey = strings.Repeat("k", 200)
	original.ReplyToSourceKey = ""
	original.Body = strings.Repeat("雪", 5461) + "a"
	if len(original.Body) != inbox.MaxBodyBytes {
		t.Fatal("boundary fixture incorrect")
	}
	if _, err = inbox.NormalizePreparedMessage(original); err != nil {
		t.Fatal("exact byte limit refused", err)
	}
	encoded, err := json.Marshal(normalized)
	if err != nil || !strings.Contains(string(encoded), `"reply_to_source_key":" parent "`) {
		t.Fatal("source wire shape changed")
	}
	for name, change := range map[string]func(*inbox.PreparedMessage){
		"blank-key": func(i *inbox.PreparedMessage) { i.SourceKey = "\t " }, "key-bytes": func(i *inbox.PreparedMessage) { i.SourceKey = strings.Repeat("雪", 67) }, "key-unicode": func(i *inbox.PreparedMessage) { i.SourceKey = string([]byte{0xff}) }, "self-reply": func(i *inbox.PreparedMessage) { i.ReplyToSourceKey = i.SourceKey }, "reply-key": func(i *inbox.PreparedMessage) { i.ReplyToSourceKey = "  " }, "missing-sender": func(i *inbox.PreparedMessage) { i.SenderWorkerID = "" }, "invalid-recipient": func(i *inbox.PreparedMessage) { i.RecipientWorkerID = " padded " }, "body-bytes": func(i *inbox.PreparedMessage) { i.Body += "b" }, "body-unicode": func(i *inbox.PreparedMessage) { i.Body = string([]byte{0xff}) }, "blank-body": func(i *inbox.PreparedMessage) { i.Body = " \t\n" }, "missing-time": func(i *inbox.PreparedMessage) { i.CreatedAt = "" }, "bad-time": func(i *inbox.PreparedMessage) { i.CreatedAt = "yesterday" }, "seen-before-created": func(i *inbox.PreparedMessage) { i.SeenAt = "2024-02-02T15:05:05Z" }, "ack-without-seen": func(i *inbox.PreparedMessage) { i.SeenAt = ""; i.AcknowledgedAt = i.CreatedAt }, "ack-before-seen": func(i *inbox.PreparedMessage) {
			i.SeenAt = "2024-02-02T15:05:08Z"
			i.AcknowledgedAt = "2024-02-02T15:05:07Z"
		},
	} {
		t.Run(name, func(t *testing.T) {
			item := original
			change(&item)
			if _, err := inbox.NormalizePreparedMessage(item); err == nil {
				t.Fatal("invalid prepared message admitted")
			}
		})
	}
}
func TestPreparedMessageNativeReadsAndMonotoneReceipts(t *testing.T) {
	f := setup(t)
	root := preparedMessage(f)
	root.Body = strings.Repeat("雪", 180) + " <original>"
	reply := root
	reply.SourceKey = "reply-source"
	reply.ReplyToSourceKey = root.SourceKey
	reply.SenderWorkerID, reply.RecipientWorkerID = f.recipient, f.sender
	reply.CreatedAt = "2024-02-02T15:06:07.999999999Z"
	reply.SeenAt = "2024-02-03T04:07:08.999999999+13:00"
	acknowledged := root
	acknowledged.SourceKey = "handled-source"
	acknowledged.SeenAt = acknowledged.CreatedAt
	acknowledged.AcknowledgedAt = acknowledged.CreatedAt
	var eventsBefore, receiptsBefore int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events`).Scan(&eventsBefore); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM receipts`).Scan(&receiptsBefore); err != nil {
		t.Fatal(err)
	}
	err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		if err := inbox.InsertPreparedMessage(t.Context(), tx, f.a, "1", "imported-conversation", "", root); err != nil {
			return err
		}
		if err := inbox.InsertPreparedMessage(t.Context(), tx, f.a, "imported-reply", "imported-conversation", "1", reply); err != nil {
			return err
		}
		return inbox.InsertPreparedMessage(t.Context(), tx, f.a, "imported-handled", "handled-conversation", "", acknowledged)
	})
	if err != nil {
		t.Fatal(err)
	}
	var eventsAfter, receiptsAfter int
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM events`).Scan(&eventsAfter); err != nil {
		t.Fatal(err)
	}
	if err = f.store.DB().QueryRow(`SELECT count(*) FROM receipts`).Scan(&receiptsAfter); err != nil {
		t.Fatal(err)
	}
	if eventsAfter != eventsBefore || receiptsAfter != receiptsBefore {
		t.Fatal("historical import replayed send/handling or receipt")
	}
	// A valid short historical ID remains deliverable and can be backed up
	// even without a native message.sent event.
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 7); err != nil {
		t.Fatal("snapshot rejected an eventless imported message:", err)
	}
	var delivery map[string]any
	decode(t, f.request("GET", f.path(f.a, "messages/1/delivery"), f.clientA, f.recipient, "", nil), 200, &delivery)
	if delivery["id"] != "1" {
		t.Fatal("delivery changed the imported message ID")
	}
	var unread page
	decode(t, f.request("GET", f.path(f.a, "inbox/"+f.recipient)+"?unread=true", f.clientA, f.recipient, "", nil), 200, &unread)
	if len(unread.Items) != 1 || unread.Items[0].ID != "1" || !unread.Items[0].PreviewTruncated || unread.Items[0].Seen || unread.Items[0].Acknowledged {
		t.Fatal("pending import not discoverable through native inbox")
	}
	var conversation struct {
		Root  string `json:"root_message_id"`
		Items []struct {
			ID, Body string
			Created  string `json:"created_at"`
			Parent   string `json:"reply_to_message_id"`
		} `json:"items"`
	}
	decode(t, f.request("GET", f.path(f.a, "conversations/imported-conversation"), f.clientA, f.recipient, "", nil), 200, &conversation)
	if conversation.Root != "1" || len(conversation.Items) != 2 || conversation.Items[0].Body != root.Body || conversation.Items[0].Created != root.CreatedAt || conversation.Items[1].Parent != "1" || conversation.Items[1].Created != reply.CreatedAt {
		t.Fatal("native read lost literal body/time/graph")
	}
	preparedMessageValidate(t, f, "1", "imported-conversation", "", root)
	preparedMessageValidate(t, f, "imported-reply", "imported-conversation", "1", reply)
	preparedMessageValidate(t, f, "imported-handled", "handled-conversation", "", acknowledged)
	f.transition(f.a, f.clientA, f.recipient, "1", "seen", "")
	preparedMessageValidate(t, f, "1", "imported-conversation", "", root)
	f.transition(f.a, f.clientA, f.recipient, "1", "ack", "")
	preparedMessageValidate(t, f, "1", "imported-conversation", "", root)
	f.transition(f.a, f.clientA, f.sender, "imported-reply", "ack", "")
	preparedMessageValidate(t, f, "imported-reply", "imported-conversation", "1", reply)
	before := preparedMessageCounts(t, f)
	f.transition(f.a, f.clientA, f.recipient, "imported-handled", "ack", "")
	preparedMessageValidate(t, f, "imported-handled", "handled-conversation", "", acknowledged)
	before.receipts++
	if got := preparedMessageCounts(t, f); got != before {
		t.Fatalf("no-op acknowledgment must add one receipt and no other rows: got %+v, want %+v", got, before)
	}
	var revision int
	if err = f.store.DB().QueryRow(`SELECT revision FROM inbox_recipient_state WHERE message_id='imported-handled'`).Scan(&revision); err != nil || revision != 1 {
		t.Fatal("noop historical handling inflated revision", revision, err)
	}
	if f.providerCalls != 2 {
		t.Fatal("message leaf or reads called provider")
	}
}
func TestPreparedMessageRefusesParentAndMappingConflictsWithoutEffects(t *testing.T) {
	for _, mode := range []string{"missing-parent", "foreign-parent", "wrong-conversation", "third-participant", "self-parent", "unmapped-source-parent", "missing-recipient", "foreign-recipient", "duplicate-root", "cycle"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			root := preparedMessage(f)
			if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
				return inbox.InsertPreparedMessage(t.Context(), tx, f.a, "root", "conversation", "", root)
			}); err != nil {
				t.Fatal(err)
			}
			item := root
			item.SourceKey = "reply"
			item.ReplyToSourceKey = root.SourceKey
			message, conversation, parent := "reply", "conversation", "root"
			switch mode {
			case "missing-parent":
				parent = "missing"
			case "foreign-parent":
				parent = f.send(f.b, f.clientB, f.bSender, f.bRecipient, "foreign original", "", "").ID
			case "wrong-conversation":
				conversation = "different"
			case "third-participant":
				item.RecipientWorkerID = f.create(f.path(f.a, "workers"), map[string]any{"name": "Third participant"}, "")
			case "self-parent":
				parent = message
			case "unmapped-source-parent":
				item.ReplyToSourceKey = ""
			case "missing-recipient":
				item.RecipientWorkerID = "missing"
			case "foreign-recipient":
				item.RecipientWorkerID = f.bRecipient
			case "duplicate-root":
				item.ReplyToSourceKey = ""
				parent = ""
			case "cycle":
				if _, err := f.store.DB().Exec(`UPDATE inbox_messages SET reply_to_message_id=id WHERE id='root'`); err != nil {
					t.Fatal(err)
				}
			}
			before := preparedMessageCounts(t, f)
			err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
				return inbox.InsertPreparedMessage(t.Context(), tx, f.a, message, conversation, parent, item)
			})
			if err == nil || preparedMessageCounts(t, f) != before {
				t.Fatal("invalid import partially changed native records", err)
			}
		})
	}
}
func TestPreparedMessageCallerRollbackAndSnapshotCorruption(t *testing.T) {
	t.Run("recipient-write-failure", func(t *testing.T) {
		f := setup(t)
		before := preparedMessageCounts(t, f)
		if _, err := f.store.DB().Exec(`CREATE TRIGGER imported_receipt_fault BEFORE INSERT ON inbox_recipient_state BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`); err != nil {
			t.Fatal(err)
		}
		item := preparedMessage(f)
		err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
			err := inbox.InsertPreparedMessage(t.Context(), tx, f.a, "root", "conversation", "", item)
			if err == nil || !strings.Contains(err.Error(), "synthetic failure") {
				t.Fatalf("expected the injected recipient write failure, got %v", err)
			}
			var roots, conversations int
			if readErr := tx.QueryRow(`SELECT (SELECT count(*) FROM inbox_messages WHERE project_id=? AND id='root'),(SELECT count(*) FROM inbox_conversations WHERE project_id=? AND id='conversation')`, f.a, f.a).Scan(&roots, &conversations); readErr != nil || roots != 1 || conversations != 1 {
				t.Fatalf("pre-rollback writes: roots=%d conversations=%d err=%v", roots, conversations, readErr)
			}
			return err
		})
		if err == nil || before != preparedMessageCounts(t, f) {
			t.Fatal("failure was not caller-atomic", err)
		}
	})
	for _, mode := range []string{"body", "time", "parent", "root-pointer", "wrong-state-worker", "extra-state", "seen-regression", "ack-regression", "revision", "blob-body"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			item := preparedMessage(f)
			item.SeenAt = item.CreatedAt
			item.AcknowledgedAt = item.CreatedAt
			if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
				return inbox.InsertPreparedMessage(t.Context(), tx, f.a, "root", "conversation", "", item)
			}); err != nil {
				t.Fatal(err)
			}
			var query string
			var args []any
			switch mode {
			case "body":
				query = `UPDATE inbox_messages SET body='changed' WHERE id='root'`
			case "time":
				query = `UPDATE inbox_messages SET created_at='2025-01-01T00:00:00Z' WHERE id='root'`
			case "parent":
				query = `UPDATE inbox_messages SET reply_to_message_id=id WHERE id='root'`
			case "root-pointer":
				other := item
				other.SourceKey = "other"
				if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
					return inbox.InsertPreparedMessage(t.Context(), tx, f.a, "other", "other-conversation", "", other)
				}); err != nil {
					t.Fatal(err)
				}
				query = `UPDATE inbox_conversations SET root_message_id='other' WHERE id='conversation'`
			case "wrong-state-worker":
				query = `UPDATE inbox_recipient_state SET worker_id=? WHERE message_id='root'`
				args = []any{f.sender}
			case "extra-state":
				query = `INSERT INTO inbox_recipient_state(project_id,message_id,worker_id) VALUES(?,'root',?)`
				args = []any{f.a, f.sender}
			case "seen-regression":
				query = `UPDATE inbox_recipient_state SET acknowledged=0,seen=0 WHERE message_id='root'`
			case "ack-regression":
				query = `UPDATE inbox_recipient_state SET acknowledged=0 WHERE message_id='root'`
			case "revision":
				query = `UPDATE inbox_recipient_state SET revision=2 WHERE message_id='root'`
			case "blob-body":
				query = `UPDATE inbox_messages SET body=CAST(body AS BLOB) WHERE id='root'`
			}
			if _, err := f.store.DB().Exec(query, args...); err != nil {
				t.Fatal(err)
			}
			before := preparedMessageCounts(t, f)
			if err := inbox.ValidatePreparedMessageSnapshot(t.Context(), f.store.DB(), f.a, "root", "conversation", "", item); err == nil || preparedMessageCounts(t, f) != before {
				t.Fatal("corrupt retained import accepted or repaired", err)
			}
		})
	}
}
func TestPreparedMessageCancellationAndDirectAcknowledgment(t *testing.T) {
	f := setup(t)
	item := preparedMessage(f)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := preparedMessageCounts(t, f)
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	err = inbox.InsertPreparedMessage(ctx, tx, f.a, "canceled", "canceled-conversation", "", item)
	if pending := preparedMessageCountsOn(t, tx); pending != before {
		t.Fatalf("canceled import changed the caller transaction: before=%+v pending=%+v", before, pending)
	}
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err == nil || before != preparedMessageCounts(t, f) {
		t.Fatal("canceled import wrote rows", err)
	}
	if err = preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(t.Context(), tx, f.a, "direct-ack", "direct-conversation", "", item)
	}); err != nil {
		t.Fatal(err)
	}
	f.transition(f.a, f.clientA, f.recipient, "direct-ack", "ack", "")
	preparedMessageValidate(t, f, "direct-ack", "direct-conversation", "", item)
	var revision int
	if err = f.store.DB().QueryRow(`SELECT revision FROM inbox_recipient_state WHERE message_id='direct-ack'`).Scan(&revision); err != nil || revision != 2 {
		t.Fatal("direct ack native transition not preserved", err)
	}
	normalized, err := inbox.NormalizePreparedMessage(item)
	if err != nil || !reflect.DeepEqual(normalized, item) {
		t.Fatal("caller input altered", err)
	}
	if !time.Date(2024, 2, 3, 4, 5, 6, 123456789, time.FixedZone("source", 13*60*60)).Equal(func() time.Time { v, _ := time.Parse(time.RFC3339Nano, item.CreatedAt); return v }()) {
		t.Fatal("time fixture invalid")
	}
}

func TestPreparedMessageOrdersFullOriginalTimestampPrecision(t *testing.T) {
	const exact = "2024-02-03T04:05:06.1234567892+13:00"
	for _, tc := range []struct {
		name, seen, ack string
		valid           bool
	}{
		{"earlier seen", "2024-02-02T15:05:06.1234567891Z", "", false},
		{"ack after creation but before seen", "2024-02-02T15:05:06.1234567893Z", "2024-02-02T15:05:06.12345678925Z", false},
		{"equal offset and trailing zeros", "2024-02-02T15:05:06.123456789200Z", "2024-02-03T04:05:06.1234567892000+13:00", true},
		{"ordered in same nanosecond", "2024-02-02T15:05:06.12345678921Z", "2024-02-02T15:05:06.1234567893Z", true},
		{"later second", "2024-02-02T15:05:07Z", "2024-02-02T15:05:07.00000000001Z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := inbox.PreparedMessage{SourceKey: "ordinary-key", SenderWorkerID: "sender", RecipientWorkerID: "recipient", Body: "Original item", CreatedAt: exact, SeenAt: tc.seen, AcknowledgedAt: tc.ack}
			got, err := inbox.NormalizePreparedMessage(item)
			if (err == nil) != tc.valid || tc.valid && got != item {
				t.Fatalf("precision/retention: got %+v, err %v, want valid=%t", got, err, tc.valid)
			}
		})
	}
}

func TestPreparedMessagePreservesFractionAfterZeroInstant(t *testing.T) {
	f := setup(t)
	item := preparedMessage(f)
	item.CreatedAt = "0001-01-01T00:00:00.0000000001Z"
	item.SeenAt = "0001-01-01T00:00:00.0000000002Z"
	if err := preparedMessageTx(t, f, func(tx *sql.Tx) error {
		return inbox.InsertPreparedMessage(t.Context(), tx, f.a, "fraction-message", "fraction-conversation", "", item)
	}); err != nil {
		t.Fatal(err)
	}
	page := f.inbox(f.a, f.clientA, f.recipient, "")
	if len(page.Items) != 1 || page.Items[0].ID != "fraction-message" || !page.Items[0].Seen {
		t.Fatalf("retained message missing: %+v", page)
	}
	item.CreatedAt = "0001-01-01T00:00:00.0000000000Z"
	if _, err := inbox.NormalizePreparedMessage(item); err == nil {
		t.Fatal("actual zero instant accepted")
	}
}

func TestNewPreparedMessageRejectsInvalidOffsetsWithoutChangingRetainedBytes(t *testing.T) {
	original := inbox.PreparedMessage{SourceKey: "synthetic", SenderWorkerID: "sender", RecipientWorkerID: "recipient", Body: "fixture", CreatedAt: "2024-02-03T04:05:06.123456789123+13:00"}
	got, err := inbox.NormalizeNewPreparedMessage(original)
	if err != nil || got != original {
		t.Fatal("valid new original changed:", err)
	}
	for _, stamp := range []string{"2024-02-03T04:05:06+24:00", "2024-02-03T04:05:06+00:60", "2024-02-03T04:05:06-24:00", "2024-02-03T04:05:06,5Z", "2024-02-03T04:05:06,5+13:00", "2024-02-03T4:05:06Z", "2024-02-03T4:05:06.5+13:00"} {
		old := original
		old.CreatedAt = stamp
		got, err := inbox.NormalizePreparedMessage(old)
		if err != nil || got != old {
			t.Fatalf("legacy original %q changed: %v", stamp, err)
		}
		if _, err := inbox.NormalizeNewPreparedMessage(old); err == nil {
			t.Fatalf("noncanonical new timestamp admitted: %q", stamp)
		}
	}
}

func TestStampedOutboxRefusesMissingReceiptTriggerWithMatchingRows(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	pending := f.send(f.a, f.clientA, f.sender, f.recipient, "pending", "", "")
	var ddl string
	if err := f.store.DB().QueryRowContext(ctx,
		"SELECT sql FROM sqlite_schema WHERE type='trigger' AND name='inbox_outbox_receipt_update'",
	).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal("valid predecessor:", err)
	}
	if _, err := f.store.DB().ExecContext(ctx, "DROP TRIGGER inbox_outbox_receipt_update"); err != nil {
		t.Fatal(err)
	}
	var projection int
	if err := f.store.DB().QueryRowContext(ctx,
		"SELECT outbox_state FROM inbox_messages WHERE project_id=? AND id=?", f.a, pending.ID,
	).Scan(&projection); err != nil || projection != 1 {
		t.Fatalf("pending fixture projection = %d, err = %v", projection, err)
	}
	if err := inbox.EnsureSchema(ctx, f.store); err == nil {
		t.Fatal("stamped schema accepted a missing receipt trigger despite matching projections")
	}
	if _, err := f.store.DB().ExecContext(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(ctx, f.store); err != nil {
		t.Fatal("restored trigger should allow startup:", err)
	}
}
