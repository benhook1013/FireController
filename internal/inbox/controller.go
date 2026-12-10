package inbox

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
)

func originRead(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", core.InboxOriginHeader)
		next(w, r.WithContext(core.WithControllerInbox(r.Context(), core.RequestsControllerInbox(r))))
	}
}
func originFilter(ctx context.Context, filter string) string {
	if core.IncludesControllerInbox(ctx) {
		return filter + ":origin=controller-v1"
	}
	return filter
}
func originSQL(ctx context.Context, prefix string) string {
	if core.IncludesControllerInbox(ctx) {
		return ""
	}
	return " AND " + prefix + "origin_kind='worker'"
}
func wireOrigin(stored string) string {
	if stored == "worker" {
		return ""
	}
	return stored
}
func validMessageOrigin(origin, sender string) bool {
	return origin == "controller" && sender == "" || origin == "" && cleanID(sender) && utf8.ValidString(sender)
}

// Bound stored bytes before JSON parsing in every supported SQLite encoding.
var controllerNoticeSendEvidenceSQL = `SELECT count(*),COALESCE(min(CASE
 WHEN typeof(payload_json)='text' AND octet_length(payload_json)<=` + strconv.Itoa(core.MaxEventPayloadBytes) + `*octet_length('a')
 AND typeof(sequence)='integer' AND sequence>0
 AND typeof(revision)='integer' AND revision=1
 AND typeof(created_at)='text' AND octet_length(created_at)<=64
 THEN CASE WHEN julianday(created_at) IS NOT NULL AND json_valid(payload_json)
 THEN json_extract(payload_json,'$.origin_kind') IS 'controller'
  AND json_extract(payload_json,'$.sender_worker_id') IS ''
  AND json_extract(payload_json,'$.recipient_worker_id') IS ?
  AND json_extract(payload_json,'$.conversation_id') IS ?
 ELSE 0 END ELSE 0 END),0),
 max(CASE WHEN typeof(actor_id)='text' AND octet_length(actor_id)<=256 THEN actor_id END),
 max(CASE WHEN typeof(payload_json)='text' AND octet_length(payload_json)<=` + strconv.Itoa(core.MaxEventPayloadBytes) + `*octet_length('a') THEN payload_json END),
 max(CASE WHEN typeof(created_at)='text' AND octet_length(created_at)<=64 THEN created_at END)
 FROM (SELECT sequence,actor_id,revision,payload_json,created_at FROM events
       WHERE project_id=? AND resource_id=? AND event_type='message.sent' LIMIT 2)`

// PublishControllerMessage is for trusted internal producers using the context
// and transaction of their owning Store write callback, so live hints follow
// commit. On a non-nil error, return it from the owning write callback so
// any staged notice rows and events are rolled back together.
// Keys must include a stable, producer-owned namespace; retries
// retain the same key across acting credentials. Empty ID with nil error means
// a retired recipient was skipped.
// Scope retains the actual service actor; it does not impersonate a worker.
func PublishControllerMessage(ctx context.Context, tx *sql.Tx, scope core.Scope, key, recipientWorkerID, body string) (string, error) {
	return publishControllerMessage(ctx, tx, scope, key, recipientWorkerID, body, true, nil)
}

// PublishControllerMessageOnce is for a trusted observation with an immutable
// project-wide event key but mutable presentation or routing. A replay keeps
// the first message body and recipient.
// Producers whose keys identify immutable content use PublishControllerMessage.
func PublishControllerMessageOnce(ctx context.Context, tx *sql.Tx, scope core.Scope, key, recipientWorkerID, body string) (string, error) {
	return publishControllerMessage(ctx, tx, scope, key, recipientWorkerID, body, false, nil)
}

// PublishControllerMessageForEvent binds a stable project-wide event key to
// immutable content. Resolve the current recipient only on first delivery;
// replay verifies the original message and leaves it with that recipient.
func PublishControllerMessageForEvent(ctx context.Context, tx *sql.Tx, scope core.Scope, key, body string, selectRecipient func() (string, error)) (string, error) {
	if selectRecipient == nil {
		return "", core.Fail("validation_failed", "Controller notification input is invalid.", 400)
	}
	return publishControllerMessage(ctx, tx, scope, key, "", body, true, selectRecipient)
}

