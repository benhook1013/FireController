// Package inbox implements project-scoped durable messages and explicit receipt state.
package inbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/apiroutes"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/strictjson"
)

const (
	MaxBodyBytes = 16 << 10
	PreviewRunes = 160
)

// Register adds the messages API to the shared authenticated application mux.
func Register(mux apiroutes.Registrar, store *core.Store) {
	h := &handler{store: store}
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/messages", h.send)
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/messages/{message_id}", originRead(h.readMessage))
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/messages/{message_id}/delivery", originRead(h.readDelivery))
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/inbox/{worker_id}", originRead(h.list))
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/outbox/{worker_id}", originRead(h.listOutbox))
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/inbox/{worker_id}/snapshot", originRead(h.snapshot))
	apiroutes.Client(mux).HandleFunc("GET /api/v1/projects/{project_id}/conversations/{conversation_id}", originRead(h.conversation))
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/messages/{message_id}/seen", h.seen)
	apiroutes.Client(mux).HandleFunc("POST /api/v1/projects/{project_id}/messages/{message_id}/ack", h.ack)
}

type handler struct{ store *core.Store }

type sendRequest struct {
	RecipientWorkerID string `json:"recipient_worker_id"`
	Body              string `json:"body"`
	ReplyToMessageID  string `json:"reply_to_message_id,omitempty"`
}

type receipt struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	Outcome        string `json:"outcome"`
}

func (h *handler) send(w http.ResponseWriter, r *http.Request) {
	scope, err := h.store.Scope(r, "write")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if scope.WorkerID == "" {
		core.WriteError(w, core.Fail("validation_failed", "Select a sender with X-FC-Worker.", http.StatusBadRequest))
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request sendRequest
	if err := core.ReadJSON(w, r, &request); err != nil {
		core.WriteError(w, err)
		return
	}
	if !cleanID(request.RecipientWorkerID) || (request.ReplyToMessageID != "" && !cleanID(request.ReplyToMessageID)) || strings.TrimSpace(request.Body) == "" || len(request.Body) > MaxBodyBytes || !utf8.ValidString(request.Body) {
		core.WriteError(w, core.Fail("validation_failed", "Provide a recipient, a nonempty body of at most 16 KiB, and an optional message ID to reply to.", http.StatusBadRequest))
		return
	}
	key, err := mutationKey(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	result, err := h.store.Mutate(r.Context(), scope, core.Mutation{Operation: "messages.send", Target: "collection", Key: key, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		if err := core.CheckActiveWorker(ctx, tx, scope.ProjectID, scope.WorkerID); err != nil {
			return nil, err
		}
		if err := core.CheckActiveWorker(ctx, tx, scope.ProjectID, request.RecipientWorkerID); err != nil {
			return nil, err
		}
		id := core.NewID("msg")
		conversationID := core.NewID("conv")
		if request.ReplyToMessageID != "" {
			var origin string
			if err := tx.QueryRowContext(ctx, "SELECT conversation_id,origin_kind FROM inbox_messages WHERE project_id=? AND id=?", scope.ProjectID, request.ReplyToMessageID).Scan(&conversationID, &origin); err != nil {
				return nil, missing(err)
			}
			if origin == "controller" {
				return nil, core.Fail("controller_message_one_way", "Controller notifications cannot receive replies; use normal project coordination for follow-up.", 409)
			}
		} else {
			if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_conversations(project_id,id,root_message_id) VALUES(?,?,?)", scope.ProjectID, conversationID, id); err != nil {
				return nil, err
			}
		}
		var reply any
		if request.ReplyToMessageID != "" {
			reply = request.ReplyToMessageID
		}
		var messageSequence int64
		if err := tx.QueryRowContext(ctx, "INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at) VALUES(?,?,?,?,?,?,?,?) RETURNING sequence", scope.ProjectID, id, conversationID, scope.WorkerID, request.RecipientWorkerID, reply, request.Body, time.Now().UTC().Format(time.RFC3339Nano)).Scan(&messageSequence); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_recipient_state(project_id,message_id,worker_id) VALUES(?,?,?)", scope.ProjectID, id, request.RecipientWorkerID); err != nil {
			return nil, err
		}
		sentSequence, err := core.AppendEventSequence(ctx, tx, scope, "message.sent", id, 1, map[string]string{"conversation_id": conversationID, "sender_worker_id": scope.WorkerID, "recipient_worker_id": request.RecipientWorkerID})
		if err != nil {
			return nil, err
		}
		if sentSequence < 1 {
			return nil, workerCreationInvalid()
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_worker_creation(message_sequence,sent_sequence) VALUES(?,?)", messageSequence, sentSequence); err != nil {
			return nil, err
		}
		return receipt{ID: id, ConversationID: conversationID, Outcome: "sent"}, nil
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusCreated, json.RawMessage(result))
}

type inboxItem struct {
	OriginKind        string `json:"origin_kind,omitempty"`
	ID                string `json:"id"`
	ConversationID    string `json:"conversation_id"`
	SenderWorkerID    string `json:"sender_worker_id"`
	RecipientWorkerID string `json:"recipient_worker_id"`
	Preview           string `json:"preview"`
	PreviewTruncated  bool   `json:"preview_truncated"`
	Seen              bool   `json:"seen"`
	Acknowledged      bool   `json:"acknowledged"`
	CreatedAt         string `json:"created_at"`
	sequence          int64
}

type inboxPage struct {
	Items   []inboxItem `json:"items"`
	Cursor  string      `json:"cursor,omitempty"`
	HasMore bool        `json:"has_more"`
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	h.listMessages(w, r, incomingMessages)
}

func (h *handler) listMessages(w http.ResponseWriter, r *http.Request, direction messageDirection) {
	scope, err := h.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed", "limit", "cursor", "unread", "unacknowledged", "newest"); err != nil {
		core.WriteError(w, err)
		return
	}
	unread, err := boolFilter(r, "unread")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	unacknowledged, err := boolFilter(r, "unacknowledged")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	workerID := r.PathValue("worker_id")
	newest, err := boolFilter(r, "newest")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	filter := originFilter(r.Context(), inboxOrderFilter(workerID, unread, unacknowledged, newest))
	if direction == outgoingMessages {
		filter = "outbox:" + strings.TrimPrefix(filter, "inbox:")
	}
	limit, after, err := h.page(r, scope, filter)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	var page inboxPage
	err = h.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		if err := checkInboxWorker(ctx, tx, scope.ProjectID, workerID); err != nil {
			return err
		}
		var err error
		page, err = h.messagePage(ctx, tx, scope, workerID, unread, unacknowledged, newest, filter, limit, after, direction)
		return err
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, page)
}

