package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"time"
)

const messageFeed = "events:incoming-messages:"
const inboxResyncEvent = "inbox.resync"

// AppendInboxResync invalidates pre-import cursors without representing
// retained historical inbox items as live sends. The marker is never sent as
// an event; it reuses the selected worker's existing snapshot recovery.
func AppendInboxResync(ctx context.Context, tx *sql.Tx, scope Scope, recipient string, importRevision int64) error {
	return AppendEvent(ctx, tx, scope, inboxResyncEvent, recipient, importRevision, struct {
		Recipient string `json:"recipient_worker_id"`
	}{recipient})
}

// MessageEventCursor is taken in the caller's already-authorized snapshot.
// It covers all project changes, including gaps filtered from this worker feed.
func (s *Store) MessageEventCursor(ctx context.Context, tx *sql.Tx, scope Scope) (string, error) {
	if scope.WorkerID == "" {
		return "", Fail("validation_failed", "Select a worker for incoming message events.", 400)
	}
	var sequence int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", scope.ProjectID).Scan(&sequence); err != nil {
		return "", storageError(err)
	}
	return s.Cursor(scope, messageFeed+scope.WorkerID, strconv.FormatInt(sequence, 10)), nil
}

type Event struct {
	Sequence   int64           `json:"sequence"`
	ProjectID  string          `json:"project_id"`
	Type       string          `json:"type"`
	ResourceID string          `json:"resource_id"`
	Revision   int64           `json:"revision"`
	ActorID    string          `json:"actor_id"`
	Payload    json.RawMessage `json:"payload"`
	CreatedAt  string          `json:"created_at"`
}

type EventPage struct {
	Items    []Event `json:"items"`
	Cursor   string  `json:"cursor"`
	HasMore  bool    `json:"has_more"`
	TimedOut bool    `json:"timed_out"`
}

// readMessageEvents rechecks current authorization in the same read transaction
// as both the retained events and the returned watermark.
func (s *Store) readMessageEvents(ctx context.Context, scope Scope, after int64, limit int, includeAssignments bool) (EventPage, error) {
	page := EventPage{Items: make([]Event, 0, limit)}
	err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var head int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", scope.ProjectID).Scan(&head); err != nil {
			return err
		}
		if after > head {
			return Fail("validation_failed", "The event cursor is ahead of this project's history.", 400)
		}
		// after < max(expired sequence) is equivalent to an expired row in
		// the unseen suffix. Seeking that suffix avoids scanning the complete
		// retained project history on every ordinary current-cursor wait.
		var expired bool
		const legacyOrigin = "json_extract(payload_json,'$.origin_kind') IS NULL"
		expiryQuery := "SELECT EXISTS(SELECT 1 FROM events WHERE project_id=? AND sequence>? AND julianday(created_at)<julianday(?)"
		if !IncludesControllerInbox(ctx) {
			// Controller-only events do not wake the legacy feed and cannot
			// consume its replay lifetime while it is waiting.
			expiryQuery += " AND (event_type NOT IN ('message.sent','message.seen','message.acknowledged') OR " + legacyOrigin + ")"
		}
		if err := tx.QueryRowContext(ctx, expiryQuery+")", scope.ProjectID, after, time.Now().UTC().Add(-7*24*time.Hour).Format(time.RFC3339Nano)).Scan(&expired); err != nil {
			return err
		}
		if expired {
			return Fail("resync_required", "The event replay window expired; obtain a new scoped snapshot.", 409)
		}
		kinds := "'message.sent','message.seen','message.acknowledged','" + inboxResyncEvent + "'"
		if includeAssignments {
			kinds += ",'job.assigned','job.unassigned'"
		}
		query := `SELECT sequence,project_id,event_type,resource_id,revision,actor_id,payload_json,created_at FROM events WHERE project_id=? AND sequence>? AND event_type IN (` + kinds + `) AND json_extract(payload_json,'$.recipient_worker_id')=?`
		if !IncludesControllerInbox(ctx) {
			query += " AND " + legacyOrigin
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY sequence LIMIT ?`, scope.ProjectID, after, scope.WorkerID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		hasAssignment := false
		for rows.Next() {
			var event Event
			var payload string
			if err := rows.Scan(&event.Sequence, &event.ProjectID, &event.Type, &event.ResourceID, &event.Revision, &event.ActorID, &payload, &event.CreatedAt); err != nil {
				return err
			}
			if event.Type == inboxResyncEvent {
				if len(page.Items) == limit || hasAssignment {
					// A probe or an assignment-bearing prefix must be delivered
					// before the import barrier. The replacement inbox snapshot
					// can recover inbox items, but it contains no assignments.
					page.HasMore = true
					break
				}
				page = EventPage{}
				return Fail("resync_required", "Pending inbox history was imported; obtain a new scoped snapshot.", 409)
			}
			event.Payload, err = messageFeedPayload(event.Type, payload, IncludesControllerInbox(ctx))
			if err != nil {
				return err
			}
			hasAssignment = hasAssignment || event.Type == "job.assigned" || event.Type == "job.unassigned"
			page.Items = append(page.Items, event)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		page.HasMore = page.HasMore || len(page.Items) > limit
		if len(page.Items) > limit {
			page.Items = page.Items[:limit]
		}
		if page.HasMore {
			head = page.Items[len(page.Items)-1].Sequence
		}
		page.Cursor = s.Cursor(scope, messageFeed+scope.WorkerID, strconv.FormatInt(head, 10))
		return nil
	})
	return page, err
}

// The incoming feed exposes delivery metadata, never extra durable audit facts.
func messageFeedPayload(kind, payload string, controller ...bool) (json.RawMessage, error) {
	var retained map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &retained); err != nil {
		return nil, err
	}
	if raw, present := retained["origin_kind"]; present && string(raw) == "null" {
		// The replay predicate and commit notification already treat null as
		// ordinary unmarked history. Do not expose it as an origin label.
		delete(retained, "origin_kind")
	}
	if raw, present := retained["origin_kind"]; present {
		var origin string
		if len(controller) == 0 || !controller[0] || json.Unmarshal(raw, &origin) != nil || origin != "controller" {
			return nil, Fail("storage_unavailable", "Stored message origin is unavailable.", 500)
		}
	}
	fields := []string{"recipient_worker_id"}
	if len(controller) > 0 && controller[0] {
		fields = append(fields, "origin_kind")
	}
	if kind == "message.sent" || kind == "message.seen" || kind == "message.acknowledged" {
		fields = append(fields, "conversation_id")
	}
	if kind == "message.sent" || kind == "job.assigned" || kind == "job.unassigned" {
		fields = append(fields, "sender_worker_id")
	}
	public := make(map[string]json.RawMessage, len(fields))
	for _, field := range fields {
		if value, ok := retained[field]; ok {
			public[field] = value
		}
	}
	return json.Marshal(public)
}
