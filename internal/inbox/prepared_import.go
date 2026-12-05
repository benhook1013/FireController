package inbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/coordimportmodel"
	"github.com/benhook1013/FireController/internal/core"
)

type PreparedMessage = coordimportmodel.PreparedMessage

type PreparedMessageSnapshotReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

var preparedMessageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func preparedMessageInvalid() error {
	return core.Fail("validation_failed", "Prepared message snapshot is invalid.", 400)
}
func preparedMessageWorkLimit() error {
	return core.Fail("prepared_import_work_limit", "Prepared inbox history needs more work than one import can safely perform. Submit a smaller selection; if an individual retained conversation still cannot be prepared, ask an operator to inspect its history.", 409)
}

func preparedMessageKey(value string) bool {
	return len(value) <= 200 && utf8.ValidString(value) && strings.TrimSpace(value) != ""
}
func preparedMessageTime(value string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, value)
	return at, len(value) <= 64 && err == nil && (!at.IsZero() || preparedMessageFraction(value) != "")
}

// preparedMessageFraction retains digits beyond Go's nanosecond precision.
func preparedMessageFraction(raw string) string {
	i := strings.IndexAny(raw, ".,")
	if i < 0 {
		return ""
	}
	end := i + 1
	for end < len(raw) && raw[end] >= '0' && raw[end] <= '9' {
		end++
	}
	return strings.TrimRight(raw[i+1:end], "0")
}

// time.Parse retains only nanoseconds. A tie still needs the full fraction of
// the original spelling, compared as digits with insignificant zeroes removed.
func preparedMessageBefore(a time.Time, rawA string, b time.Time, rawB string) bool {
	if !a.Equal(b) {
		return a.Before(b)
	}
	return preparedMessageFraction(rawA) < preparedMessageFraction(rawB)
}

// NormalizePreparedMessage validates without changing original text or times.
// Missing authors must be explicitly mapped by the caller, never inferred here.
func NormalizePreparedMessage(item PreparedMessage) (PreparedMessage, error) {
	if !preparedMessageKey(item.SourceKey) || item.ReplyToSourceKey != "" && (!preparedMessageKey(item.ReplyToSourceKey) || item.ReplyToSourceKey == item.SourceKey) || !preparedMessageID.MatchString(item.SenderWorkerID) || !preparedMessageID.MatchString(item.RecipientWorkerID) || !utf8.ValidString(item.Body) || strings.TrimSpace(item.Body) == "" || len(item.Body) > MaxBodyBytes {
		return PreparedMessage{}, preparedMessageInvalid()
	}
	created, ok := preparedMessageTime(item.CreatedAt)
	if !ok {
		return PreparedMessage{}, preparedMessageInvalid()
	}
	var seen time.Time
	if item.SeenAt != "" {
		seen, ok = preparedMessageTime(item.SeenAt)
		if !ok || preparedMessageBefore(seen, item.SeenAt, created, item.CreatedAt) {
			return PreparedMessage{}, preparedMessageInvalid()
		}
	}
	if item.AcknowledgedAt != "" {
		ack, valid := preparedMessageTime(item.AcknowledgedAt)
		if item.SeenAt == "" || !valid || preparedMessageBefore(ack, item.AcknowledgedAt, seen, item.SeenAt) {
			return PreparedMessage{}, preparedMessageInvalid()
		}
	}
	return item, nil
}

// NormalizeNewPreparedMessage applies the current browser identity and wire
// offset bounds only to newly admitted facts. Retained originals and exact
// replays keep their old canonical bytes, including sub-nanosecond precision.
func NormalizeNewPreparedMessage(item PreparedMessage) (PreparedMessage, error) {
	item, err := NormalizePreparedMessage(item)
	if err != nil {
		return PreparedMessage{}, err
	}
	if !browserConversationID.MatchString(item.SenderWorkerID) || !browserConversationID.MatchString(item.RecipientWorkerID) {
		return PreparedMessage{}, core.Fail("validation_failed", "Prepared messages require browser-compatible worker IDs. Explicitly map any legacy sender or recipient before importing.", 400)
	}
	for _, stamp := range []string{item.CreatedAt, item.SeenAt, item.AcknowledgedAt} {
		if stamp == "" {
			continue
		}
		if len(stamp) < 20 || stamp[13] != ':' || strings.ContainsRune(stamp, ',') {
			return PreparedMessage{}, preparedMessageInvalid()
		}
		if strings.HasSuffix(stamp, "Z") {
			continue
		}
		if len(stamp) < 6 {
			return PreparedMessage{}, preparedMessageInvalid()
		}
		offset := stamp[len(stamp)-6:]
		digit := func(c byte) bool { return c >= '0' && c <= '9' }
		if offset[0] != '+' && offset[0] != '-' || offset[3] != ':' ||
			!digit(offset[1]) || !digit(offset[2]) || !digit(offset[4]) || !digit(offset[5]) ||
			offset[1:3] > "23" || offset[4:6] > "59" {
			return PreparedMessage{}, preparedMessageInvalid()
		}
	}
	return item, nil
}

