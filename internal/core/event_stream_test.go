package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func streamFixture(t *testing.T) (*Store, Scope, string) {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	token := "synthetic-core-stream-token-1234567"
	sum := sha256.Sum256([]byte(token))
	_, err = s.DB().Exec(`INSERT INTO projects VALUES('project','project',1,'synthetic/project');INSERT INTO workers VALUES('project','worker','worker');INSERT INTO credentials VALUES('credential','principal',?,0,0);INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('credential','project',1,1)`, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "http://synthetic", nil)
	r.SetPathValue("project_id", "project")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-FC-Worker", "worker")
	scope, err := s.Scope(r, "read")
	if err != nil {
		t.Fatal(err)
	}
	return s, scope, s.Cursor(scope, messageFeed+scope.WorkerID, "0")
}
func commitStreamEvent(t *testing.T, s *Store, scope Scope, id string) {
	t.Helper()
	_, err := s.Mutate(context.Background(), scope, Mutation{Operation: "test.message", Target: id, Key: id, Request: id}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		if err := AppendEvent(ctx, tx, scope, "message.sent", id, 1, map[string]string{"conversation_id": "conversation", "sender_worker_id": "sender", "recipient_worker_id": scope.WorkerID}); err != nil {
			return nil, err
		}
		return map[string]string{"id": id}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
func streamSlots(s *Store) int { s.eventMu.Lock(); defer s.eventMu.Unlock(); return s.eventCount }

func TestStreamRegistersBeforeDeliveryAndCallbacksHoldNoTransaction(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pages := []EventPage{}
	err := s.StreamMessageEvents(ctx, scope, cursor, 1, func(page EventPage) error {
		pages = append(pages, page)
		if len(pages) == 1 {
			if len(page.Items) != 0 || page.Cursor == "" || streamSlots(s) != 1 {
				t.Error("initial ready/subscription missing")
			}
			commitStreamEvent(t, s, scope, "committed-during-callback")
			return nil
		}
		if len(page.Items) != 1 || page.Items[0].ResourceID != "committed-during-callback" {
			t.Error("lost notification between ready and wait")
		}
		cancel()
		return nil
	}, func() error { t.Error("early heartbeat"); return nil })
	if !errors.Is(err, context.Canceled) || len(pages) != 2 || streamSlots(s) != 0 {
		t.Fatalf("stream cancellation/release: %v pages=%d slots=%d", err, len(pages), streamSlots(s))
	}
}

func TestStreamDrainsBoundedPagesAndFailedDeliveryCanReplay(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	for _, id := range []string{"one", "two", "three"} {
		commitStreamEvent(t, s, scope, id)
	}
	rejected := errors.New("synthetic delivery rejection")
	var first EventPage
	err := s.StreamMessageEvents(context.Background(), scope, cursor, 1, func(page EventPage) error { first = page; return rejected }, func() error { return nil })
	if !errors.Is(err, rejected) || len(first.Items) != 1 || streamSlots(s) != 0 {
		t.Fatal("failed delivery did not release")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	seen := []int64{}
	err = s.StreamMessageEvents(ctx, scope, cursor, 1, func(page EventPage) error {
		if len(page.Items) != 1 || (len(seen) > 0 && page.Items[0].Sequence <= seen[len(seen)-1]) {
			t.Error("unbounded, empty, or non-advancing backlog page")
			cancel()
			return nil
		}
		seen = append(seen, page.Items[0].Sequence)
		if len(seen) < 3 && !page.HasMore {
			t.Error("lost continuation")
		}
		if len(seen) == 3 {
			if page.HasMore {
				t.Error("extra continuation")
			}
			cancel()
		}
		return nil
	}, func() error { return nil })
	if !errors.Is(err, context.Canceled) || len(seen) != 3 || seen[0] != first.Items[0].Sequence || seen[1] <= seen[0] || seen[2] <= seen[1] || streamSlots(s) != 0 {
		t.Fatalf("bounded replay/release: %v %v", err, seen)
	}
}

func TestStreamSharesWaitCapacityAndReleasesCanceledSlots(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	ready := make(chan struct{}, 16)
	done := make(chan error, 16)
	cancels := []context.CancelFunc{}
	for i := 0; i < 16; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		go func() {
			done <- s.StreamMessageEvents(ctx, scope, cursor, 1, func(EventPage) error { ready <- struct{}{}; return nil }, func() error { return nil })
		}()
	}
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
	}()
	for i := 0; i < 16; i++ {
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			t.Fatal("streams did not become ready")
		}
	}
	if streamSlots(s) != 16 {
		t.Fatal("streams not counted")
	}
	_, err := s.MessageEvents(context.Background(), scope, cursor, 1, time.Millisecond)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "overloaded" {
		t.Fatal("stream/wait capacity not shared")
	}
	called := false
	err = s.StreamMessageEvents(context.Background(), scope, cursor, 1, func(EventPage) error { called = true; return nil }, func() error { return nil })
	if !errors.As(err, &failure) || failure.Code != "overloaded" || called {
		t.Fatal("overloaded stream delivered")
	}
	cancels[0]()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("slot not released")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	page, err := s.MessageEvents(ctx, scope, cursor, 1, 10*time.Millisecond)
	if err != nil || !page.TimedOut {
		t.Fatal("released slot not reusable")
	}
	for _, cancel := range cancels {
		cancel()
	}
	for i := 0; i < 15; i++ {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("cancel leaked stream")
		}
	}
	if streamSlots(s) != 0 {
		t.Fatal("capacity leaked")
	}
}

