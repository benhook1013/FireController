package core

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

func commitAssignmentEvent(t *testing.T, s *Store, scope Scope, recipient, key string, rollback bool) {
	t.Helper()
	_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.assignment", Target: key, Key: key, Request: key}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		if err := AppendEvent(ctx, tx, scope, "job.assigned", key, 2, map[string]string{"recipient_worker_id": recipient, "sender_worker_id": "dispatcher"}); err != nil {
			return nil, err
		}
		if rollback {
			return nil, errors.New("synthetic rollback")
		}
		return map[string]string{"id": key}, nil
	})
	if (err != nil) != rollback {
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
			delivery <- page
			return nil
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
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || streamSlots(s) != 0 {
		t.Fatal("assignment stream cancellation retained a subscription", err)
	}
	selected, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0, true)
	if err != nil || len(selected.Items) != 1 || selected.Items[0].Type != "job.assigned" {
		t.Fatal("durable assignment replay failed", selected, err)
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

// job.ready is returned only to readers that ask for it, so clients built
// before it existed never see an event type they would reject.
func TestReadyEventsOnlyReachReadersThatSelectThem(t *testing.T) {
	s, scope, cursor := streamFixture(t)
	_, err := s.Mutate(t.Context(), scope, Mutation{Operation: "test.ready", Target: "ready", Key: "ready", Request: "ready"}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		if err := AppendEvent(ctx, tx, scope, "job.ready", "job-ready", 3, map[string]string{"recipient_worker_id": scope.WorkerID, "sender_worker_id": "dispatcher"}); err != nil {
			return nil, err
		}
		return map[string]string{"id": "ready"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	assignments, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0, true)
	if err != nil || len(assignments.Items) != 0 {
		t.Fatal("assignment-only readers received job.ready", assignments, err)
	}
	ready, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0, true, true)
	if err != nil || len(ready.Items) != 1 || ready.Items[0].Type != "job.ready" || ready.Items[0].ResourceID != "job-ready" {
		t.Fatal("ready readers missed job.ready", ready, err)
	}
	if !strings.Contains(string(ready.Items[0].Payload), `"sender_worker_id":"dispatcher"`) {
		t.Fatal("job.ready lost its sender", string(ready.Items[0].Payload))
	}
	readyOnly, err := s.MessageEvents(t.Context(), scope, cursor, 10, 0, false, true)
	if err != nil || len(readyOnly.Items) != 0 {
		t.Fatal("ready without assignments selected job.ready", readyOnly, err)
	}
}
