package inbox_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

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
	all := outbox(t, f, f.sender, "")
	if len(all.Items) != 3 || all.HasMore || all.Items[0].ID != first.ID || all.Items[1].ID != seen.ID || all.Items[2].ID != handled.ID || all.Items[0].Preview != strings.Repeat("é", 160) || !all.Items[0].PreviewTruncated {
		t.Fatal("sender discovery lost original order or bounded preview", all)
	}
	for _, item := range all.Items {
		if item.SenderWorkerID != f.sender || item.RecipientWorkerID != f.recipient || item.ConversationID == "" || item.Body != "" {
			t.Fatal("outbox leaked full text or lost identities", item)
		}
	}
	if all.Items[0].Seen || all.Items[0].Acknowledged || !all.Items[1].Seen || all.Items[1].Acknowledged || !all.Items[2].Seen || !all.Items[2].Acknowledged {
		t.Fatal("sender view does not expose actual recipient state")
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
	decode(t, f.request(http.MethodDelete, f.path(f.a, "credentials/"+f.credentialA), f.admin, "", "outbox-revoke", nil), http.StatusOK, nil)
	errorCode(t, f.request(http.MethodGet, f.path(f.a, "outbox/"+f.sender), f.clientA, "", "", nil), http.StatusUnauthorized, "unauthorized")
}

func TestOutboxProjectedMigrationAndCursor(t *testing.T) {
	f := setup(t)
	// Seed through ordinary entry points with the exact predecessor layout.
	for _, ddl := range []string{
		"DROP INDEX inbox_conversation_roots",
		"DROP INDEX inbox_recipient_worker_page", "DROP TRIGGER inbox_outbox_receipt_insert", "DROP TRIGGER inbox_outbox_receipt_update", "DROP TRIGGER inbox_outbox_receipt_delete",
		"DROP INDEX inbox_sender_unread_page", "DROP INDEX inbox_sender_unacknowledged_page", "ALTER TABLE inbox_messages DROP COLUMN outbox_state",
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
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 6); err != nil {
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
	if _, err := f.store.DB().Exec("DROP INDEX inbox_recipient_worker_page; UPDATE metadata SET value='5' WHERE key='schema:inbox'"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 6); err != nil {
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
