package inbox_test

import (
	"net/http"
	"strings"
	"testing"
)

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
