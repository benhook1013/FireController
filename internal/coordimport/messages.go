package coordimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/strictjson"
)

const messageSchemaSQL = `CREATE TABLE coordination_import_messages(project_id TEXT NOT NULL,source TEXT NOT NULL,source_key TEXT NOT NULL,message_id TEXT NOT NULL,conversation_id TEXT NOT NULL,reply_message_id TEXT NOT NULL,import_revision INTEGER NOT NULL,item_sha256 TEXT NOT NULL,source_sha256 TEXT NOT NULL,item_json TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(project_id,source,source_key),UNIQUE(project_id,message_id),FOREIGN KEY(project_id,message_id) REFERENCES inbox_messages(project_id,id),FOREIGN KEY(project_id,conversation_id) REFERENCES inbox_conversations(project_id,id),FOREIGN KEY(project_id,import_revision) REFERENCES coordination_import_batches(project_id,revision) DEFERRABLE INITIALLY DEFERRED);`

// MessageSchemaSQL returns the additive v2 table; the v1 schema is unchanged.
func MessageSchemaSQL() string { return messageSchemaSQL }

type messagePlan struct {
	item                    inbox.PreparedMessage
	id, conversation, reply string
	fresh                   bool
	sourceDepth             int
}

type retainedMessage struct {
	item                    inbox.PreparedMessage
	id, conversation, reply string
	revision                int64
}

func readSnapshotMessage(ctx context.Context, q SnapshotReader, project, source, key string, snapshotTx *sql.Tx, inboxVersion int) (retainedMessage, error) {
	return readRetainedMessage(ctx, q, project, source, key, nil, snapshotTx, inboxVersion)
}

func readPreparedMessage(ctx context.Context, q SnapshotReader, project, source, key string, proof *inbox.PreparedMessageBatch) (retainedMessage, error) {
	return readRetainedMessage(ctx, q, project, source, key, proof, nil, inbox.WorkerCreationSchemaVersion)
}

func readRetainedMessage(ctx context.Context, q SnapshotReader, project, source, key string, proof *inbox.PreparedMessageBatch, snapshotTx *sql.Tx, inboxVersion int) (retainedMessage, error) {
	var v retainedMessage
	var id, conversation, reply, body, hash sql.NullString
	err := q.QueryRowContext(ctx, `SELECT
		CASE WHEN typeof(message_id)='text' AND length(CAST(message_id AS BLOB))<=128*`+importStorageTextScale+` THEN message_id END,
		CASE WHEN typeof(conversation_id)='text' AND length(CAST(conversation_id AS BLOB))<=128*`+importStorageTextScale+` THEN conversation_id END,
		CASE WHEN typeof(reply_message_id)='text' AND length(CAST(reply_message_id AS BLOB))<=128*`+importStorageTextScale+` THEN reply_message_id END,
		CASE WHEN typeof(item_json)='text' AND length(CAST(item_json AS BLOB))<=262144*`+importStorageTextScale+` THEN item_json END,
		CASE WHEN typeof(item_sha256)='text' AND length(CAST(item_sha256 AS BLOB))=64*`+importStorageTextScale+` THEN item_sha256 END,import_revision
		FROM coordination_import_messages WHERE project_id COLLATE BINARY=? AND source COLLATE BINARY=? AND source_key COLLATE BINARY=?`, project, source, key).Scan(&id, &conversation, &reply, &body, &hash, &v.revision)
	if err != nil {
		return v, err
	}
	if !id.Valid || !conversation.Valid || !reply.Valid || !body.Valid || !hash.Valid {
		return v, conflict()
	}
	v.id, v.conversation, v.reply = id.String, conversation.String, reply.String
	if err := verifyRetainedMapping(project, source, key, body.String, hash.String, &v); err != nil {
		return v, retainedMessageValidationError(err)
	}
	switch {
	case snapshotTx != nil:
		err = inbox.ValidatePreparedMessageSnapshotEdge(ctx, snapshotTx, project, v.id, v.conversation, v.reply, v.item, inboxVersion)
	case proof != nil:
		err = proof.ValidateSnapshot(ctx, v.id, v.conversation, v.reply, v.item)
	default:
		err = inbox.ValidatePreparedMessageSnapshotAtVersion(ctx, q, project, v.id, v.conversation, v.reply, v.item, inboxVersion)
	}
	if err != nil {
		// Only the provenance lookup's ErrNoRows means a new selection. A mapped
		// message with missing native rows is corruption, never a fresh import.
		return v, retainedMessageValidationError(err)
	}
	return v, nil
}

func retainedMessageValidationError(err error) error {
	var failure *core.Error
	if errors.Is(err, sql.ErrNoRows) || errors.As(err, &failure) && failure.Code == "validation_failed" {
		return conflict()
	}
	return err
}

