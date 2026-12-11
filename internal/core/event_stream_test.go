package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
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

func TestStreamPreservesCallerCancellationDuringRead(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := s.streamEvents(ctx, scope, cursor, messageFeed+scope.WorkerID, messageNotificationTopic(scope, false, false),
		func(int64) (streamEventPage, error) {
			cancel()
			readErr := s.Read(ctx, scope, func(context.Context, *sql.Tx) error {
				t.Fatal("canceled read unexpectedly obtained a snapshot")
				return nil
			})
			if classifyStorageOverload(readErr) != "canceled" {
				t.Fatalf("fixture did not reach the storage cancellation wrapper: %v", readErr)
			}
			return streamEventPage{}, readErr
		}, func() error {
			t.Fatal("canceled stream sent a heartbeat")
			return nil
		}, time.Second)
	if !errors.Is(err, context.Canceled) || streamSlots(s) != 0 {
		t.Fatalf("expected quiet cancellation and released subscription, got %v with %d subscriptions", err, streamSlots(s))
	}
}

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

func TestMessageReplaySamplesCutoffInsideTheReadSnapshot(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	commitStreamEvent(t, s, scope, "before-snapshot")
	position, err := s.messageReplayPosition(scope, cursor, false)
	if err != nil {
		t.Fatal(err)
	}

	samples := 0
	page, err := s.readMessageEventsAtCutoff(t.Context(), scope, position, 10, false, func() string {
		samples++
		commitStreamEvent(t, s, scope, "after-snapshot")
		return messageReplayCutoff()
	})
	if err != nil || samples != 1 || len(page.Items) != 1 || page.Items[0].ResourceID != "before-snapshot" || page.HasMore {
		t.Fatalf("cutoff sampling did not preserve the first replay snapshot: samples=%d page=%+v err=%v", samples, page, err)
	}
	next, err := s.MessageEvents(t.Context(), scope, page.Cursor, 10, 0)
	if err != nil || len(next.Items) != 1 || next.Items[0].ResourceID != "after-snapshot" || next.HasMore {
		t.Fatalf("next replay did not deliver the newer message: page=%+v err=%v", next, err)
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
	type projection struct{ assignments, controller bool }
	hints := map[projection]*messageWaiter{}
	for _, controller := range []bool{false, true} {
		for _, assignments := range []bool{false, true} {
			mode := projection{assignments: assignments, controller: controller}
			waiter, release, err := s.addEventWaiter(scope, messageNotificationTopic(scope, mode.assignments, mode.controller))
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			hints[mode] = waiter
		}
	}
	commitStreamEvent(t, s, scope, "ordinary")
	for _, hint := range hints {
		select {
		case <-hint.ready:
		default:
			t.Fatal("ordinary send failed to notify selected recipient")
		}
	}
	_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.import", Target: "batch", Key: "batch", Request: "batch"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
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
		ctx := WithControllerInbox(t.Context(), mode.controller)
		page, err := s.MessageEvents(ctx, scope, cursor, 1, 0, mode.assignments)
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
			refused, err := s.MessageEvents(ctx, scope, read.cursor, read.limit, 0, mode.assignments)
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
	plain, releasePlain, err := s.addEventWaiter(scope, messageNotificationTopic(scope, false, false))
	if err != nil {
		t.Fatal(err)
	}
	defer releasePlain()
	opted, releaseOpted, err := s.addEventWaiter(scope, messageNotificationTopic(scope, true, false))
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

func TestMessageReplayExpiryRespectsLegacyOriginSelection(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.controller-event", Target: "controller-message", Key: "controller-message", Request: "controller-message"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return struct{}{}, AppendEvent(ctx, tx, scope, "message.sent", "controller-message", 1, map[string]string{
			"recipient_worker_id": scope.WorkerID, "origin_kind": "controller",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	age := func(id string) {
		t.Helper()
		_, err := s.DB().Exec("UPDATE events SET created_at=? WHERE project_id=? AND resource_id=?", time.Now().UTC().Add(-8*24*time.Hour).Format(time.RFC3339Nano), scope.ProjectID, id)
		if err != nil {
			t.Fatal(err)
		}
	}
	age("controller-message")
	commitStreamEvent(t, s, scope, "ordinary-message")
	legacy, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0)
	if err != nil || len(legacy.Items) != 1 || legacy.Items[0].ResourceID != "ordinary-message" {
		t.Fatalf("legacy replay was interrupted by an invisible origin: %+v %v", legacy, err)
	}
	requireExpiry := func(ctx context.Context) {
		t.Helper()
		var failure *Error
		page, err := s.MessageEvents(ctx, scope, cursor, 10, 0)
		if !errors.As(err, &failure) || failure.Code != "resync_required" || page.Cursor != "" {
			t.Fatalf("visible expired history did not require resync: %+v %v", page, err)
		}
	}
	requireExpiry(WithControllerInbox(t.Context(), true))
	age("ordinary-message")
	commitStreamEvent(t, s, scope, "later-message")
	requireExpiry(t.Context())
}

func TestMessageNotificationMatchesInboxProjection(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	type projection struct{ assignments, controller bool }
	waiters := map[projection]*messageWaiter{}
	for _, controller := range []bool{false, true} {
		for _, assignments := range []bool{false, true} {
			mode := projection{assignments, controller}
			waiter, release, err := s.addEventWaiter(scope, messageNotificationTopic(scope, assignments, controller))
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			waiters[mode] = waiter
		}
	}
	check := func(kind string, expected func(projection) bool) {
		t.Helper()
		for mode, waiter := range waiters {
			notified := false
			select {
			case <-waiter.ready:
				notified = true
			default:
			}
			if notified != expected(mode) {
				t.Fatalf("%s notified=%v for %+v", kind, notified, mode)
			}
		}
	}
	_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.controller-event", Target: "controller-message", Key: "controller-message", Request: "controller-message"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return struct{}{}, AppendEvent(ctx, tx, scope, "message.sent", "controller-message", 1, map[string]string{
			"recipient_worker_id": scope.WorkerID, "origin_kind": "controller",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	check("controller message", func(m projection) bool { return m.controller })
	for mode := range waiters {
		page, err := s.MessageEvents(WithControllerInbox(t.Context(), mode.controller), scope, cursor, 10, 0, mode.assignments)
		want := 0
		if mode.controller {
			want = 1
		}
		if err != nil || len(page.Items) != want || (want == 1 && page.Items[0].ResourceID != "controller-message") {
			t.Fatalf("controller replay for %+v: %+v %v", mode, page, err)
		}
	}
	commitStreamEvent(t, s, scope, "ordinary")
	check("ordinary message", func(projection) bool { return true })
	payload := fmt.Sprintf(`{"recipient_worker_id":%q,"origin_kind":null}`, scope.WorkerID)
	for mode := range waiters {
		got, err := messageFeedPayload("message.sent", payload, mode.controller)
		want := fmt.Sprintf(`{"recipient_worker_id":%q}`, scope.WorkerID)
		if err != nil || string(got) != want {
			t.Fatalf("ordinary retained payload for %+v: %s %v", mode, got, err)
		}
	}
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "assigned", false)
	check("assignment", func(m projection) bool { return m.assignments })
	_, err = s.Mutate(t.Context(), scope, Mutation{Operation: "test.import", Target: "batch", Key: "batch", Request: "batch"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return struct{}{}, AppendInboxResync(ctx, tx, scope, scope.WorkerID, 1)
	})
	if err != nil {
		t.Fatal(err)
	}
	check("inbox resync", func(projection) bool { return true })
}