type inboxSnapshot struct {
	Inbox       inboxPage `json:"inbox"`
	EventCursor string    `json:"event_cursor"`
}

func (h *handler) snapshot(w http.ResponseWriter, r *http.Request) {
	scope, err := h.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	workerID := r.PathValue("worker_id")
	if scope.WorkerID == "" || workerID != scope.WorkerID {
		core.WriteError(w, core.Fail("forbidden", "Select this inbox recipient with X-FC-Worker.", http.StatusForbidden))
		return
	}
	query, err := core.QueryKeys(r, "validation_failed", "limit", "cursor", "unread", "unacknowledged", "newest", "assignment_after")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	var assignmentAfter []string
	if encoded, present := query["assignment_after"]; present {
		if encoded[0] == "" || query.Get("cursor") != "" {
			core.WriteError(w, core.Fail("validation_failed", "Use assignment_after only on the first page of an assignment recovery snapshot.", http.StatusBadRequest))
			return
		}
		assignmentAfter = encoded
	}
	unread, err := boolFilter(r, "unread")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	unacknowledged, err := boolFilter(r, "unacknowledged")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	newest, err := boolFilter(r, "newest")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	filter := originFilter(r.Context(), inboxOrderFilter(workerID, unread, unacknowledged, newest))
	limit, after, err := h.page(r, scope, filter)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	var result inboxSnapshot
	err = h.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		if err := checkInboxWorker(ctx, tx, scope.ProjectID, workerID); err != nil {
			return err
		}
		page, err := h.inboxPage(ctx, tx, scope, workerID, unread, unacknowledged, newest, filter, limit, after)
		if err != nil {
			return err
		}
		cursor, err := h.store.MessageEventCursor(ctx, tx, scope, assignmentAfter...)
		if err != nil {
			return err
		}
		result = inboxSnapshot{Inbox: page, EventCursor: cursor}
		return nil
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, result)
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkInboxWorker(ctx context.Context, db queryer, projectID, workerID string) error {
	var exists int
	if err := db.QueryRowContext(ctx, "SELECT 1 FROM workers WHERE project_id=? AND id=?", projectID, workerID).Scan(&exists); err != nil {
		return missing(err)
	}
	return nil
}