func TestStreamHeartbeatReauthorizesWithoutReplayScan(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	stop := errors.New("heartbeat completed")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ready := false
	heartbeats := 0
	const heartbeatInterval = 20 * time.Millisecond
	start := time.Now()
	err := s.streamMessageEvents(ctx, scope, cursor, 1, func(page EventPage) error {
		if ready {
			t.Error("unexpected repeated delivery")
		}
		ready = true
		// If idle operation performs another replay query, it now fails. The
		// heartbeat's authorization-only transaction must not reference events.
		_, err := s.DB().Exec("DROP TABLE events")
		return err
	}, func() error { heartbeats++; return stop }, heartbeatInterval)
	if !errors.Is(err, stop) || heartbeats != 1 || time.Since(start) < heartbeatInterval || streamSlots(s) != 0 {
		t.Fatalf("heartbeat scanned replay or leaked: %v beats=%d", err, heartbeats)
	}
}

func TestStreamHeartbeatRejectsRevokedAccessWithoutReplayScan(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	deliveries, heartbeats := 0, 0
	err := s.streamMessageEvents(ctx, scope, cursor, 1, func(EventPage) error {
		deliveries++
		// Change access without a notification: the next heartbeat must check it
		// independently, and cannot obtain authorization through event replay.
		_, err := s.DB().Exec("DROP TABLE events; DELETE FROM grants")
		return err
	}, func() error { heartbeats++; return nil }, 20*time.Millisecond)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "forbidden" || deliveries != 1 || heartbeats != 0 || streamSlots(s) != 0 {
		t.Fatalf("heartbeat authorization/release: %v deliveries=%d beats=%d", err, deliveries, heartbeats)
	}
}

func TestInboxResyncMarkerWakesBothMessageModesAndStopsPageBeforeMarker(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	plain, releasePlain, err := s.addEventWaiter(scope, messageNotificationTopic(scope, false))
	if err != nil {
		t.Fatal(err)
	}
	defer releasePlain()
	opted, releaseOpted, err := s.addEventWaiter(scope, messageNotificationTopic(scope, true))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOpted()
	hints := []*messageWaiter{plain, opted}
	commitStreamEvent(t, s, scope, "ordinary")
	for _, hint := range hints {
		select {
		case <-hint.ready:
		default:
			t.Fatal("ordinary send failed to notify selected recipient")
		}
	}
	_, err = s.Mutate(t.Context(), scope, Mutation{Operation: "test.import", Target: "batch", Key: "batch", Request: "batch"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return map[string]string{"id": "batch"}, AppendInboxResync(ctx, tx, scope, scope.WorkerID, 1)
	})
	if err != nil {
		t.Fatal(err)
	}
	for mode, hint := range hints {
		select {
		case <-hint.ready:
		default:
			t.Fatal("import marker did not notify selected recipient mode", mode)
		}
		ctx := WithControllerInbox(t.Context(), mode == 1)
		page, err := s.MessageEvents(ctx, scope, cursor, 1, 0, mode == 1)
		if err != nil || !page.HasMore || len(page.Items) != 1 || page.Items[0].ResourceID != "ordinary" {
			t.Fatalf("valid page before opaque recovery marker: %+v, %v", page, err)
		}
		position, err := s.messageEventPosition(scope, page.Cursor)
		if err != nil || page.Cursor == cursor || position != page.Items[0].Sequence {
			t.Fatalf("cursor did not advance to the delivered event: position=%d sequence=%d err=%v", position, page.Items[0].Sequence, err)
		}
		for _, read := range []struct {
			cursor string
			limit  int
		}{{page.Cursor, 1}, {cursor, 2}} {
			// The one-item continuation must land on the marker, not
			// silently repeat the ordinary event from the first page.
			refused, err := s.MessageEvents(ctx, scope, read.cursor, read.limit, 0, mode == 1)
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != "resync_required" || refused.Cursor != "" || len(refused.Items) != 0 {
				t.Fatalf("marker was passed through or advanced: %+v, %v", refused, err)
			}
		}
	}
}

func commitAssignmentEvent(t *testing.T, s *Store, scope Scope, recipient, key string, rollback bool) {
	t.Helper()
	commitAssignmentChange(t, s, scope, "job.assigned", recipient, key, rollback)
}