func preparedMessageSelection(project, message, conversation, reply string, item PreparedMessage) error {
	if !preparedMessageID.MatchString(project) || !browserConversationID.MatchString(message) || !browserConversationID.MatchString(conversation) || reply != "" && !browserConversationID.MatchString(reply) || reply == message || (item.ReplyToSourceKey == "") != (reply == "") {
		return preparedMessageInvalid()
	}
	return nil
}

// PreparedMessageBatch is confined to one preparation transaction and project.
// The importer may append native rows through Insert; it must not edit existing
// message ancestry, conversations, or workers while this proof is live.
type PreparedMessageBatch struct {
	tx                *sql.Tx
	project           string
	reader            PreparedMessageSnapshotReader
	proved            map[preparedProofKey]int64
	frontier          map[preparedProofKey]int64
	uniqueRoots       map[string]bool
	tracked           string
	remainingAncestry *int64
}

const (
	preparedFrontierLimit        = 800
	preparedAncestryVisits int64 = 65_536
)

type preparedProofKey struct {
	conversation, message, first, second string
}

// NewPreparedMessageBatch binds proof reuse to the given transaction and project.
func NewPreparedMessageBatch(tx *sql.Tx, project string) *PreparedMessageBatch {
	return &PreparedMessageBatch{tx: tx, project: project, reader: tx, proved: make(map[preparedProofKey]int64), frontier: make(map[preparedProofKey]int64), uniqueRoots: make(map[string]bool)}
}

// TrackRetained identifies the native IDs that a selected batch may validate.
// Register the selection and its explicit parent references before any reads.
// An ancestry walk can retain proof for those IDs without materializing a
// potentially much larger durable conversation in Go.
func (b *PreparedMessageBatch) TrackRetained(ids []string) error {
	// Admission permits at most 100 selected messages and one parent each.
	if b == nil || b.tx == nil || len(ids) > 200 || b.tracked != "" || len(b.proved) != 0 || len(b.uniqueRoots) != 0 {
		return preparedMessageInvalid()
	}
	for _, id := range ids {
		if !preparedMessageID.MatchString(id) {
			return preparedMessageInvalid()
		}
	}
	if ids == nil {
		ids = []string{}
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	b.tracked = string(encoded)
	remaining := preparedAncestryVisits
	b.remainingAncestry = &remaining
	return nil
}

func preparedKey(conversation, message string, item PreparedMessage) preparedProofKey {
	a, b := item.SenderWorkerID, item.RecipientWorkerID
	if a > b {
		a, b = b, a
	}
	return preparedProofKey{conversation, message, a, b}
}

func (b *PreparedMessageBatch) prove(ctx context.Context, q PreparedMessageSnapshotReader, project, conversation, reference, reply string, sequence int64, item PreparedMessage) (int64, error) {
	key := preparedKey(conversation, reference, item)
	if b != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if previous := b.proved[key]; previous != 0 {
			if sequence != 0 && previous != sequence {
				return 0, preparedMessageInvalid()
			}
			return previous, nil
		}
		if reply != "" {
			if parent := b.proved[preparedKey(conversation, reply, item)]; parent != 0 {
				if sequence <= parent {
					return 0, preparedMessageInvalid()
				}
				return sequence, nil
			}
		}
		q = b.reader
	}
	tracked, cached := "[]", "{}"
	if b != nil && b.tracked != "" {
		tracked = b.tracked
		known := make(map[string]int64)
		for candidate, sequence := range b.proved {
			if candidate.conversation == conversation && candidate.first == key.first && candidate.second == key.second {
				known[candidate.message] = sequence
			}
		}
		for candidate, sequence := range b.frontier {
			if candidate.conversation == conversation && candidate.first == key.first && candidate.second == key.second {
				known[candidate.message] = sequence
			}
		}
		encoded, err := json.Marshal(known)
		if err != nil {
			return 0, err
		}
		cached = string(encoded)
	}
	// A successful graph proof established root uniqueness in this transaction.
	// Subsequent sparse walks still check their ancestry and participants, but
	// need not scan the same conversation range to count its roots again.
	rootProved := b != nil && b.uniqueRoots[conversation]
	var budget *int64
	if b != nil {
		budget = b.remainingAncestry
	}
	sequence, witnessed, nearby, err := preparedMessageGraph(ctx, q, project, conversation, reference, item, tracked, cached, rootProved, b != nil && b.tracked != "", budget)
	if err != nil {
		return 0, err
	}
	if b != nil {
		b.uniqueRoots[conversation] = true
	}
	if b != nil && b.tracked != "" {
		// Graph proof alone never caches the checked row body or receipt.
		for id, at := range witnessed {
			b.proved[preparedKey(conversation, id, item)] = at
		}
		// Sibling branches can share long ancestry through unselected IDs.
		// Keep a bounded mix of near and deeper witnesses from a proved path.
		for id, at := range nearby {
			if len(b.frontier) >= preparedFrontierLimit {
				break
			}
			candidate := preparedKey(conversation, id, item)
			if _, tracked := b.proved[candidate]; !tracked {
				b.frontier[candidate] = at
			}
		}

	}
	return sequence, nil
}