func (h *handler) inboxPage(ctx context.Context, db queryer, scope core.Scope, workerID string, unread, unacknowledged, newest bool, filter string, limit int, after int64) (inboxPage, error) {
	return h.messagePage(ctx, db, scope, workerID, unread, unacknowledged, newest, filter, limit, after, incomingMessages)
}

// A missing receipt may denote a predecessor worker send, but after the
// cutover the row distinguishes a native send from an explicit historical import.
var workerCreationEvidenceSQL = `CASE
 WHEN m.origin_kind='worker' AND wc.sent_sequence IS NULL
 AND NOT EXISTS(SELECT 1 FROM metadata WHERE key='` + WorkerCreationCutoverKey + `'
  AND CAST(CAST(value AS INTEGER) AS TEXT)=value AND m.sequence<=CAST(value AS INTEGER))
 THEN NULL
 WHEN m.origin_kind='worker' AND wc.sent_sequence=0
 AND EXISTS(SELECT 1 FROM events e WHERE e.project_id=m.project_id AND e.resource_id=m.id AND e.event_type='message.sent')
 THEN NULL
 WHEN wc.sent_sequence>0 THEN (
  SELECT e.payload_json FROM events e WHERE e.sequence=wc.sent_sequence
   AND e.project_id=m.project_id AND e.resource_id=m.id AND e.event_type='message.sent'
   AND typeof(e.revision)='integer' AND e.revision=1
   AND CASE WHEN typeof(e.payload_json)='text' AND octet_length(e.payload_json)<=` + strconv.Itoa(core.MaxEventPayloadBytes) + `*octet_length('a') THEN
    CASE WHEN json_valid(e.payload_json) THEN
     json_type(e.payload_json,'$.origin_kind') IS NULL
     AND json_type(e.payload_json,'$.recipient_worker_id')='text' AND json_extract(e.payload_json,'$.recipient_worker_id')=m.recipient_worker_id
     AND json_type(e.payload_json,'$.sender_worker_id')='text' AND json_extract(e.payload_json,'$.sender_worker_id')=m.sender_worker_id
     AND json_type(e.payload_json,'$.conversation_id')='text' AND json_extract(e.payload_json,'$.conversation_id')=m.conversation_id
    END
   END
 )
 ELSE '' END`

// SQLite verifies the indexed row binding and limits the encoded bytes.
// Before using a proof, Go must agree that the bounded JSON is unambiguous.
func validMessageSendEvidence(payload string) bool {
	return len(payload) > 0 && len(payload) <= core.MaxEventPayloadBytes && strictjson.Validate([]byte(payload)) == nil
}

func validWorkerSendEvidence(payload sql.NullString) bool {
	return payload.Valid && (payload.String == "" || validMessageSendEvidence(payload.String))
}

// A Controller notice is the only message and the root of its conversation.
const controllerRootValidSQL = `CASE WHEN m.origin_kind='controller' THEN m.reply_to_message_id IS NULL AND EXISTS (
	SELECT 1 FROM inbox_conversations c WHERE c.project_id=m.project_id AND c.id=m.conversation_id AND c.root_message_id=m.id
	AND NOT EXISTS (SELECT 1 FROM inbox_messages x WHERE x.project_id=m.project_id AND x.conversation_id=m.conversation_id AND x.id<>m.id)
) ELSE 1 END`

// Retained timestamps have a 64-byte UTF-8 wire bound. SQLite's storage
// encoding can use up to twice those bytes; validate the original text in Go.
const storedMessageCreatedAtSQL = `CASE WHEN typeof(m.created_at)='text' AND length(CAST(m.created_at AS BLOB))<=128 THEN m.created_at END`

