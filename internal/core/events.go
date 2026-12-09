package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const messageFeed = "events:incoming-messages:"
const inboxResyncEvent = "inbox.resync"
const assignmentEventKinds = "'job.assigned','job.unassigned'"

func messageReplayCutoff() string {
	return time.Now().UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339Nano)
}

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
func (s *Store) MessageEventCursor(ctx context.Context, tx *sql.Tx, scope Scope, assignmentAfter ...string) (string, error) {
	if scope.WorkerID == "" {
		return "", Fail("validation_failed", "Select a worker for incoming message events.", 400)
	}
	var sequence int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", scope.ProjectID).Scan(&sequence); err != nil {
		return "", storageError(err)
	}
	position := messageReplayPosition{inbox: sequence, assignment: sequence}
	if len(assignmentAfter) > 0 {
		old, err := s.messageReplayPosition(scope, assignmentAfter[0], true)
		if err != nil {
			return "", err
		}
		if old.inbox > sequence {
			return "", Fail("validation_failed", "The event cursor is ahead of this project's history.", 400)
		}
		if old.assignment < sequence {
			// The new snapshot covers inbox messages, but cannot reconcile
			// expired assignment attention on the caller's behalf.
			expired, err := messageReplayAssignmentExpired(ctx, tx, scope, old.assignment, sequence, messageReplayCutoff())
			if err != nil {
				return "", storageError(err)
			}
			if expired {
				return "", assignmentReplayExpired()
			}
		}
		position.assignment = old.assignment
	}
	return s.messageReplayCursor(scope, position), nil
}

const assignmentExpiryProbeLimit = 64

const assignmentExpiryAgeBaseSQL = `SELECT sequence>? AND sequence<=? AS in_gap
	FROM events INDEXED BY ` + eventAssignmentExpiryIndexName + `
	WHERE project_id=? AND json_extract(payload_json,'$.recipient_worker_id')=?
		AND julianday(created_at)<julianday(?) AND event_type IN (` + assignmentEventKinds + `)`

const assignmentExpiryAgeOrderSQL = ` ORDER BY julianday(created_at),sequence`
const assignmentExpiryAgeSQL = assignmentExpiryAgeBaseSQL + assignmentExpiryAgeOrderSQL
const assignmentExpiryAgeDeltaSQL = assignmentExpiryAgeBaseSQL +
	` AND julianday(created_at)>=julianday(?)` + assignmentExpiryAgeOrderSQL

const assignmentExpiryProbeSQL = `SELECT coalesce(max(in_gap),0),count(*) FROM (` +
	assignmentExpiryAgeSQL + ` LIMIT ?)`

const assignmentExpirySequenceSQL = `SELECT (julianday(created_at)<julianday(?)) IS TRUE
	FROM events INDEXED BY ` + EventAssignmentIndexName + `
	WHERE project_id=? AND sequence>? AND sequence<=?
		AND event_type IN (` + assignmentEventKinds + `)
		AND json_extract(payload_json,'$.recipient_worker_id')=?
	ORDER BY sequence`

func messageReplayAssignmentExpired(ctx context.Context, tx *sql.Tx, scope Scope, after, through int64, cutoff string) (bool, error) {
	return messageReplayAssignmentExpiredSince(ctx, tx, scope, after, through, cutoff, "")
}

func messageReplayAssignmentExpiredSince(ctx context.Context, tx *sql.Tx, scope Scope, after, through int64, cutoff, provedCutoff string) (bool, error) {
	if after >= through {
		return false, nil
	}
	// Start with a capped age seek. Fresh histories often have no expired rows;
	// a small candidate set proves expiry without rescanning the replay gap on
	// each page. The sequence bounds are applied outside the limited age scan.
	ageQuery, probeQuery := assignmentExpiryAgeSQL, assignmentExpiryProbeSQL
	ageArgs := []any{after, through, scope.ProjectID, scope.WorkerID, cutoff}
	if provedCutoff != "" {
		ageQuery = assignmentExpiryAgeDeltaSQL
		probeQuery = `SELECT coalesce(max(in_gap),0),count(*) FROM (` + assignmentExpiryAgeDeltaSQL + ` LIMIT ?)`
		ageArgs = append(ageArgs, provedCutoff)
	}
	var expired bool
	var candidates int
	if err := tx.QueryRowContext(ctx, probeQuery, append(ageArgs, assignmentExpiryProbeLimit)...).
		Scan(&expired, &candidates); err != nil {
		return false, err
	}
	if expired || candidates < assignmentExpiryProbeLimit {
		return expired, nil
	}
	// A saturated age probe is inconclusive. Race the complete index
	// traversals locally and in fixed steps, under the same read snapshot.
	return assignmentExpiryFallback(ctx, tx, scope, after, through, cutoff, ageQuery, ageArgs)
}