// preparedMessageGraph follows strictly decreasing insertion sequences. A
// corrupt cycle terminates as invalid; an absent/foreign ancestor cannot reach
// the one root of this same-project, same-participant conversation.
func preparedMessageGraph(ctx context.Context, q PreparedMessageSnapshotReader, project, conversation, reference string, item PreparedMessage, tracked, cached string, rootProved, cacheFrontier bool, budget *int64) (int64, map[string]int64, map[string]int64, error) {
	// The extra row is lookahead only. Never treat a truncated path as
	// rooted, cache any part of it, or write based on it.
	limit := int64(-1)
	if budget != nil {
		if *budget < 1 {
			return 0, nil, nil, preparedMessageWorkLimit()
		}
		limit = *budget + 1
	}
	var valid bool
	var sequence, visited int64
	var witnessed, nearby string
	// Keep one sample near the verified endpoint as well as the midpoint
	// and shallow prefix. Deep branches may join a long common suffix
	// beyond the midpoint. This still retains at most eight witnesses.
	err := q.QueryRowContext(ctx, `WITH RECURSIVE ancestry(id,sequence,parent,conversation,sender,recipient,depth,valid) AS (
 SELECT id,sequence,reply_to_message_id,conversation_id,sender_worker_id,recipient_worker_id,0,
  typeof(id)='text' AND typeof(sequence)='integer' AND sequence>0 AND typeof(conversation_id)='text' AND typeof(sender_worker_id)='text' AND typeof(recipient_worker_id)='text' AND (reply_to_message_id IS NULL OR typeof(reply_to_message_id)='text')
 FROM inbox_messages WHERE project_id=? AND id=?
 UNION ALL
 SELECT p.id,p.sequence,p.reply_to_message_id,p.conversation_id,p.sender_worker_id,p.recipient_worker_id,a.depth+1,
  typeof(p.id)='text' AND typeof(p.sequence)='integer' AND p.sequence>0 AND p.sequence<a.sequence AND typeof(p.conversation_id)='text' AND typeof(p.sender_worker_id)='text' AND typeof(p.recipient_worker_id)='text' AND (p.reply_to_message_id IS NULL OR typeof(p.reply_to_message_id)='text')
 FROM ancestry a JOIN inbox_messages p ON p.project_id=? AND p.id=a.parent WHERE a.parent IS NOT NULL AND a.valid=1
  AND NOT EXISTS(SELECT 1 FROM cached c WHERE a.id=c.id AND a.sequence=c.sequence)
 LIMIT ?
 ), cached(id,sequence) AS MATERIALIZED (SELECT key,value FROM json_each(?))
 SELECT
 (SELECT count(*) FROM inbox_conversations WHERE project_id=? AND id=?)=1
 AND CASE WHEN ? THEN 1 ELSE (SELECT count(*) FROM (SELECT 1 FROM inbox_messages WHERE project_id=? AND conversation_id=? AND reply_to_message_id IS NULL LIMIT 2))=1 END
 AND (EXISTS(SELECT 1 FROM ancestry a JOIN inbox_conversations c ON c.project_id=? AND c.id=? AND c.root_message_id=a.id WHERE a.parent IS NULL)
   OR EXISTS(SELECT 1 FROM ancestry a JOIN cached c ON a.id=c.id AND a.sequence=c.sequence))
 AND NOT EXISTS(SELECT 1 FROM ancestry WHERE valid<>1 OR conversation<>? OR NOT ((sender=? AND recipient=?) OR (sender=? AND recipient=?)))
 AND (SELECT count(*) FROM workers WHERE project_id=? AND id=?)=1
 AND (SELECT count(*) FROM workers WHERE project_id=? AND id=?)=1,
 COALESCE((SELECT MAX(sequence) FROM ancestry WHERE valid=1),0),
 (SELECT json_group_object(id,sequence) FROM ancestry WHERE id IN (SELECT value FROM json_each(?))),
 CASE WHEN ? THEN (SELECT json_group_object(id,sequence) FROM ancestry
  CROSS JOIN (SELECT max(depth) AS last FROM ancestry) d
  WHERE depth IN (0,1,2,3,8,max(128,d.last/2),max(0,d.last-max(8,d.last/8)),max(0,d.last-min(128,max(8,d.last/8))))) ELSE '{}' END, (SELECT count(*) FROM ancestry)`,
		project, reference, project, limit, cached,
		project, conversation, rootProved, project, conversation, project, conversation, conversation,
		item.SenderWorkerID, item.RecipientWorkerID, item.RecipientWorkerID, item.SenderWorkerID,
		project, item.SenderWorkerID, project, item.RecipientWorkerID, tracked, cacheFrontier).Scan(&valid, &sequence, &witnessed, &nearby, &visited)
	if err != nil {
		return 0, nil, nil, err
	}
	if budget != nil {
		if visited > *budget {
			*budget = 0
			return 0, nil, nil, preparedMessageWorkLimit()
		}
		*budget -= visited
	}
	if !valid {
		return 0, nil, nil, preparedMessageInvalid()
	}
	var proved map[string]int64
	if err := json.Unmarshal([]byte(witnessed), &proved); err != nil {
		return 0, nil, nil, err
	}
	var frontier map[string]int64
	if err := json.Unmarshal([]byte(nearby), &frontier); err != nil {
		return 0, nil, nil, err
	}
	return sequence, proved, frontier, nil
}