func messagePageSQL(ctx context.Context, projectID, workerID string, unread, unacknowledged, newest bool, limit int, after int64, direction messageDirection) (string, []any) {
	workerColumn := "m.recipient_worker_id"
	if direction == outgoingMessages {
		workerColumn = "m.sender_worker_id"
	}
	projected := unread || unacknowledged
	query := `SELECT m.sequence,m.id,m.conversation_id,COALESCE(m.sender_worker_id,''),m.recipient_worker_id,CASE WHEN typeof(m.body)='text' THEN m.body END,` + storedMessageCreatedAtSQL + `,s.seen,s.acknowledged,m.origin_kind,CASE WHEN typeof(s.revision)='integer' THEN s.revision END,` + workerCreationEvidenceSQL + "," + controllerRootValidSQL
	if projected {
		query += ",m.outbox_state"
	}
	query += ` FROM inbox_messages m LEFT JOIN inbox_recipient_state s ON s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=m.recipient_worker_id LEFT JOIN inbox_worker_creation wc ON wc.message_sequence=m.sequence WHERE m.project_id=? AND ` + workerColumn + `=?`
	args := []any{projectID, workerID}
	if direction == outgoingMessages && projected {
		// Sender-scoped pages cannot include Controller-origin messages.
		if unread {
			query += " AND " + outboxUnreadWhere
		} else {
			query += " AND " + outboxUnacknowledgedWhere
		}
	} else {
		if projected {
			// Keep projection 0 selectable: the join below refuses missing
			// receipt state instead of making those messages disappear.
			if unread {
				query += " AND " + recipientUnreadWhere
			} else {
				query += " AND " + recipientPendingWhere
			}
		}
		if !core.IncludesControllerInbox(ctx) {
			query += " AND " + recipientWorkerOnlyWhere
		}
	}
	if after > 0 {
		if newest {
			query += " AND m.sequence<?"
		} else {
			query += " AND m.sequence>?"
		}
		args = append(args, after)
	}
	if newest {
		query += " ORDER BY m.sequence DESC LIMIT ?"
	} else {
		query += " ORDER BY m.sequence ASC LIMIT ?"
	}
	args = append(args, limit+1)
	return query, args
}

func (h *handler) messagePage(ctx context.Context, db queryer, scope core.Scope, workerID string, unread, unacknowledged, newest bool, filter string, limit int, after int64, direction messageDirection) (inboxPage, error) {
	projected := unread || unacknowledged
	query, args := messagePageSQL(ctx, scope.ProjectID, workerID, unread, unacknowledged, newest, limit, after, direction)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return inboxPage{}, err
	}
	defer rows.Close()
	page := inboxPage{Items: make([]inboxItem, 0, limit)}
	for rows.Next() {
		var item inboxItem
		var body string
		var projection int
		var nativeSend sql.NullString
		var controllerRootValid bool
		var revision sql.NullInt64
		fields := []any{&item.sequence, &item.ID, &item.ConversationID, &item.SenderWorkerID, &item.RecipientWorkerID, &body, &item.CreatedAt, &item.Seen, &item.Acknowledged, &item.OriginKind, &revision, &nativeSend, &controllerRootValid}
		if projected {
			fields = append(fields, &projection)
		}
		if err := rows.Scan(fields...); err != nil {
			return inboxPage{}, storedMessagesUnavailable(direction)
		}
		item.OriginKind = wireOrigin(item.OriginKind)
		valid := validStoredInbox(item, body, workerID)
		if direction == outgoingMessages {
			valid = item.SenderWorkerID == workerID && validStoredRecipientID(item.RecipientWorkerID) && validStoredInbox(item, body, item.RecipientWorkerID)
		}
		valid = valid && controllerRootValid && validWorkerSendEvidence(nativeSend) && revision.Valid && validReceiptRevision(item.OriginKind, nativeSend.String != "", item.Seen, item.Acknowledged, revision.Int64)
		if projected {
			expected := 1
			if item.Acknowledged {
				expected = 3
			} else if item.Seen {
				expected = 2
			}
			valid = valid && projection == expected
		}
		if !valid {
			return inboxPage{}, storedMessagesUnavailable(direction)
		}
		item.Preview, item.PreviewTruncated = preview(body)
		page.Items = append(page.Items, item)
	}
	if err := rows.Err(); err != nil {
		return inboxPage{}, err
	}
	if len(page.Items) > limit {
		page.HasMore = true
		page.Items = page.Items[:limit]
		page.Cursor = h.store.Cursor(scope, filter, strconv.FormatInt(page.Items[len(page.Items)-1].sequence, 10))
	}
	return page, nil
}