// Each index enumerates one complete side of the range intersection. A hit
// on either is conclusive, as is either side's exhaustion. Alternating fixed
// steps avoids walking a long fresh suffix or a long already-processed aged
// prefix when the other side is small. Readers are stepped synchronously.
func assignmentExpiryFallback(ctx context.Context, tx *sql.Tx, scope Scope, after, through int64, cutoff, ageQuery string, ageArgs []any) (expired bool, resultErr error) {
	closeRows := func(rows *sql.Rows) {
		if err := rows.Close(); err != nil && resultErr == nil {
			expired, resultErr = false, err
		}
	}
	age, err := tx.QueryContext(ctx, ageQuery, ageArgs...)
	if err != nil {
		return false, err
	}
	defer closeRows(age)
	sequence, err := tx.QueryContext(ctx, assignmentExpirySequenceSQL, cutoff, scope.ProjectID, after, through, scope.WorkerID)
	if err != nil {
		return false, err
	}
	defer closeRows(sequence)

	for {
		for _, rows := range [2]*sql.Rows{age, sequence} {
			for i := 0; i < assignmentExpiryProbeLimit; i++ {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				if !rows.Next() {
					return false, rows.Err()
				}
				var hit bool
				if err := rows.Scan(&hit); err != nil {
					return false, err
				}
				if hit {
					return true, nil
				}
			}
		}
	}
}

func assignmentReplayExpired() error {
	return Fail("resync_required", "Assignment replay expired; obtain a new scoped snapshot without assignment_after, then reconcile current worker jobs.", 409)
}

// Position components are ordered: recovery refreshes only the inbox watermark.
type messageReplayPosition struct{ inbox, assignment int64 }

func (s *Store) messageReplayCursor(scope Scope, p messageReplayPosition) string {
	inbox := strconv.FormatInt(p.inbox, 10)
	if p.assignment != p.inbox {
		inbox = "v2:" + inbox + ":" + strconv.FormatInt(p.assignment, 10)
	}
	return s.Cursor(scope, messageFeed+scope.WorkerID, inbox)
}