func commitAssignmentChange(t *testing.T, s *Store, scope Scope, eventType, recipient, key string, rollback bool) {
	t.Helper()
	rolledBack := errors.New("synthetic rollback")
	_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.assignment", Target: key, Key: key, Request: key}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		if err := AppendEvent(ctx, tx, scope, eventType, key, 2, map[string]string{"recipient_worker_id": recipient, "sender_worker_id": "dispatcher"}); err != nil {
			return nil, err
		}
		if rollback {
			return nil, rolledBack
		}
		return map[string]string{"id": key}, nil
	})
	if (rollback && !errors.Is(err, rolledBack)) || (!rollback && err != nil) {
		t.Fatal("unexpected assignment commit result", err)
	}
}

func TestAssignmentEventsWakeActiveStreamAndReplayOnlySelectedSuffix(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ready, delivery, done := make(chan struct{}), make(chan EventPage, 4), make(chan error, 1)
	go func() {
		first := true
		done <- s.StreamMessageEvents(ctx, scope, cursor, 10, func(page EventPage) error {
			if first {
				first = false
				close(ready)
				return nil
			}
			select {
			case delivery <- page:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, func() error { return nil }, true)
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("assignment stream never became ready")
	}
	commitAssignmentEvent(t, s, scope, "other-worker", "irrelevant-assignment", false)
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "rolled-back-assignment", true)
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "relevant-assignment", false)
	select {
	case page := <-delivery:
		if len(page.Items) != 1 || page.Items[0].ResourceID != "relevant-assignment" {
			t.Fatal("active assignment delivery lost recipient scope", page)
		}
	case <-ctx.Done():
		t.Fatal("committed assignment did not wake the active stream")
	}
	commitAssignmentChange(t, s, scope, "job.unassigned", scope.WorkerID, "relevant-unassignment", false)
	select {
	case page := <-delivery:
		if len(page.Items) != 1 || page.Items[0].ResourceID != "relevant-unassignment" || page.Items[0].Type != "job.unassigned" {
			t.Fatal("unassignment did not deliver the addressed event", page)
		}
	case <-ctx.Done():
		t.Fatal("committed unassignment did not wake the active stream")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || streamSlots(s) != 0 {
			t.Fatal("assignment stream cancellation retained a subscription", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("assignment stream did not return after cancel")
	}
	selected, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0, true)
	if err != nil || len(selected.Items) != 2 || selected.Items[0].Type != "job.assigned" || selected.Items[1].Type != "job.unassigned" {
		t.Fatal("durable assignment replay failed", selected, err)
	}
	var retained string
	if err := s.DB().QueryRow("SELECT payload_json FROM events WHERE sequence=?", selected.Items[0].Sequence).Scan(&retained); err != nil ||
		!strings.Contains(retained, "\"sender_worker_id\":\"dispatcher\"") ||
		strings.Contains(string(selected.Items[0].Payload), "sender_worker_id") ||
		strings.Contains(string(selected.Items[1].Payload), "sender_worker_id") {
		t.Fatalf("legacy sender was inferred for replay or raw audit bytes were changed: %s, %v", selected.Items[0].Payload, err)
	}
	legacy, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0)
	if err != nil || len(legacy.Items) != 0 || legacy.Cursor != selected.Cursor {
		t.Fatal("default message-only selection changed", legacy, err)
	}
	advanced, err := s.MessageEvents(t.Context(), scope, legacy.Cursor, 10, 0, true)
	if err != nil || len(advanced.Items) != 0 {
		t.Fatal("enabling assignments credited an already-consumed suffix", advanced, err)
	}
}

func TestAssignmentNotificationDoesNotWakeMessageOnlyWaiter(t *testing.T) {
	s, scope, _ := streamFixture(t)
	plain, releasePlain, err := s.addEventWaiter(scope, messageNotificationTopic(scope, false))
	if err != nil {
		t.Fatal(err)
	}
	defer releasePlain()
	opted, releaseOpted, err := s.addEventWaiter(scope, messageNotificationTopic(scope, true))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOpted()
	assertQuiet := func(after string) {
		t.Helper()
		for _, w := range []*messageWaiter{plain, opted} {
			select {
			case <-w.ready:
				t.Fatalf("selected recipient woke after %s", after)
			default:
			}
		}
	}
	// Mutation notification runs synchronously after commit. Inspect the
	// registered hints before any relevant mutation can queue another hint.
	commitAssignmentEvent(t, s, scope, "other-worker", "irrelevant", false)
	assertQuiet("irrelevant assignment")
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "rolled-back", true)
	assertQuiet("rolled-back assignment")
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "only-opted", false)
	select {
	case <-opted.ready:
	default:
		t.Fatal("assignment-aware subscription did not receive commit")
	}
	select {
	case <-plain.ready:
		t.Fatal("assignment woke the message-only stream")
	default:
	}
	_, err = s.Mutate(t.Context(), scope, Mutation{Operation: "test.message", Target: "ordinary", Key: "ordinary", Request: "ordinary"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return map[string]string{"id": "ordinary"}, AppendEvent(ctx, tx, scope, "message.sent", "ordinary", 1, map[string]string{"recipient_worker_id": scope.WorkerID})
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []*messageWaiter{plain, opted} {
		select {
		case <-w.ready:
		default:
			t.Fatal("ordinary message failed to wake a recipient mode")
		}
	}
}