type message struct {
	OriginKind        string `json:"origin_kind,omitempty"`
	ID                string `json:"id"`
	ConversationID    string `json:"conversation_id"`
	SenderWorkerID    string `json:"sender_worker_id"`
	RecipientWorkerID string `json:"recipient_worker_id"`
	ReplyToMessageID  string `json:"reply_to_message_id,omitempty"`
	Body              string `json:"body"`
	CreatedAt         string `json:"created_at"`
	sequence          int64
}

type conversationPage struct {
	ConversationID string    `json:"conversation_id"`
	RootMessageID  string    `json:"root_message_id"`
	Items          []message `json:"items"`
	Cursor         string    `json:"cursor,omitempty"`
	HasMore        bool      `json:"has_more"`
}

func (h *handler) conversation(w http.ResponseWriter, r *http.Request) {
	scope, err := h.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed", "limit", "cursor"); err != nil {
		core.WriteError(w, err)
		return
	}
	id := r.PathValue("conversation_id")
	filter := originFilter(r.Context(), "conversation:"+id)
	limit, after, err := h.page(r, scope, filter)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	page := conversationPage{ConversationID: id, Items: make([]message, 0, limit)}
	if err := h.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		var invalidRoot bool
		var rootOrigin string
		// A missing or misplaced root is inconsistent storage, not a missing
		// conversation. Apply origin visibility only after checking the root.
		if err := tx.QueryRowContext(ctx, `SELECT c.root_message_id, COALESCE(m.origin_kind,''),
		m.id IS NULL OR m.origin_kind IS NULL OR m.origin_kind NOT IN ('worker','controller')
		OR (m.origin_kind='worker' AND m.sender_worker_id IS NULL)
		OR (m.origin_kind='controller' AND (m.sender_worker_id IS NOT NULL OR EXISTS (
		    SELECT 1 FROM inbox_messages x WHERE x.project_id=c.project_id AND x.conversation_id=c.id AND x.id<>m.id)))
		FROM inbox_conversations c LEFT JOIN inbox_messages m ON m.project_id=c.project_id AND m.id=c.root_message_id AND m.conversation_id=c.id AND m.reply_to_message_id IS NULL
		WHERE c.project_id=? AND c.id=?`, scope.ProjectID, id).Scan(&page.RootMessageID, &rootOrigin, &invalidRoot); err != nil {
			return missing(err)
		}
		if invalidRoot {
			return core.Fail("storage_unavailable", "Stored conversation origin is unavailable.", 500)
		}
		if rootOrigin == "controller" && !core.IncludesControllerInbox(ctx) {
			return missing(sql.ErrNoRows)
		}
		rows, err := tx.QueryContext(ctx, `SELECT sequence,id,conversation_id,COALESCE(sender_worker_id,''),recipient_worker_id,COALESCE(reply_to_message_id,''),
		 CASE WHEN origin_kind<>'controller' OR (typeof(body)='text' AND octet_length(body)<=?*octet_length('a')) THEN body END,
		 created_at,origin_kind FROM inbox_messages WHERE project_id=? AND conversation_id=?`+originSQL(ctx, "")+" AND sequence>? ORDER BY sequence ASC LIMIT ?", MaxBodyBytes, scope.ProjectID, id, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item message
			var body sql.NullString
			if err := rows.Scan(&item.sequence, &item.ID, &item.ConversationID, &item.SenderWorkerID, &item.RecipientWorkerID, &item.ReplyToMessageID, &body, &item.CreatedAt, &item.OriginKind); err != nil {
				return err
			}
			item.OriginKind = wireOrigin(item.OriginKind)
			if !validMessageOrigin(item.OriginKind, item.SenderWorkerID) || item.OriginKind == "controller" && (item.ID != page.RootMessageID || item.ReplyToMessageID != "") {
				return core.Fail("storage_unavailable", "Stored conversation origin is unavailable.", 500)
			}
			if !body.Valid || item.OriginKind == "controller" && !validStoredBody(body.String) {
				return core.Fail("storage_unavailable", "Stored conversation content is unavailable.", 500)
			}
			item.Body = body.String
			page.Items = append(page.Items, item)
		}
		return rows.Err()
	}); err != nil {
		core.WriteError(w, err)
		return
	}
	if len(page.Items) > limit {
		page.HasMore = true
		page.Items = page.Items[:limit]
		page.Cursor = h.store.Cursor(scope, filter, strconv.FormatInt(page.Items[len(page.Items)-1].sequence, 10))
	}
	core.WriteJSON(w, http.StatusOK, page)
}