func (s *Store) messageReplayPosition(scope Scope, cursor string, includeAssignments bool) (messageReplayPosition, error) {
	raw, err := s.ParseCursor(scope, messageFeed+scope.WorkerID, cursor)
	if err != nil {
		return messageReplayPosition{}, err
	}
	invalid := func() (messageReplayPosition, error) {
		return messageReplayPosition{}, Fail("validation_failed", "The event cursor position is invalid for this feed.", 400)
	}
	suffix, split := strings.CutPrefix(raw, "v2:")
	if !split {
		after, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || after < 0 {
			return invalid()
		}
		return messageReplayPosition{inbox: after, assignment: after}, nil
	}
	li, la, found := strings.Cut(suffix, ":")
	i, errI := strconv.ParseInt(li, 10, 64)
	a, errA := strconv.ParseInt(la, 10, 64)
	if !found || errI != nil || errA != nil || a < 0 || a >= i ||
		strconv.FormatInt(i, 10) != li || strconv.FormatInt(a, 10) != la {
		return invalid()
	}
	if !includeAssignments {
		return messageReplayPosition{}, Fail("validation_failed", "Retry with the same event cursor and include_assignments=true to continue assignment recovery.", 400)
	}
	return messageReplayPosition{inbox: i, assignment: a}, nil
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

const (
	messageEventReplaySelect    = `SELECT sequence,project_id,event_type,resource_id,revision,actor_id,payload_json,created_at FROM events WHERE project_id=? AND sequence>?`
	messageEventReplayAddressed = ` AND json_extract(payload_json,'$.recipient_worker_id')=?`
	messageEventReplayPageOrder = " ORDER BY sequence LIMIT ?"
	messageEventLegacyOrigin    = "json_extract(payload_json,'$.origin_kind') IS NULL"
)

func messageEventReplayOrigin(ctx context.Context) string {
	if !IncludesControllerInbox(ctx) {
		return " AND " + messageEventLegacyOrigin
	}
	return ""
}

func assignmentGapReplayQuery(ctx context.Context, scope Scope, position messageReplayPosition, rows int) (string, []any) {
	return messageEventReplaySelect + " AND sequence<=? AND event_type IN (" + assignmentEventKinds + ")" +
			messageEventReplayAddressed + messageEventReplayOrigin(ctx) + messageEventReplayPageOrder,
		[]any{scope.ProjectID, position.assignment, position.inbox, scope.WorkerID, rows}
}

// readMessageEvents rechecks current authorization in the same read transaction
// as both the retained events and the returned watermark.
func (s *Store) readMessageEvents(ctx context.Context, scope Scope, position messageReplayPosition, limit int, includeAssignments bool) (EventPage, error) {
	return s.readMessageEventsAtCutoff(ctx, scope, position, limit, includeAssignments, messageReplayCutoff)
}

func (s *Store) readMessageEventsAtCutoff(ctx context.Context, scope Scope, position messageReplayPosition, limit int, includeAssignments bool, sampleCutoff func() string) (EventPage, error) {
	page := EventPage{Items: make([]Event, 0, limit)}
	err := s.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var head int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence),0) FROM events WHERE project_id=?", scope.ProjectID).Scan(&head); err != nil {
			return err
		}
		if position.inbox > head {
			return Fail("validation_failed", "The event cursor is ahead of this project's history.", 400)
		}
		// Sample once after acquiring the read snapshot. Waiting for admission
		// must not extend replay eligibility.
		cutoff := sampleCutoff()
		// after < max(expired sequence) is equivalent to an expired row in
		// the unseen suffix. Seeking that suffix avoids scanning the complete
		// retained project history on every ordinary current-cursor wait.
		var expired bool
		expiryQuery := "SELECT EXISTS(SELECT 1 FROM events WHERE project_id=? AND sequence>? AND julianday(created_at)<julianday(?)"
		expiryArgs := []any{scope.ProjectID, position.inbox, cutoff}
		if !IncludesControllerInbox(ctx) {
			// A controller-only message cannot consume legacy replay lifetime.
			expiryQuery += " AND (event_type NOT IN ('message.sent','message.seen','message.acknowledged') OR " + messageEventLegacyOrigin + ")"
		}
		if position.assignment < position.inbox {
			var err error
			expired, err = s.readSplitInboxSuffixExpiry(ctx, tx, scope.ProjectID, position.inbox, head, cutoff)
			if err != nil {
				return err
			}
		} else if err := tx.QueryRowContext(ctx, expiryQuery+")", expiryArgs...).Scan(&expired); err != nil {
			return err
		}
		if !expired && position.assignment < position.inbox {
			// The inbox snapshot already covers this gap. Probe only
			// addressed assignment attention here, not the covered inbox.
			var err error
			expired, err = s.readAssignmentGapExpiry(ctx, tx, scope, position.assignment, position.inbox, cutoff)
			if err != nil {
				return err
			}
			if expired && includeAssignments {
				return assignmentReplayExpired()
			}
		}
		if expired {
			if includeAssignments {
				assignmentExpired, err := messageReplayAssignmentExpired(ctx, tx, scope, position.assignment, head, cutoff)
				if err != nil {
					return err
				}
				if assignmentExpired {
					return assignmentReplayExpired()
				}
				return Fail("resync_required", "The inbox replay window expired. On the first scoped inbox snapshot page, set assignment_after to the last processed assignment-aware event cursor. Resume from that page’s event_cursor with include_assignments=true.", 409)
			}
			return Fail("resync_required", "The event replay window expired; obtain a new scoped snapshot.", 409)
		}
		kinds := "'message.sent','message.seen','message.acknowledged','" + inboxResyncEvent + "'"
		if includeAssignments {
			kinds += "," + assignmentEventKinds
		}
		origin := messageEventReplayOrigin(ctx)
		hasAssignment := false
		read := func(query string, args ...any) error {
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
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
					if includeAssignments {
						return Fail("resync_required", "Pending inbox history was imported. On the first scoped inbox snapshot page, set assignment_after to the last processed assignment-aware event cursor. Resume from that page’s event_cursor with include_assignments=true.", 409)
					}
					return Fail("resync_required", "Pending inbox history was imported; obtain a new scoped snapshot.", 409)
				}
				event.Payload, err = messageFeedPayload(event.Type, payload, IncludesControllerInbox(ctx))
				if err != nil {
					return err
				}
				hasAssignment = hasAssignment || event.Type == "job.assigned" || event.Type == "job.unassigned"
				page.Items = append(page.Items, event)
			}
			return rows.Err()
		}
		if position.assignment < position.inbox {
			// Every gap assignment precedes every suffix event. Consume
			// gap rows first, and skip suffix delivery if they already
			// supply the full page and probe. Both reads share this
			// snapshot and the expiry checks above still cover both ranges.
			gap, args := assignmentGapReplayQuery(ctx, scope, position, limit+1)
			if err := read(gap, args...); err != nil {
				return err
			}
		}
		if remaining := limit + 1 - len(page.Items); remaining > 0 {
			suffix := messageEventReplaySelect + " AND event_type IN (" + kinds + ")" + messageEventReplayAddressed + origin + messageEventReplayPageOrder
			if err := read(suffix, scope.ProjectID, position.inbox, scope.WorkerID, remaining); err != nil {
				return err
			}
		}
		page.HasMore = page.HasMore || len(page.Items) > limit
		if len(page.Items) > limit {
			page.Items = page.Items[:limit]
		}
		next := messageReplayPosition{inbox: head, assignment: head}
		if page.HasMore {
			last := page.Items[len(page.Items)-1].Sequence
			next = messageReplayPosition{inbox: max(position.inbox, last), assignment: last}
		}
		page.Cursor = s.messageReplayCursor(scope, next)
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

// ValidMessageReplayID reports whether an ID is readable by the message-event client.
func ValidMessageReplayID(value string) bool {
	if value == "" || len(value) > 128 || !utf8.ValidString(value) || value == "." || value == ".." || strings.ContainsAny(value, "/\\%?#") {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}