func TestAssignmentReplayPreservesAttentionBeforeInboxResync(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	commitStreamEvent(t, s, scope, "ordinary")
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "assigned-before", false)
	_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.import", Target: "batch", Key: "batch", Request: "batch"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return struct{}{}, AppendInboxResync(ctx, tx, scope, scope.WorkerID, 1)
	})
	if err != nil {
		t.Fatal(err)
	}
	commitAssignmentChange(t, s, scope, "job.unassigned", scope.WorkerID, "after-barrier", false)

	checkBarrier := func(cursor string, assignments bool) {
		t.Helper()
		page, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0, assignments)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "resync_required" || page.Cursor != "" || len(page.Items) != 0 {
			t.Fatalf("replay crossed or skipped the import barrier: %+v %v", page, err)
		}
	}
	checkBarrier(cursor, false)
	page, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0, true)
	if err != nil || !page.HasMore || len(page.Items) != 2 || page.Items[0].ResourceID != "ordinary" || page.Items[1].ResourceID != "assigned-before" {
		t.Fatalf("assignment attention must precede inbox recovery: %+v %v", page, err)
	}
	position, err := s.messageEventPosition(scope, page.Cursor)
	if err != nil || position != page.Items[1].Sequence {
		t.Fatalf("cursor must stop at the last delivered event: %d %v", position, err)
	}
	checkBarrier(page.Cursor, true)
}