func (h *handler) seen(w http.ResponseWriter, r *http.Request) { h.transition(w, r, false) }
func (h *handler) ack(w http.ResponseWriter, r *http.Request)  { h.transition(w, r, true) }

func (h *handler) transition(w http.ResponseWriter, r *http.Request, ack bool) {
	scope, err := h.store.Scope(r, "write")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var request struct {
		WorkerID string `json:"worker_id,omitempty"`
	}
	var input struct {
		WorkerID json.RawMessage `json:"worker_id,omitempty"`
	}
	var body any = &input
	if !ack {
		body = &struct{}{}
	}
	if err := core.ReadJSON(w, r, body); err != nil {
		core.WriteError(w, err)
		return
	}
	if input.WorkerID != nil && (json.Unmarshal(input.WorkerID, &request.WorkerID) != nil || !cleanID(request.WorkerID)) {
		core.WriteError(w, core.Fail("validation_failed", "An explicit worker_id must identify the message recipient.", http.StatusBadRequest))
		return
	}
	recipientWorker := scope.WorkerID
	if request.WorkerID != "" {
		recipientWorker = request.WorkerID
	}
	if !cleanID(recipientWorker) {
		core.WriteError(w, core.Fail("validation_failed", "Select the recipient with X-FC-Worker or an explicit worker_id for acknowledgement.", http.StatusBadRequest))
		return
	}
	onBehalf := recipientWorker != scope.WorkerID
	if onBehalf {
		if scope.WorkerID == "" {
			core.WriteError(w, core.Fail("validation_failed", "Select the acting worker with X-FC-Worker for acknowledgement on behalf of another recipient.", http.StatusBadRequest))
			return
		}
		scope = scope.RequireAdministration()
	}
	id := r.PathValue("message_id")
	operation, outcome := "messages.seen", "seen"
	if ack {
		operation, outcome = "messages.ack", "acknowledged"
	}
	key, err := mutationKey(r)
	if err != nil {
		core.WriteError(w, err)
		return
	}
	result, err := h.store.Mutate(r.Context(), scope, core.Mutation{Operation: operation, Target: id, Key: key, Request: request}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		if onBehalf {
			if err := h.store.RequireProjectManagementTx(ctx, tx, scope); err != nil {
				return nil, err
			}
		}
		var conversationID, recipient, origin string
		var nativeSend sql.NullString
		var validRoot bool
		if err := tx.QueryRowContext(ctx, "SELECT m.conversation_id,m.recipient_worker_id,m.origin_kind,"+workerCreationEvidenceSQL+","+controllerRootValidSQL+" FROM inbox_messages m LEFT JOIN inbox_worker_creation wc ON wc.message_sequence=m.sequence WHERE m.project_id=? AND m.id=?", scope.ProjectID, id).Scan(&conversationID, &recipient, &origin, &nativeSend, &validRoot); err != nil {
			return nil, missing(err)
		}
		if recipient != recipientWorker {
			return nil, core.Fail("forbidden", "Only the message recipient can change receipt state.", http.StatusForbidden)
		}
		if !validRoot {
			return nil, core.Fail("storage_unavailable", "Stored message receipt is unavailable.", 500)
		}
		var seen, acknowledged bool
		var storedRevision sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT seen,acknowledged,CASE WHEN typeof(revision)='integer' THEN revision END FROM inbox_recipient_state WHERE project_id=? AND message_id=? AND worker_id=?", scope.ProjectID, id, recipientWorker).Scan(&seen, &acknowledged, &storedRevision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, core.Fail("storage_unavailable", "Stored message receipt is unavailable.", 500)
			}
			return nil, err
		}
		revision := storedRevision.Int64
		if !validWorkerSendEvidence(nativeSend) || !storedRevision.Valid || !validReceiptRevision(origin, nativeSend.String != "", seen, acknowledged, revision) {
			return nil, core.Fail("storage_unavailable", "Stored message receipt is unavailable.", 500)
		}

		if (ack && acknowledged) || (!ack && seen) {
			return receipt{ID: id, ConversationID: conversationID, Outcome: "unchanged"}, nil
		}
		acknowledged = acknowledged || ack
		if _, err := tx.ExecContext(ctx, "UPDATE inbox_recipient_state SET seen=1,acknowledged=?,revision=revision+1 WHERE project_id=? AND message_id=? AND worker_id=?", acknowledged, scope.ProjectID, id, recipientWorker); err != nil {
			return nil, err
		}
		payload := map[string]string{"conversation_id": conversationID, "recipient_worker_id": recipientWorker}
		if origin == "controller" {
			payload["origin_kind"] = "controller"
		}
		if onBehalf {
			payload["actor_worker_id"] = scope.WorkerID
		}
		if err := core.AppendEvent(ctx, tx, scope, "message."+outcome, id, revision+1, payload); err != nil {
			return nil, err
		}
		return receipt{ID: id, ConversationID: conversationID, Outcome: outcome}, nil
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	core.WriteJSON(w, http.StatusOK, json.RawMessage(result))
}