func publishControllerMessage(ctx context.Context, tx *sql.Tx, scope core.Scope, key, recipientWorkerID, body string, matchBody bool, selectRecipient func() (string, error)) (string, error) {
	matchRecipient := matchBody && selectRecipient == nil
	if ctx == nil || tx == nil || !cleanID(scope.ProjectID) || !validReplayActor(scope.PrincipalID) || selectRecipient == nil && !core.ValidMessageReplayID(recipientWorkerID) || len(key) < 1 || len(key) > 512 || !utf8.ValidString(key) || strings.TrimSpace(key) != key || strings.TrimSpace(body) == "" || len(body) > MaxBodyBytes || !utf8.ValidString(body) {
		return "", core.Fail("validation_failed", "Controller notification input is invalid.", 400)
	}
	if err := core.RequireCommitAwareWrite(ctx, tx); err != nil {
		return "", err
	}
	identity := []string{scope.ProjectID, recipientWorkerID, key}
	if !matchRecipient {
		identity = []string{scope.ProjectID, key}
	}
	framed, _ := json.Marshal(identity)
	digest := sha256.Sum256(framed)
	suffix := hex.EncodeToString(digest[:16])
	id, conversation := "msg_"+suffix, "conv_"+suffix
	var storedConversation, storedRecipient, origin string
	var storedBody, storedCreatedAt, sender, reply sql.NullString
	var seen, acknowledged sql.NullBool
	var revision sql.NullInt64
	var validRoot bool
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN typeof(m.body)='text' AND octet_length(m.body)<=?*octet_length('a') THEN m.body END,
	 CASE WHEN typeof(m.created_at)='text' AND octet_length(m.created_at)<=128 THEN m.created_at END,
	 m.conversation_id,m.recipient_worker_id,m.origin_kind,m.sender_worker_id,m.reply_to_message_id,`+controllerRootValidSQL+`,
	 CASE WHEN typeof(s.seen)='integer' AND s.seen IN (0,1) THEN s.seen END,
	 CASE WHEN typeof(s.acknowledged)='integer' AND s.acknowledged IN (0,1) THEN s.acknowledged END,
	 CASE WHEN typeof(s.revision)='integer' THEN s.revision END
	 FROM inbox_messages m LEFT JOIN inbox_recipient_state s ON s.project_id=m.project_id AND s.message_id=m.id AND s.worker_id=m.recipient_worker_id
	 WHERE m.project_id=? AND m.id=?`, MaxBodyBytes, scope.ProjectID, id).Scan(&storedBody, &storedCreatedAt, &storedConversation, &storedRecipient, &origin, &sender, &reply, &validRoot, &seen, &acknowledged, &revision)
	if err == nil {
		if storedConversation != conversation || (matchRecipient && storedRecipient != recipientWorkerID) || origin != "controller" || sender.Valid || reply.Valid {
			return "", core.Fail("idempotency_conflict", "The Controller notification key already identifies different immutable content.", 409)
		}
		_, validTime := preparedMessageTime(storedCreatedAt.String)
		if !core.ValidMessageReplayID(storedRecipient) || !storedBody.Valid || !validStoredBody(storedBody.String) || !storedCreatedAt.Valid || !validTime {
			return "", core.Fail("storage_unavailable", "Stored Controller notification content is unavailable.", http.StatusInternalServerError)
		}
		if matchBody && storedBody.String != body {
			return "", core.Fail("idempotency_conflict", "The Controller notification key already identifies different immutable content.", 409)
		}
		if !validRoot || !seen.Valid || !acknowledged.Valid || !revision.Valid || !validReceiptRevision(origin, false, seen.Bool, acknowledged.Bool, revision.Int64) {
			return "", core.Fail("storage_unavailable", "Stored Controller notification delivery is unavailable.", http.StatusInternalServerError)
		}
		// The exact retry keeps the original actor and does not recreate history.
		// Before reporting success, verify the one committed send for this notice.
		var total int
		var valid bool
		var sendActor, sendPayload, sendAt sql.NullString
		if err := tx.QueryRowContext(ctx, controllerNoticeSendEvidenceSQL,
			storedRecipient, conversation, scope.ProjectID, id).Scan(&total, &valid, &sendActor, &sendPayload, &sendAt); err != nil {
			return "", err
		}
		_, timeErr := time.Parse(time.RFC3339Nano, sendAt.String)
		if total != 1 || !valid || !sendActor.Valid || !validReplayActor(sendActor.String) || !sendPayload.Valid || !validMessageSendEvidence(sendPayload.String) || !sendAt.Valid || timeErr != nil {
			return "", core.Fail("storage_unavailable", "Stored Controller notification delivery is unavailable.", http.StatusInternalServerError)
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if selectRecipient != nil {
		recipientWorkerID, err = selectRecipient()
		if err != nil || recipientWorkerID == "" {
			return "", err
		}
		if !core.ValidMessageReplayID(recipientWorkerID) {
			return "", core.Fail("validation_failed", "Controller notification input is invalid.", 400)
		}
	}
	if err = core.CheckActiveWorker(ctx, tx, scope.ProjectID, recipientWorkerID); err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Code == "worker_retired" {
			return "", nil
		}
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO inbox_conversations(project_id,id,root_message_id) VALUES(?,?,?)`, scope.ProjectID, conversation, id); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at,origin_kind) VALUES(?,?,?,NULL,?,NULL,?,?,'controller')`, scope.ProjectID, id, conversation, recipientWorkerID, body, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO inbox_recipient_state(project_id,message_id,worker_id) VALUES(?,?,?)`, scope.ProjectID, id, recipientWorkerID); err != nil {
		return "", err
	}
	if err = core.AppendEvent(ctx, tx, scope, "message.sent", id, 1, map[string]string{"conversation_id": conversation, "recipient_worker_id": recipientWorkerID, "sender_worker_id": "", "origin_kind": "controller"}); err != nil {
		return "", err
	}
	return id, nil
}
