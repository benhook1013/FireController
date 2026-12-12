package inbox_test

import (
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

func TestPruneAcknowledgedConversationsDeletesOnlyFullyAcknowledged(t *testing.T) {
	f := setup(t)
	root := f.send(f.a, f.clientA, f.sender, f.recipient, "synthetic-root", "", "")
	reply := f.send(f.a, f.clientA, f.recipient, f.sender, "synthetic-reply", root.ID, "")
	open := f.send(f.a, f.clientA, f.sender, f.recipient, "synthetic-open", "", "")
	f.transition(f.a, f.clientA, f.recipient, root.ID, "ack", "")
	later := time.Now().Add(time.Hour)
	// A conversation with an unacknowledged reply stays whole.
	if n, err := inbox.PruneAcknowledgedConversations(t.Context(), f.store, later, false); err != nil || len(n) != 0 && n["inbox_conversations"] != 0 {
		t.Fatal("conversation with an unacknowledged message pruned", n, err)
	}
	f.transition(f.a, f.clientA, f.sender, reply.ID, "ack", "")
	if n, err := inbox.PruneAcknowledgedConversations(t.Context(), f.store, time.Now().Add(-time.Hour), false); err != nil || n["inbox_conversations"] != 0 {
		t.Fatal("recent conversation pruned", n, err)
	}
	want := map[string]int64{"inbox_conversations": 1, "inbox_messages": 2, "inbox_recipient_state": 2, "inbox_attention": 0, "events": 4}
	n, err := inbox.PruneAcknowledgedConversations(t.Context(), f.store, later, true)
	if err != nil || len(n) != len(want) {
		t.Fatal("dry run", n, err)
	}
	for table, count := range want {
		if n[table] != count {
			t.Fatal("dry run miscounted", table, n)
		}
	}
	if n, err = inbox.PruneAcknowledgedConversations(t.Context(), f.store, later, false); err != nil || n["inbox_conversations"] != 1 || n["inbox_messages"] != 2 || n["events"] != 4 {
		t.Fatal("acknowledged conversation not pruned", n, err)
	}
	var left int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE project_id=?`, f.a).Scan(&left); err != nil || left != 1 {
		t.Fatal("wrong messages left", left, err)
	}
	if page := f.inbox(f.a, f.clientA, f.recipient, ""); len(page.Items) != 1 || page.Items[0].ID != open.ID {
		t.Fatal("open message lost", page)
	}
	if err := inbox.ValidateSnapshot(t.Context(), f.store.DB(), 6); err != nil {
		t.Fatal("pruned inbox fails snapshot validation", err)
	}
}