func verifyRetainedMapping(project, source, key, body, hash string, v *retainedMessage) error {
	if v.revision < 1 || len(body) > 262144 || strictjson.Decode([]byte(body), &v.item) != nil || v.item.SourceKey != key || digest([]byte(body)) != hash || v.id != resourceID(project, source, "message", "", key) {
		return conflict()
	}
	item, err := inbox.NormalizePreparedMessage(v.item)
	if err != nil {
		return err
	}
	normalized, _ := json.Marshal(item)
	if string(normalized) != body {
		return conflict()
	}
	if item.ReplyToSourceKey == "" {
		if v.reply != "" || v.conversation != resourceID(project, source, "conversation", "", key) {
			return conflict()
		}
	} else if v.reply != resourceID(project, source, "message", "", item.ReplyToSourceKey) {
		return conflict()
	}
	return nil
}

// Read only a bounded page of the anchored source chain. The caller already
// proved the full native ancestry of the starting mapping. Exact native reply
// equality for every row makes each source edge a member of that same checked
// native graph, including its unique root and ordered native sequence.
// An invalid retained reply enters as NULL: it cannot extend recursion and
// the existing non-null Go scan rejects it rather than treating it as a root.
const sourceClosurePageSQL = `WITH RECURSIVE path(id,reply,depth) AS (
 SELECT p.message_id,CASE WHEN typeof(p.reply_message_id)='text' AND length(CAST(p.reply_message_id AS BLOB))<=128*` + importStorageTextScale + ` THEN p.reply_message_id END,1
 FROM coordination_import_messages p
 WHERE p.project_id COLLATE BINARY=? AND p.message_id COLLATE BINARY=? AND p.source COLLATE BINARY=?
 UNION ALL
 SELECT p.message_id,CASE WHEN typeof(p.reply_message_id)='text' AND length(CAST(p.reply_message_id AS BLOB))<=128*` + importStorageTextScale + ` THEN p.reply_message_id END,a.depth+1 FROM path a
 JOIN coordination_import_messages p ON p.project_id COLLATE BINARY=? AND p.message_id COLLATE BINARY=a.reply AND p.source COLLATE BINARY=?
 WHERE a.reply<>'' AND a.depth<?
)
SELECT a.depth,
 CASE WHEN typeof(r.source_key)='text' AND length(CAST(r.source_key AS BLOB))<=200*` + importStorageTextScale + ` THEN r.source_key END,
 CASE WHEN typeof(a.id)='text' AND length(CAST(a.id AS BLOB))<=128*` + importStorageTextScale + ` THEN a.id END,
 CASE WHEN typeof(r.conversation_id)='text' AND length(CAST(r.conversation_id AS BLOB))<=128*` + importStorageTextScale + ` THEN r.conversation_id END,
 CASE WHEN typeof(a.reply)='text' AND length(CAST(a.reply AS BLOB))<=128*` + importStorageTextScale + ` THEN a.reply END,
 CASE WHEN typeof(r.item_json)='text' AND length(CAST(r.item_json AS BLOB))<=262144*` + importStorageTextScale + ` THEN r.item_json END,
 CASE WHEN typeof(r.item_sha256)='text' AND length(CAST(r.item_sha256 AS BLOB))=64*` + importStorageTextScale + ` THEN r.item_sha256 END,
 r.import_revision,` + inbox.PreparedMessageOriginalSQL + `,` + inbox.PreparedMessageCurrentCreationSQL + `,` + inbox.PreparedMessageRecipientSQL + `
FROM path a
 JOIN coordination_import_messages r ON r.project_id COLLATE BINARY=? AND r.message_id COLLATE BINARY=a.id AND r.source COLLATE BINARY=?
 JOIN inbox_messages m ON m.project_id COLLATE BINARY=r.project_id AND m.id COLLATE BINARY=r.message_id` +
	inbox.PreparedMessageCurrentCreationJoinSQL + inbox.PreparedMessageRecipientJoinSQL + `
ORDER BY a.depth`

// The same maximum bounds the distinct retained rows verified for a batch
// and the root-inclusive depth a newly committed tip may require on its own.
const maxPreparedSourceMappings = 65_536

type closedSourceMapping struct {
	conversation string
	revision     int64
	depth        int
}

func preparedSourceWorkLimit() error {
	return core.Fail("prepared_import_work_limit", "Prepared message source history exceeds this import's work limit. Submit a smaller selection or ask an operator to inspect the retained conversation.", 409)
}

func validateNewSourceDepth(depth int) error {
	if depth > maxPreparedSourceMappings {
		return core.Fail("prepared_import_work_limit", "This prepared reply would extend its source ancestry beyond the selectable limit. Select an earlier parent or ask an operator to inspect the retained conversation.", 409)
	}
	return nil
}

