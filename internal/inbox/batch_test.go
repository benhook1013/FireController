package inbox_test

import (
	"net/http"
	"testing"
)

func TestBatchAcknowledgeListAndThrough(t *testing.T) {
	f := setup(t)
	var ids []string
	for _, body := range []string{"one", "two", "three", "four"} {
		ids = append(ids, f.send(f.a, f.clientA, f.sender, f.recipient, body, "", "").ID)
	}
	other := f.send(f.a, f.clientA, f.recipient, f.sender, "for the sender", "", "").ID
	type batch struct {
		Changed   int      `json:"changed"`
		Unchanged int      `json:"unchanged"`
		IDs       []string `json:"ids"`
		More      bool     `json:"more"`
		Outcome   string   `json:"outcome"`
	}
	post := func(action, key string, body map[string]any, status int) batch {
		t.Helper()
		var out batch
		w := f.request("POST", f.path(f.a, "messages/"+action), f.clientA, f.recipient, key, body)
		if status != http.StatusOK {
			if w.Code != status {
				t.Fatalf("%s %v: status %d want %d: %s", action, body, w.Code, status, w.Body.String())
			}
			return out
		}
		decode(t, w, http.StatusOK, &out)
		return out
	}
	if got := post("ack", "ack-list", map[string]any{"message_ids": ids[:2]}, 200); got.Changed != 2 || got.Outcome != "acknowledged" {
		t.Fatalf("list ack = %+v", got)
	}
	if got := post("ack", "ack-list", map[string]any{"message_ids": ids[:2]}, 200); got.Changed != 2 {
		t.Fatalf("replay changed the receipt: %+v", got)
	}
	if got := post("seen", "seen-through", map[string]any{"through_message_id": ids[2]}, 200); got.Changed != 1 || got.IDs[0] != ids[2] {
		t.Fatalf("seen through = %+v", got)
	}
	if got := post("ack", "ack-through", map[string]any{"through_message_id": ids[3]}, 200); got.Changed != 2 || got.More {
		t.Fatalf("ack through = %+v", got)
	}
	post("ack", "foreign", map[string]any{"message_ids": []string{other}}, http.StatusForbidden)
	post("ack", "both", map[string]any{"message_ids": ids[:1], "through_message_id": ids[0]}, http.StatusBadRequest)
	post("ack", "neither", map[string]any{}, http.StatusBadRequest)
	pending := f.inbox(f.a, f.clientA, f.recipient, "?unacknowledged=true")
	if len(pending.Items) != 0 {
		t.Fatalf("still pending: %+v", pending.Items)
	}
}