// InsertPreparedMessage writes historical native rows only. The caller owns
// authorization, source mappings, transaction rollback, and any import event.
// Historical sends/handling do not emit message events, receipts, or hints.
func InsertPreparedMessage(ctx context.Context, tx *sql.Tx, projectID, messageID, conversationID, replyID string, item PreparedMessage) error {
	return insertPreparedMessage(ctx, tx, projectID, messageID, conversationID, replyID, item, nil)
}

// Insert appends one prepared message without skipping per-row admission.
func (b *PreparedMessageBatch) Insert(ctx context.Context, messageID, conversationID, replyID string, item PreparedMessage) error {
	return insertPreparedMessage(ctx, b.tx, b.project, messageID, conversationID, replyID, item, b)
}

func insertPreparedMessage(ctx context.Context, tx *sql.Tx, projectID, messageID, conversationID, replyID string, item PreparedMessage, batch *PreparedMessageBatch) error {
	if ctx == nil || tx == nil {
		return preparedMessageInvalid()
	}
	item, err := NormalizeNewPreparedMessage(item)
	if err != nil {
		return err
	}
	if err = preparedMessageSelection(projectID, messageID, conversationID, replyID, item); err != nil {
		return err
	}
	for _, worker := range []string{item.SenderWorkerID, item.RecipientWorkerID} {
		if err = core.CheckWorker(ctx, tx, projectID, worker); err != nil {
			return err
		}
	}
	if item.AcknowledgedAt == "" {
		if err = core.CheckActiveWorker(ctx, tx, projectID, item.RecipientWorkerID); err != nil {
			return err
		}
	}
	var parentSequence int64
	if replyID == "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO inbox_conversations(project_id,id,root_message_id) VALUES(?,?,?)`, projectID, conversationID, messageID); err != nil {
			return err
		}
	} else {
		parentSequence, err = batch.prove(ctx, tx, projectID, conversationID, replyID, "", 0, item)
		if err != nil {
			return err
		}
		if batch != nil {
			batch.proved[preparedKey(conversationID, replyID, item)] = parentSequence
		}
	}
	var parent any
	if replyID != "" {
		parent = replyID
	}
	var sequence int64
	if err = tx.QueryRowContext(ctx, `INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at) VALUES(?,?,?,?,?,?,?,?) RETURNING sequence`, projectID, messageID, conversationID, item.SenderWorkerID, item.RecipientWorkerID, parent, item.Body, item.CreatedAt).Scan(&sequence); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO inbox_recipient_state(project_id,message_id,worker_id,seen,acknowledged,revision) VALUES(?,?,?,?,?,1)`, projectID, messageID, item.RecipientWorkerID, item.SeenAt != "", item.AcknowledgedAt != "")
	// A new root is proved from stored rows on first use. A new reply extends
	// its proven parent only after both native inserts have succeeded.
	if err == nil && batch != nil && replyID != "" && sequence > parentSequence {
		batch.proved[preparedKey(conversationID, messageID, item)] = sequence
	}
	return err
}

// ValidatePreparedMessageSnapshot checks immutable originals and source graph,
// allowing only monotone native receipt evolution after the imported flags.
func ValidatePreparedMessageSnapshot(ctx context.Context, q PreparedMessageSnapshotReader, projectID, messageID, conversationID, replyID string, item PreparedMessage) error {
	return validatePreparedMessageSnapshot(ctx, q, projectID, messageID, conversationID, replyID, item, nil)
}

// ValidateSnapshot checks the full original and recipient state for one row.
func (b *PreparedMessageBatch) ValidateSnapshot(ctx context.Context, messageID, conversationID, replyID string, item PreparedMessage) error {
	if b.tx == nil {
		return preparedMessageInvalid()
	}
	return validatePreparedMessageSnapshot(ctx, b.reader, b.project, messageID, conversationID, replyID, item, b)
}

func validatePreparedMessageSnapshot(ctx context.Context, q PreparedMessageSnapshotReader, projectID, messageID, conversationID, replyID string, item PreparedMessage, batch *PreparedMessageBatch) error {
	if ctx == nil || q == nil {
		return preparedMessageInvalid()
	}
	item, err := NormalizePreparedMessage(item)
	if err != nil {
		return err
	}
	if err = preparedMessageSelection(projectID, messageID, conversationID, replyID, item); err != nil {
		return err
	}
	var sender, recipient, body, created, parent, conversation string
	var typed bool
	var count, sequence int64
	err = q.QueryRowContext(ctx, `SELECT sequence,conversation_id,sender_worker_id,recipient_worker_id,COALESCE(reply_to_message_id,''),body,created_at,
 typeof(sequence)='integer' AND typeof(project_id)='text' AND typeof(id)='text' AND typeof(conversation_id)='text' AND typeof(sender_worker_id)='text' AND typeof(recipient_worker_id)='text' AND (reply_to_message_id IS NULL OR typeof(reply_to_message_id)='text') AND typeof(body)='text' AND typeof(created_at)='text',
 (SELECT count(*) FROM inbox_messages WHERE project_id=? AND id=?)
 FROM inbox_messages WHERE project_id=? AND id=?`, projectID, messageID, projectID, messageID).Scan(&sequence, &conversation, &sender, &recipient, &parent, &body, &created, &typed, &count)
	if err != nil {
		return err
	}
	if !typed || count != 1 || sequence < 1 || conversation != conversationID || sender != item.SenderWorkerID || recipient != item.RecipientWorkerID || parent != replyID || body != item.Body || created != item.CreatedAt {
		return preparedMessageInvalid()
	}
	if _, err = batch.prove(ctx, q, projectID, conversationID, messageID, replyID, sequence, item); err != nil {
		return err
	}
	var seen, ack, revision, states int64
	var worker string
	err = q.QueryRowContext(ctx, `SELECT worker_id,seen,acknowledged,revision,(SELECT count(*) FROM inbox_recipient_state WHERE project_id=? AND message_id=?) FROM inbox_recipient_state WHERE project_id=? AND message_id=? AND typeof(project_id)='text' AND typeof(message_id)='text' AND typeof(worker_id)='text' AND typeof(seen)='integer' AND typeof(acknowledged)='integer' AND typeof(revision)='integer'`, projectID, messageID, projectID, messageID).Scan(&worker, &seen, &ack, &revision, &states)
	if err != nil {
		return err
	}
	if states != 1 || worker != item.RecipientWorkerID || seen < 0 || seen > 1 || ack < 0 || ack > seen || item.SeenAt != "" && seen != 1 || item.AcknowledgedAt != "" && ack != 1 {
		return preparedMessageInvalid()
	}
	// Native transitions never increment an already-satisfied receipt. Starting
	// unread can reach ack directly (revision2) or through seen (revision3).
	expected := int64(1)
	if item.SeenAt == "" && seen == 1 {
		expected++
	}
	if item.AcknowledgedAt == "" && ack == 1 && item.SeenAt != "" {
		expected++
	}
	if revision != expected && !(item.SeenAt == "" && ack == 1 && revision == 3) {
		return preparedMessageInvalid()
	}
	if batch != nil {
		batch.proved[preparedKey(conversationID, messageID, item)] = sequence
	}
	return nil
}