func (h *handler) page(r *http.Request, scope core.Scope, filter string) (int, int64, error) {
	limit, err := core.PageLimit(r)
	if err != nil {
		return 0, 0, err
	}
	after, err := h.store.ParseCursor(scope, filter, r.URL.Query().Get("cursor"))
	if err != nil {
		return 0, 0, err
	}
	var sequence int64
	if after != "" {
		sequence, err = strconv.ParseInt(after, 10, 64)
		if err != nil || sequence < 1 {
			return 0, 0, core.Fail("validation_failed", "Use a valid cursor from this list.", http.StatusBadRequest)
		}
	}
	return limit, sequence, nil
}

func cleanID(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && len(value) <= 256
}

func validStoredRecipientID(value string) bool {
	return cleanID(value) && utf8.ValidString(value)
}

func mutationKey(r *http.Request) (string, error) {
	return core.IdempotencyKey(r, "validation_failed")
}

func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return core.Fail("not_found", "The selected resource does not exist in this project.", http.StatusNotFound)
	}
	return err
}

func preview(body string) (string, bool) {
	runes := []rune(body)
	if len(runes) > PreviewRunes {
		return string(runes[:PreviewRunes]), true
	}
	return body, false
}

func boolFilter(r *http.Request, key string) (bool, error) {
	values, present := r.URL.Query()[key]
	if !present {
		return false, nil
	}
	if len(values) == 1 {
		switch values[0] {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
	}
	return false, core.Fail("validation_failed", "Inbox filters must be true or false.", http.StatusBadRequest)
}

// readMessage reads one immutable body without loading a conversation or changing
// recipient receipt state. Project read authority matches conversation reads.
func (h *handler) readMessage(w http.ResponseWriter, r *http.Request) {
	scope, err := h.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var value message
	var body, createdAt sql.NullString
	var controllerRootValid bool
	err = h.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT m.id,m.conversation_id,COALESCE(m.sender_worker_id,''),m.recipient_worker_id,COALESCE(m.reply_to_message_id,''),CASE WHEN typeof(m.body)='text' AND octet_length(m.body)<=?*octet_length('a') THEN m.body END,`+storedMessageCreatedAtSQL+`,m.origin_kind,
			`+controllerRootValidSQL+`
			FROM inbox_messages m WHERE m.project_id=? AND m.id=?`+originSQL(ctx, "m."), MaxBodyBytes, scope.ProjectID, r.PathValue("message_id")).Scan(&value.ID, &value.ConversationID, &value.SenderWorkerID, &value.RecipientWorkerID, &value.ReplyToMessageID, &body, &createdAt, &value.OriginKind, &controllerRootValid)
		if err != nil {
			return selectedMessageReadError(err)
		}
		return nil
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if !controllerRootValid || !cleanID(value.ConversationID) || !utf8.ValidString(value.ConversationID) {
		core.WriteError(w, core.Fail("storage_unavailable", "Stored message conversation is unavailable.", http.StatusInternalServerError))
		return
	}
	value.OriginKind = wireOrigin(value.OriginKind)
	if !validMessageOrigin(value.OriginKind, value.SenderWorkerID) {
		core.WriteError(w, core.Fail("storage_unavailable", "Stored message origin is unavailable.", 500))
		return
	}
	if !validStoredRecipientID(value.RecipientWorkerID) {
		core.WriteError(w, core.Fail("storage_unavailable", "Stored message recipient is unavailable.", http.StatusInternalServerError))
		return
	}
	if !body.Valid || !validStoredBody(body.String) {
		core.WriteError(w, core.Fail("storage_unavailable", "Stored message body is unavailable.", http.StatusInternalServerError))
		return
	}
	if _, valid := preparedMessageTime(createdAt.String); !createdAt.Valid || !valid {
		core.WriteError(w, core.Fail("storage_unavailable", "Stored message timestamp is unavailable.", http.StatusInternalServerError))
		return
	}
	value.Body, value.CreatedAt = body.String, createdAt.String
	core.WriteJSON(w, http.StatusOK, value)
}

type messageDelivery struct {
	OriginKind        string `json:"origin_kind,omitempty"`
	ID                string `json:"id"`
	SenderWorkerID    string `json:"sender_worker_id"`
	RecipientWorkerID string `json:"recipient_worker_id"`
	Seen              bool   `json:"seen"`
	Acknowledged      bool   `json:"acknowledged"`
}

func validReceiptRevision(origin string, nativeSend, seen, acknowledged bool, revision int64) bool {
	if (origin == "controller" || nativeSend) && seen && revision == 1 {
		return false
	}
	return revision >= 1 && revision <= 3 && (seen || revision == 1) &&
		(!acknowledged || seen) && (acknowledged || revision <= 2)
}

// Delivery is an explicit project read, independent of the reading worker. A
// missing receipt is inconsistent storage, never evidence of an unread message.
func (h *handler) readDelivery(w http.ResponseWriter, r *http.Request) {
	scope, err := h.store.Scope(r, "read")
	if err != nil {
		core.WriteError(w, err)
		return
	}
	if _, err := core.QueryKeys(r, "validation_failed"); err != nil {
		core.WriteError(w, err)
		return
	}
	var value messageDelivery
	var nativeSend sql.NullString
	var validRoot sql.NullBool
	var seen, acknowledged sql.NullBool
	var revision sql.NullInt64
	err = h.store.Read(r.Context(), scope, func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT m.id,COALESCE(m.sender_worker_id,''),m.recipient_worker_id,s.seen,s.acknowledged,CASE WHEN typeof(s.revision)='integer' THEN s.revision END,m.origin_kind,`+workerCreationEvidenceSQL+","+controllerRootValidSQL+` FROM inbox_messages m LEFT JOIN inbox_recipient_state s ON s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=m.recipient_worker_id LEFT JOIN inbox_worker_creation wc ON wc.message_sequence=m.sequence WHERE m.project_id=? AND m.id=?`+originSQL(ctx, "m."), scope.ProjectID, r.PathValue("message_id")).Scan(&value.ID, &value.SenderWorkerID, &value.RecipientWorkerID, &seen, &acknowledged, &revision, &value.OriginKind, &nativeSend, &validRoot)
		if err != nil {
			return selectedMessageReadError(err)
		}
		return nil
	})
	if err != nil {
		core.WriteError(w, err)
		return
	}
	value.OriginKind = wireOrigin(value.OriginKind)
	if !seen.Valid || !acknowledged.Valid || !revision.Valid || !validWorkerSendEvidence(nativeSend) || !validRoot.Valid || !validRoot.Bool || !validReceiptRevision(value.OriginKind, nativeSend.String != "", seen.Bool, acknowledged.Bool, revision.Int64) || !cleanID(value.ID) || !utf8.ValidString(value.ID) || !validMessageOrigin(value.OriginKind, value.SenderWorkerID) || !validStoredRecipientID(value.RecipientWorkerID) {
		core.WriteError(w, core.Fail("storage_unavailable", "Stored message delivery is unavailable.", http.StatusInternalServerError))
		return
	}
	value.Seen, value.Acknowledged = seen.Bool, acknowledged.Bool
	core.WriteJSON(w, http.StatusOK, value)
}

// Keep selected body and delivery reads consistent without turning an ordinary
// missing resource into a storage failure.
func selectedMessageReadError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return missing(err)
	}
	return core.NormalizeStorageError(err)
}
