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
	assignments := len(includeAssignments) > 0 && includeAssignments[0]
	return streamWithPosition(s, ctx, scope, cursor,
		messageNotificationTopic(scope, assignments, IncludesControllerInbox(ctx)),
		func(cursor string) (messageReplayPosition, error) {
			return s.messageReplayPosition(scope, cursor, assignments)
		},
		func(after messageReplayPosition) (streamEventPage, error) {
			page, err := s.readMessageEvents(ctx, scope, after, limit, assignments)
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

// Optional tracking must not hold transport progress until disconnection.
const streamContactTrackerTimeout = 10 * time.Millisecond

func (s *Store) streamEvents(ctx context.Context, scope Scope, cursor, feed string, topic messageTopic, read func(int64) (streamEventPage, error), heartbeat func() error, heartbeatInterval time.Duration) error {
	return streamWithPosition(s, ctx, scope, cursor, topic,
		func(cursor string) (int64, error) { return s.eventPosition(scope, feed, cursor) },
		read, heartbeat, heartbeatInterval)
}

func streamWithPosition[P any](s *Store, ctx context.Context, scope Scope, cursor string, topic messageTopic, position func(string) (P, error), read func(P) (streamEventPage, error), heartbeat func() error, heartbeatInterval time.Duration) error {
	after, err := position(cursor)
	if err != nil {
		return err
	}
	waiter, release, err := s.addEventWaiter(scope, topic)
	if err != nil {
		return err
	}
	defer release()
	contactCtx := ctx
	if scope.workerContact == nil {
		// Own only registrations recovered by this stream. A registration
		// already in scope remains owned by its caller's lifetime.
		var cancelContact context.CancelFunc
		contactCtx, cancelContact = context.WithCancel(ctx)
		defer cancelContact()
	}
	observeContact := func() {
		if scope.workerContact == nil {
			trackerWait, cancel := workerContactBudget(contactCtx, streamContactTrackerTimeout, ctx.Done(), nil)
			defer cancel()
			// A successful authorized transport contact can recover admission
			// after temporary pressure without erasing the coverage gap.
			scope.workerContact = s.observeWorkerContactWithAdmission(trackerWait, contactCtx, scope)
			return
		}
		// Skipping a contended refresh must not detach the caller's
		// registration or hold replay/heartbeats until disconnect.
		trackerWait, cancel := workerContactBudget(contactCtx, streamContactTrackerTimeout, ctx.Done(), scope.workerContact.lifetime.Done())
		defer cancel()
		s.touchWorkerContactWithAdmission(trackerWait, contactCtx, scope, time.Now)
	}
	heartbeats := time.NewTicker(heartbeatInterval)
	defer heartbeats.Stop()
	initial := true
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := read(after)
		// The read layer can classify an interrupted snapshot as a storage
		// error. At the stream boundary, a canceled caller owns termination.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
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
			after, err = position(cursor)
			if err != nil {
				return err
			}
			// A busy stream may deliver pages without waiting for a heartbeat.
			// Count successful non-empty deliveries, never attempted ones.
			if page.count > 0 {
				observeContact()
			}
		}
		initial = false
		if page.hasMore {
			continue
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-waiter.ready:
				goto read
			case <-heartbeats.C:
				// Check current authorization, without replay/domain scans, and
				// close the read transaction before touching a slow transport.
				err = s.Read(ctx, scope, func(context.Context, *sql.Tx) error { return nil })
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				if err != nil {
					return err
				}
				if err = heartbeat(); err != nil {
					return err
				}
				observeContact()
			}
		}
	read:
	}
}