func TestScopeWithLifetimeBoundsContactAdmissionWithoutEndingStream(t *testing.T) {
	s, reader := workerPresenceFixture(t)
	streamCtx, cancelStream := context.WithCancel(t.Context())
	defer cancelStream()
	authCtx, cancelAuth := context.WithCancel(streamCtx)
	defer cancelAuth()
	probe := &contactAdmissionContext{Context: streamCtx, firstCheck: make(chan struct{})}
	type result struct {
		scope Scope
		err   error
	}
	returned := make(chan result, 1)
	s.workerContact.mu.Lock()
	locked := true
	defer func() {
		if locked {
			s.workerContact.mu.Unlock()
		}
	}()
	go func() {
		req := presenceRequest(authCtx, presenceID(1), "0123456789abcdef0123456789abcdef")
		scope, err := s.ScopeWithLifetime(req, "read", probe)
		returned <- result{scope, err}
	}()
	select {
	case <-probe.firstCheck:
		cancelAuth()
	case <-time.After(3 * time.Second):
		t.Fatal("authorization never reached contact admission")
	}
	select {
	case got := <-returned:
		if got.err != nil || got.scope.WorkerID != presenceID(1) || got.scope.workerContact != nil || streamCtx.Err() != nil {
			t.Fatalf("optional contact changed authorization or stream lifetime: %+v %v", got.scope, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scope waited for the contact lock beyond the authorization lifetime")
	}
	s.workerContact.mu.Unlock()
	locked = false
	if view := presenceRead(t, s, reader, presenceID(1)); view.Complete || view.Items[0].Attached {
		t.Fatalf("the timed-out live admission must report a gap, not a contact: %+v", view)
	}
	resumed, err := s.ScopeWithLifetime(presenceRequest(streamCtx, presenceID(1), "0123456789abcdef0123456789abcdef"), "read", streamCtx)
	if err != nil || resumed.workerContact == nil {
		t.Fatalf("the later contact could not register: %v", err)
	}
	if view := presenceRead(t, s, reader, presenceID(1)); view.Complete || !view.Items[0].Attached {
		t.Fatalf("a successful retry should retain the earlier coverage gap: %+v", view)
	}
}

func TestSplitRecoveryCursorExplainsMissingAssignmentSelection(t *testing.T) {
	s, scope, _ := streamFixture(t)
	commitStreamEvent(t, s, scope, "first")
	commitStreamEvent(t, s, scope, "second")
	valid := s.messageReplayCursor(scope, messageReplayPosition{inbox: 2, assignment: 1})
	malformed := s.Cursor(scope, messageFeed+scope.WorkerID, "v2:2:2")
	badPosition := "The event cursor position is invalid for this feed."
	recoveryHint := "Retry with the same event cursor and include_assignments=true to continue assignment recovery."
	for _, tt := range []struct{ cursor, message string }{
		{valid, recoveryHint},
		{malformed, badPosition},
	} {
		assertError := func(err error) {
			t.Helper()
			var e *Error
			if !errors.As(err, &e) || e.Status != 400 || e.Code != "validation_failed" || e.Message != tt.message {
				t.Fatalf("unexpected selection error: %v", err)
			}
		}
		_, err := s.MessageEvents(t.Context(), scope, tt.cursor, 1, 0)
		assertError(err)
		assertError(s.StreamMessageEvents(t.Context(), scope, tt.cursor, 1, func(EventPage) error {
			t.Fatal("invalid selection must not deliver a stream page")
			return nil
		}, func() error { return nil }, false))
	}
	if _, err := s.MessageEvents(t.Context(), scope, valid, 1, 0, true); err != nil {
		t.Fatalf("same validated cursor did not resume after opt-in: %v", err)
	}
}

func TestAssignmentReplayExpiryGuidesScopedRecovery(t *testing.T) {
	s, scope, initial := streamFixture(t)
	ctx := t.Context()
	snapshot := func(after ...string) string {
		t.Helper()
		var cursor string
		err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			cursor, err = s.MessageEventCursor(ctx, tx, scope, after...)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return cursor
	}
	requireExpiry := func(cursor string, assignments bool, want string) {
		t.Helper()
		position, err := s.messageReplayPosition(scope, cursor, assignments)
		if err != nil {
			t.Fatal(err)
		}
		// Move the read clock past the replay lifetime without rewriting any
		// event or changing the authorization of the fixture.
		cutoff := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
		page, err := s.readMessageEventsAtCutoff(ctx, scope, position, 10, assignments, func() string { return cutoff })
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "resync_required" || failure.Message != want || page.Cursor != "" {
			t.Fatalf("unexpected scoped recovery reply: %#v, %v", page, err)
		}
	}

	commitStreamEvent(t, s, scope, "already-snapshotted")
	split := snapshot(initial)
	messageOnly := snapshot()
	commitStreamEvent(t, s, scope, "unseen-inbox")
	requireExpiry(messageOnly, false, "The event replay window expired; obtain a new scoped snapshot.")
	requireExpiry(split, true, "The inbox replay window expired. On the first scoped inbox snapshot page, set assignment_after to the last processed assignment-aware event cursor. Resume from that page’s event_cursor with include_assignments=true.")

	commitAssignmentEvent(t, s, scope, scope.WorkerID, "unseen-assignment", false)
	recovered := snapshot(split)
	page, err := s.MessageEvents(ctx, scope, recovered, 10, 0, true)
	if err != nil || len(page.Items) != 1 || page.Items[0].ResourceID != "unseen-assignment" {
		t.Fatalf("inbox recovery lost assignment attention: %#v, %v", page, err)
	}
	requireExpiry(recovered, true, "Assignment replay expired; obtain a new scoped snapshot without assignment_after, then reconcile current worker jobs.")
}

func TestSplitAssignmentFreshnessProofRechecksNewlyAgedRows(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	ctx := t.Context()
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "first-normal-assignment", false)
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "next-normal-assignment", false)
	if err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		cursor, err = s.MessageEventCursor(ctx, tx, scope, cursor)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	position, err := s.messageReplayPosition(scope, cursor, true)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	page, err := s.readMessageEventsAtCutoff(ctx, scope, position, 1, true, func() string { return before })
	if err != nil || len(page.Items) != 1 || page.Items[0].ResourceID != "first-normal-assignment" || !page.HasMore {
		t.Fatalf("ordinary first assignment page: %#v %v", page, err)
	}
	next, err := s.messageReplayPosition(scope, page.Cursor, true)
	if err != nil || next.assignment <= position.assignment || next.inbox != position.inbox {
		t.Fatalf("expected a narrower continuation: %#v %v", next, err)
	}
	key := assignmentExpiryProofKey{project: scope.ProjectID, worker: scope.WorkerID, through: next.inbox}
	if proof, ok := s.assignmentProofs.find(key, next.assignment); !ok || proof.cutoff != before {
		t.Fatalf("expected the existing scoped interval proof: %#v, found=%t", proof, ok)
	}
	// Exercise the inclusive proof boundary, retaining the cursor to retry
	// the same page after the cutoff advances.
	var boundary string
	if err := s.DB().QueryRowContext(ctx, "SELECT created_at FROM events WHERE project_id=? AND resource_id=?",
		scope.ProjectID, "next-normal-assignment").Scan(&boundary); err != nil {
		t.Fatal(err)
	}
	atBoundary, err := s.readMessageEventsAtCutoff(ctx, scope, next, 1, true, func() string { return boundary })
	if err != nil || len(atBoundary.Items) != 1 || atBoundary.Items[0].ResourceID != "next-normal-assignment" {
		t.Fatalf("assignment was not replayable at the inclusive proof boundary: %#v %v", atBoundary, err)
	}
	if proof, ok := s.assignmentProofs.find(key, next.assignment); !ok || proof.cutoff != boundary {
		t.Fatalf("expected proof at the inclusive boundary: %#v, found=%t", proof, ok)
	}
	after := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	followup, err := s.readMessageEventsAtCutoff(ctx, scope, next, 1, true, func() string { return after })
	var failure *Error
	if !errors.As(err, &failure) || failure.Status != 409 || failure.Code != "resync_required" ||
		len(followup.Items) != 0 || followup.Cursor != "" {
		t.Fatalf("newly aged normal assignment escaped recovery: %#v %v", followup, err)
	}
	if proof, ok := s.assignmentProofs.find(key, next.assignment); !ok || proof.cutoff != boundary {
		t.Fatalf("an expired page must not extend the freshness proof: %#v, found=%t", proof, ok)
	}
}

