package core

import (
	"context"
	"database/sql"
	"time"
)

// StreamMessageEvents uses commit notifications as coalesced hints and durable
// reads as delivery authority. Callbacks run after read transactions finish.
// Returning from a callback does not acknowledge processing on the client's behalf.
// Assignment attention is opt-in and shares the same selected-worker cursor.
func (s *Store) StreamMessageEvents(ctx context.Context, scope Scope, cursor string, limit int, deliver func(EventPage) error, heartbeat func() error, includeAssignments ...bool) error {
	return s.streamMessageEvents(ctx, scope, cursor, limit, deliver, heartbeat, 15*time.Second, includeAssignments...)
}

func (s *Store) streamMessageEvents(ctx context.Context, scope Scope, cursor string, limit int, deliver func(EventPage) error, heartbeat func() error, heartbeatInterval time.Duration, includeAssignments ...bool) error {
	if scope.WorkerID == "" || cursor == "" || limit < 1 || limit > 100 || deliver == nil || heartbeat == nil {
		return Fail("validation_failed", "Use a selected worker, snapshot cursor, limit 1-100 and stream callbacks.", 400)
	}
	assignments, ready := feedSelection(includeAssignments)
	return s.streamEvents(ctx, scope, cursor, messageFeed+scope.WorkerID,
		messageNotificationTopic(scope, assignments),
		func(after int64) (streamEventPage, error) {
			page, err := s.readMessageEvents(ctx, scope, after, limit, assignments, ready)
			return streamEventPage{page.Cursor, page.HasMore, len(page.Items), func() error { return deliver(page) }}, err
		}, heartbeat, heartbeatInterval)
}

// Both feeds share subscription ownership, authorization heartbeats and delivery
// advancement. Typed readers retain each feed's independent wire and filtering.
type streamEventPage struct {
	cursor  string
	hasMore bool
	count   int
	deliver func() error
}

func (s *Store) streamEvents(ctx context.Context, scope Scope, cursor, feed string, topic messageTopic, read func(int64) (streamEventPage, error), heartbeat func() error, heartbeatInterval time.Duration) error {
	after, err := s.eventPosition(scope, feed, cursor)
	if err != nil {
		return err
	}
	waiter, release, err := s.addEventWaiter(scope, topic)
	if err != nil {
		return err
	}
	defer release()
	heartbeats := time.NewTicker(heartbeatInterval)
	defer heartbeats.Stop()
	initial := true
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := read(after)
		if err != nil {
			return err
		}
		if initial || page.count > 0 || page.cursor != cursor {
			if err = page.deliver(); err != nil {
				return err
			}
			// Advance only after delivery. The client still owns its processed
			// cursor and may reconnect with an older one for at-least-once replay.
			cursor = page.cursor
			after, err = s.eventPosition(scope, feed, cursor)
			if err != nil {
				return err
			}
			// A busy stream may deliver pages without waiting for a heartbeat.
			// Count successful non-empty deliveries, never attempted ones.
			if page.count > 0 {
				s.touchWorkerContact(scope)
			}
		}
		initial = false
		if page.hasMore {
			continue
		}
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-waiter.ready:
				goto read
			case <-heartbeats.C:
				// Check current authorization, without replay/domain scans, and
				// close the read transaction before touching a slow transport.
				if err = s.Read(ctx, scope, func(context.Context, *sql.Tx) error { return nil }); err != nil {
					return err
				}
				if err = heartbeat(); err != nil {
					return err
				}
				s.touchWorkerContact(scope)
			}
		}
	read:
	}
}

// hostWakeAttentionTopic is the hint topic for every message.sent and job.ready
// in a project. The host wake stream reads its own filtered projection on
// each hint, through the same subscription and heartbeat path as the
// selected-worker feed.
const hostWakeAttentionTopic = "events:host-wake-attention"

// StreamFeedPage is one durable read of a caller-owned feed projection.
type StreamFeedPage struct {
	Cursor  string
	HasMore bool
	Count   int
	Deliver func() error
}

// StreamHostWakeAttention streams a project-wide attention projection whose
// cursor is signed for feed. read returns the page after a position; it runs
// on every project message.sent or job.ready commit hint, and the shared
// stream loop owns subscription, delivery advancement and heartbeats.
func (s *Store) StreamHostWakeAttention(ctx context.Context, scope Scope, cursor, feed string, read func(after int64) (StreamFeedPage, error), heartbeat func() error) error {
	if scope.ProjectID == "" || cursor == "" || feed == "" || read == nil || heartbeat == nil {
		return Fail("validation_failed", "Use a project, snapshot cursor and stream callbacks.", 400)
	}
	return s.streamEvents(ctx, scope, cursor, feed, messageTopic{project: scope.ProjectID, feed: hostWakeAttentionTopic}, func(after int64) (streamEventPage, error) {
		page, err := read(after)
		return streamEventPage{page.Cursor, page.HasMore, page.Count, page.Deliver}, err
	}, heartbeat, 15*time.Second)
}

// HostWakeStreamFunc serves one host's enrolled Codex attention over the event
// stream. The jobs domain owns the projection and registers it here, so the
// transport (internal/server) needs no dependency on that domain.
type HostWakeStreamFunc func(ctx context.Context, scope Scope, host, cursor string, limit int, deliver func(cursor string, data []byte) error, heartbeat func() error) error

func (s *Store) SetHostWakeStream(f HostWakeStreamFunc) { s.hostWakeStream.Store(&f) }

// HostWakeStream returns the registered host wake projection, or nil.
func (s *Store) HostWakeStream() HostWakeStreamFunc {
	if f := s.hostWakeStream.Load(); f != nil {
		return *f
	}
	return nil
}