func verifySourceClosure(ctx context.Context, tx *sql.Tx, project, source string, start retainedMessage, closed map[string]closedSourceMapping, remaining *int) error {
	if _, ok := closed[start.id]; ok {
		return nil
	}
	if *remaining == 0 {
		return preparedSourceWorkLimit()
	}
	*remaining--
	// Until the root or a proved suffix is reached, path depths are
	// distances from the starting mapping, not root-inclusive depths.
	path := map[string]closedSourceMapping{start.id: {conversation: start.conversation, revision: start.revision}}
	suffixDepth := 0
	child := start
	for child.reply != "" {
		if prior, ok := closed[child.reply]; ok {
			if prior.conversation != child.conversation || prior.revision > child.revision {
				return conflict()
			}
			suffixDepth = prior.depth
			break
		}
		if *remaining == 0 {
			return preparedSourceWorkLimit()
		}
		limit := min(*remaining, 256)
		rows, err := tx.QueryContext(ctx, sourceClosurePageSQL, project, child.reply, source, project, source, limit, project, source)
		if err != nil {
			return err
		}
		read := 0
		for rows.Next() {
			var depth int
			var key, id, conversation, reply, body, hash sql.NullString
			var parent retainedMessage
			var facts inbox.PreparedMessageSnapshotFacts
			if err = rows.Scan(append([]any{&depth, &key, &id, &conversation, &reply, &body, &hash, &parent.revision}, facts.ScanTargets()...)...); err != nil {
				break
			}
			if !key.Valid || !id.Valid || !conversation.Valid || !reply.Valid || !body.Valid || !hash.Valid {
				err = conflict()
				break
			}
			parent.id, parent.conversation, parent.reply = id.String, conversation.String, reply.String
			if depth != read+1 || parent.id != child.reply || key.String != child.item.ReplyToSourceKey || parent.conversation != child.conversation || parent.revision > child.revision {
				err = conflict()
				break
			}
			if _, cached := closed[parent.id]; cached {
				break // the next outer check enforces cached conversation and revision
			}
			if _, repeated := path[parent.id]; repeated {
				err = conflict()
				break
			}
			if err = verifyRetainedMapping(project, source, key.String, body.String, hash.String, &parent); err != nil {
				err = retainedMessageValidationError(err)
				break
			}
			if err = inbox.ValidatePreparedMessageDestination(project, parent.id, parent.conversation, parent.reply, parent.item); err != nil {
				err = retainedMessageValidationError(err)
				break
			}
			if err = facts.Validate(parent.conversation, parent.reply, parent.item); err != nil {
				err = retainedMessageValidationError(err)
				break
			}
			read++
			path[parent.id] = closedSourceMapping{conversation: parent.conversation, revision: parent.revision, depth: len(path)}
			child = parent
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		*remaining -= read
		if read < limit && child.reply != "" {
			if _, cached := closed[child.reply]; !cached {
				return conflict()
			}
		}
	}
	startDepth := suffixDepth + len(path)
	for id, fact := range path {
		fact.depth = startDepth - fact.depth
		closed[id] = fact
	}
	return nil
}

// Admission resolves only explicit selected or retained source mappings. DFS is
// bounded by the selected batch, and insertion order is independent of its wire order.
func admitMessages(ctx context.Context, tx *sql.Tx, project string, batch Batch, proof *inbox.PreparedMessageBatch) ([]messagePlan, error) {
	plans := make([]messagePlan, len(batch.Messages))
	selected := map[string]int{}
	tracked := make([]string, 0, len(batch.Messages)*2)
	for i, item := range batch.Messages {
		selected[item.SourceKey] = i
		tracked = append(tracked, resourceID(project, batch.Source, "message", "", item.SourceKey))
		if item.ReplyToSourceKey != "" {
			tracked = append(tracked, resourceID(project, batch.Source, "message", "", item.ReplyToSourceKey))
		}
	}
	if err := proof.TrackRetained(tracked); err != nil {
		return nil, err
	}
	closed := map[string]closedSourceMapping{}
	remaining := maxPreparedSourceMappings
	verifyClosure := func(v retainedMessage) error {
		return verifySourceClosure(ctx, tx, project, batch.Source, v, closed, &remaining)
	}
	state := make([]uint8, len(plans))
	var resolve func(int) error
	resolve = func(i int) error {
		if state[i] == 2 {
			return nil
		}
		if state[i] == 1 {
			return conflict()
		}
		state[i] = 1
		item := batch.Messages[i]
		if err := core.CheckWorker(ctx, tx, project, item.SenderWorkerID); err != nil {
			return err
		}
		if err := core.CheckWorker(ctx, tx, project, item.RecipientWorkerID); err != nil {
			return err
		}
		p := messagePlan{item: item, id: resourceID(project, batch.Source, "message", "", item.SourceKey), fresh: true, sourceDepth: 1}
		if item.ReplyToSourceKey == "" {
			p.conversation = resourceID(project, batch.Source, "conversation", "", item.SourceKey)
		} else {
			var parent inbox.PreparedMessage
			if j, ok := selected[item.ReplyToSourceKey]; ok {
				if err := resolve(j); err != nil {
					return err
				}
				p.reply = plans[j].id
				p.conversation = plans[j].conversation
				p.sourceDepth = plans[j].sourceDepth + 1
				parent = plans[j].item
			} else {
				retained, err := readPreparedMessage(ctx, tx, project, batch.Source, item.ReplyToSourceKey, proof)
				if errors.Is(err, sql.ErrNoRows) {
					return conflict()
				}
				if err != nil {
					return err
				}
				if err := verifyClosure(retained); err != nil {
					return err
				}
				p.reply = retained.id
				p.conversation = retained.conversation
				p.sourceDepth = closed[retained.id].depth + 1
				parent = retained.item
			}
			if !((parent.SenderWorkerID == item.SenderWorkerID && parent.RecipientWorkerID == item.RecipientWorkerID) || (parent.SenderWorkerID == item.RecipientWorkerID && parent.RecipientWorkerID == item.SenderWorkerID)) {
				return conflict()
			}
		}
		if err := inbox.ValidatePreparedMessageDestination(project, p.id, p.conversation, p.reply, item); err != nil {
			return err
		}
		old, err := readPreparedMessage(ctx, tx, project, batch.Source, item.SourceKey, proof)
		if err == nil {
			if err := verifyClosure(old); err != nil {
				return err
			}
			a, _ := json.Marshal(old.item)
			b, _ := json.Marshal(item)
			if string(a) != string(b) || old.id != p.id || old.conversation != p.conversation || old.reply != p.reply {
				return conflict()
			}
			p.fresh = false
			p.sourceDepth = closed[old.id].depth
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		} else {
			if err := validateNewSourceDepth(p.sourceDepth); err != nil {
				return err
			}
			if _, err := inbox.NormalizeNewPreparedMessage(item); err != nil {
				return err
			}
			if err := inbox.ValidateNewPreparedMessageStorage(ctx, tx, item); err != nil {
				return err
			}
			if item.AcknowledgedAt == "" {
				if err := core.CheckActiveWorker(ctx, tx, project, item.RecipientWorkerID); err != nil {
					return err
				}
			}
			var exists bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox_messages WHERE project_id=? AND id=?)`, project, p.id).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return conflict()
			}
			if p.reply == "" {
				available, err := inbox.PreparedMessageRootAvailable(ctx, tx, project, p.conversation)
				if err != nil {
					return err
				}
				if !available {
					return conflict()
				}
			}
		}
		plans[i] = p
		state[i] = 2
		return nil
	}
	for i := range plans {
		if err := resolve(i); err != nil {
			return nil, err
		}
	}
	return plans, nil
}
func countMessages(counts *Counts, plans []messagePlan) {
	counts.Messages = len(plans)
	for _, p := range plans {
		if p.fresh {
			counts.NewMessages++
		} else {
			counts.UnchangedMessages++
		}
	}
}
func insertMessages(ctx context.Context, tx *sql.Tx, project string, batch Batch, plans []messagePlan, now string, receipt *Receipt, proof *inbox.PreparedMessageBatch) error {
	if len(plans) == 0 {
		return nil
	}
	receipt.MessageMappings = make([]MessageMapping, 0, len(plans))
	byID := map[string]int{}
	for i, p := range plans {
		byID[p.id] = i
		receipt.MessageMappings = append(receipt.MessageMappings, MessageMapping{SourceKey: p.item.SourceKey, MessageID: p.id, ConversationID: p.conversation})
	}
	done := make([]bool, len(plans))
	var insert func(int) error
	insert = func(i int) error {
		if done[i] {
			return nil
		}
		p := plans[i]
		if j, ok := byID[p.reply]; ok {
			if err := insert(j); err != nil {
				return err
			}
		}
		if p.fresh {
			if err := proof.Insert(ctx, p.id, p.conversation, p.reply, p.item); err != nil {
				return err
			}
			body, _ := json.Marshal(p.item)
			if _, err := tx.ExecContext(ctx, `INSERT INTO coordination_import_messages(project_id,source,source_key,message_id,conversation_id,reply_message_id,import_revision,item_sha256,source_sha256,item_json,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, project, batch.Source, p.item.SourceKey, p.id, p.conversation, p.reply, *batch.ExpectedRevision+1, digest(body), batch.SourceSHA256, string(body), now); err != nil {
				return err
			}
		}
		done[i] = true
		return nil
	}
	for i := range plans {
		if err := insert(i); err != nil {
			return err
		}
	}
	return nil
}