func TestSplitAssignmentReplayPagesCoveredInboxOnce(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	ctx := t.Context()
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "gap-first", false)
	commitStreamEvent(t, s, scope, "covered-message")
	commitAssignmentEvent(t, s, scope, "another-worker", "other-assignment", false)
	commitAssignmentChange(t, s, scope, "job.unassigned", scope.WorkerID, "gap-last", false)
	if err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		cursor, err = s.MessageEventCursor(ctx, tx, scope, cursor)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	commitStreamEvent(t, s, scope, "later-message")
	commitAssignmentEvent(t, s, scope, scope.WorkerID, "later-assignment", false)
	position, err := s.messageReplayPosition(scope, cursor, true)
	if err != nil || position.assignment >= position.inbox {
		t.Fatalf("expected a split replay cursor: %+v (%v)", position, err)
	}
	if err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		boundary, err := ReadAssignmentEventBoundary(ctx, tx)
		if err != nil {
			return err
		}
		if boundary.Installed {
			t.Fatal("recipient index assertion requires the unattributed replay path")
		}
		gap, args := messageEventReplayQuery(ctx, scope.WorkerID, boundary).assignmentGap(scope.ProjectID, position, 3+1)
		rows, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+gap, args...)
		if err != nil {
			t.Fatal(err)
		}
		foundRecipientSeek := false
		for rows.Next() {
			var id, parent, unused int
			var plan string
			if err := rows.Scan(&id, &parent, &unused, &plan); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if strings.Contains(plan, "TEMP B-TREE") {
				rows.Close()
				t.Fatalf("assignment gap plan sorts before the page bound: %q", plan)
			}
			foundRecipientSeek = foundRecipientSeek || (strings.HasPrefix(plan, "SEARCH e ") &&
				strings.Contains(plan, "USING INDEX "+EventAssignmentIndexName+" (project_id=? AND <expr>=?"))
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Err(); err != nil || !foundRecipientSeek {
			t.Fatalf("assignment gap did not seek its recipient index: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Both ranges contribute to this page; the remaining suffix
	// assignment is the single lookahead row.
	combined, err := s.MessageEvents(ctx, scope, cursor, 3, 0, true)
	if err != nil || len(combined.Items) != 3 || !combined.HasMore {
		t.Fatalf("combined gap and suffix page: %+v (%v)", combined, err)
	}
	for i, id := range []string{"gap-first", "gap-last", "later-message"} {
		if combined.Items[i].ResourceID != id {
			t.Fatalf("combined row %d: want %q, got %q", i, id, combined.Items[i].ResourceID)
		}
	}
	last, err := s.MessageEvents(ctx, scope, combined.Cursor, 3, 0, true)
	if err != nil || len(last.Items) != 1 || last.HasMore || last.Items[0].ResourceID != "later-assignment" {
		t.Fatalf("continuation after combined page: %+v (%v)", last, err)
	}

	want := []string{"gap-first", "gap-last", "later-message", "later-assignment"}
	for i, id := range want {
		page, err := s.MessageEvents(ctx, scope, cursor, 1, 0, true)
		if err != nil || len(page.Items) != 1 || page.Items[0].ResourceID != id || page.HasMore != (i+1 < len(want)) {
			t.Fatalf("page %d: want %q, got %+v (%v)", i, id, page, err)
		}
		if page.Cursor == cursor {
			t.Fatalf("page %d did not advance", i)
		}
		cursor = page.Cursor
	}
}

func TestAssignmentExpiryProbeUsesAgeSeekAndExactFallback(t *testing.T) {
	s, scope, _ := streamFixture(t)
	ctx := t.Context()
	for i := 0; i <= assignmentExpiryProbeLimit; i++ {
		commitAssignmentEvent(t, s, scope, scope.WorkerID, fmt.Sprintf("ordinary-assignment-%d", i), false)
	}
	var finalCandidate int64
	if err := s.DB().QueryRowContext(ctx, `SELECT sequence FROM events WHERE project_id=?
		AND event_type IN (`+assignmentEventKinds+`) AND json_extract(payload_json,'$.recipient_worker_id')=?
		ORDER BY julianday(created_at) DESC, sequence DESC LIMIT 1`, scope.ProjectID, scope.WorkerID).
		Scan(&finalCandidate); err != nil {
		t.Fatal(err)
	}
	// Select only the last candidate in age order, independent of wall-clock
	// ordering while creating the fixture. Move the cutoff, not stored rows.
	after := finalCandidate - 1
	agedCutoff := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	if err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+assignmentExpiryProbeSQL,
			after, finalCandidate, scope.ProjectID, scope.WorkerID, agedCutoff, assignmentExpiryProbeLimit)
		if err != nil {
			return err
		}
		var found bool
		for rows.Next() {
			var id, parent, unused int
			var plan string
			if err := rows.Scan(&id, &parent, &unused, &plan); err != nil {
				rows.Close()
				return err
			}
			if strings.Contains(plan, "TEMP B-TREE") {
				t.Errorf("expiry probe sorts before the cap: %s", plan)
			}
			found = found || strings.Contains(plan, "USING INDEX "+eventAssignmentExpiryIndexName+" (project_id=? AND <expr>=? AND <expr><?)")
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if !found {
			t.Error("expiry probe did not seek by project, recipient and age")
		}
		var expired bool
		var candidates int
		if err := tx.QueryRowContext(ctx, assignmentExpiryProbeSQL,
			after, finalCandidate, scope.ProjectID, scope.WorkerID, agedCutoff, assignmentExpiryProbeLimit).
			Scan(&expired, &candidates); err != nil {
			return err
		}
		if expired || candidates != assignmentExpiryProbeLimit {
			t.Errorf("expected inconclusive age probe, got expired=%v candidates=%d", expired, candidates)
		}
		for _, check := range []struct {
			cutoff string
			want   bool
		}{{messageReplayCutoff(), false}, {agedCutoff, true}} {
			expired, err := messageReplayAssignmentExpired(ctx, tx, scope, after, finalCandidate, check.cutoff)
			if err != nil {
				return err
			}
			if expired != check.want {
				t.Errorf("expired=%v, want %v at %s", expired, check.want, check.cutoff)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSplitInboxSuffixProofHandlesNewEventsAndAging(t *testing.T) {
	s, scope, _ := streamFixture(t)
	ctx := t.Context()
	var after int64
	if err := s.DB().QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", scope.ProjectID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	observe := func(at time.Time) (bool, int64) {
		t.Helper()
		var head int64
		var expired bool
		if err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", scope.ProjectID).Scan(&head); err != nil {
				return err
			}
			var err error
			expired, err = s.readSplitInboxSuffixExpiry(ctx, tx, scope, after, head, at.Format(time.RFC3339Nano))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return expired, head
	}
	commitStreamEvent(t, s, scope, "first-unseen-inbox-event")
	cutoff := now.Add(-time.Hour)
	if expired, _ := observe(cutoff); expired {
		t.Fatal("recent first event expired")
	}
	commitStreamEvent(t, s, scope, "second-unseen-inbox-event")
	if expired, head := observe(cutoff); expired || s.inboxSuffixProofs.items[inboxSuffixExpiryKey{project: scope.ProjectID, worker: scope.WorkerID, after: after}].through != head {
		t.Fatal("proof did not include the new visible suffix")
	}
	if expired, _ := observe(now.Add(time.Hour)); !expired {
		t.Fatal("an earlier proof must not suppress natural age expiry")
	}
}

func TestSplitInboxSuffixProofKeepsImportBarriersRecipientScoped(t *testing.T) {
	s, recipient, _ := streamFixture(t)
	ctx := t.Context()
	other := recipient
	other.WorkerID = "other"
	if _, err := s.DB().ExecContext(ctx, "INSERT INTO workers VALUES(?,?,?)", recipient.ProjectID, other.WorkerID, other.WorkerID); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := s.DB().QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", recipient.ProjectID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	_, err := s.Mutate(ctx, recipient, Mutation{Operation: "test.import", Target: "scoped", Key: "scoped", Request: "scoped"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return map[string]string{"id": "scoped"}, AppendInboxResync(ctx, tx, recipient, recipient.WorkerID, 1)
	})
	if err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	for _, tc := range []struct {
		scope Scope
		want  bool
	}{{other, false}, {recipient, true}, {other, false}} {
		if err := s.Read(ctx, tc.scope, func(ctx context.Context, tx *sql.Tx) error {
			var head int64
			if err := tx.QueryRowContext(ctx, "SELECT max(sequence) FROM events WHERE project_id=?", tc.scope.ProjectID).Scan(&head); err != nil {
				return err
			}
			expired, err := s.readSplitInboxSuffixExpiry(ctx, tx, tc.scope, after, head, cutoff)
			if err != nil || expired != tc.want {
				t.Fatalf("worker %q: expired=%v, want %v, error=%v", tc.scope.WorkerID, expired, tc.want, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

type assignmentBoundaryTestSQLiteError int

func (e assignmentBoundaryTestSQLiteError) Code() int     { return int(e) }
func (e assignmentBoundaryTestSQLiteError) Error() string { return "fixture SQLite read failure" }

func TestAssignmentBoundaryReadErrorPreservesOperationalFaults(t *testing.T) {
	invalid := assignmentEventUnavailable()
	for _, tc := range []struct {
		name    string
		err     error
		wantRaw bool
	}{
		{"memory pressure", assignmentBoundaryTestSQLiteError(sqlite3.SQLITE_NOMEM), true},
		{"extended IO error", assignmentBoundaryTestSQLiteError(sqlite3.SQLITE_IOERR_READ), true},
		{"extended busy", assignmentBoundaryTestSQLiteError(sqlite3.SQLITE_BUSY_SNAPSHOT), true},
		{"cancelled", context.Canceled, true},
		{"wrong schema", assignmentBoundaryTestSQLiteError(sqlite3.SQLITE_ERROR), false},
		{"corrupt", assignmentBoundaryTestSQLiteError(sqlite3.SQLITE_CORRUPT), false},
		{"missing cutover", sql.ErrNoRows, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("fixture cutover read: %w", tc.err)
			want := invalid
			if tc.wantRaw {
				want = err
			}
			if got := assignmentBoundaryReadError(err, invalid); got != want {
				t.Fatalf("boundary classified %v as %v, want %v", tc.err, got, want)
			}
		})
	}
}

func TestImportSummaryDoesNotExpireUnrelatedInboxReplay(t *testing.T) {
	for _, mode := range []struct {
		name             string
		split, addressed bool
	}{
		{"plain-other", false, false}, {"split-other", true, false},
		{"plain-addressed", false, true}, {"split-addressed", true, true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			s, scope, _ := streamFixture(t)
			position := messageReplayPosition{}
			if mode.split {
				commitStreamEvent(t, s, scope, "baseline")
				if err := s.DB().QueryRow("SELECT max(sequence) FROM events WHERE project_id=?", scope.ProjectID).Scan(&position.inbox); err != nil {
					t.Fatal(err)
				}
			}
			recipient := "other-worker"
			if mode.addressed {
				recipient = scope.WorkerID
			}
			_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.import", Target: "import", Key: "import", Request: "import"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
				if err := AppendEvent(ctx, tx, scope, CoordinationImportedEvent, scope.ProjectID, 1, map[string]int{"messages": 1}); err != nil {
					return nil, err
				}
				return struct{}{}, AppendInboxResync(ctx, tx, scope, recipient, 1)
			})
			if err != nil {
				t.Fatal(err)
			}
			cutoff := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
			page, err := s.readMessageEventsAtCutoff(t.Context(), scope, position, 10, mode.split, func() string { return cutoff })
			if mode.addressed {
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != "resync_required" {
					t.Fatalf("addressed barrier did not expire: %+v %v", page, err)
				}
			} else if err != nil || len(page.Items) != 0 {
				t.Fatalf("unrelated import affected inbox replay: %+v %v", page, err)
			}
		})
	}
}
