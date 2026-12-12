package inbox_test

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/inbox"
)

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
