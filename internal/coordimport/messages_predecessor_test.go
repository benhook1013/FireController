package coordimport_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/coordimport"
	"github.com/benhook1013/FireController/internal/coordimportmodel"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
	"github.com/benhook1013/FireController/internal/server"
)

func TestPreparedMessageSnapshotAcceptsInbox8Predecessor(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "predecessor")
	store, err := core.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := jobs.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	admin, err := os.ReadFile(filepath.Join(dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	handler := server.New(store, server.WithRepositoryResolver(func(_ context.Context, repo string) (server.RepositoryIdentity, error) {
		return server.RepositoryIdentity{ID: 991, FullName: repo}, nil
	}))
	f := &importFixture{t: t, store: store, handler: handler, admin: strings.TrimSpace(string(admin))}
	project := f.projectFor("owner/one")
	sender := f.workerFor(project, "Historical sender")
	recipient := f.workerFor(project, "Historical recipient")
	var cutover int64
	if err := store.DB().QueryRowContext(ctx, "SELECT max(sequence) FROM events").Scan(&cutover); err != nil || cutover < 1 {
		t.Fatalf("Inbox 8 retained event floor: %d %v", cutover, err)
	}
	// Use the canonical authenticated Inbox 8 predecessor construction from
	// TestInventoryInboxWorkerCreationPreservesAuthenticatedPredecessorAndImports,
	// never a current schema with the creation marker or table removed.
	const version = inbox.NativeWorkerHandlingSchemaVersion
	migrations := make([][]string, version)
	migrations[0] = inbox.SchemaSQL(version)
	if err := store.EnsureSchemaWithCompatibility(ctx, "inbox", migrations, nil, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "INSERT INTO metadata(key,value) VALUES(?,?)", inbox.NativeWorkerHandlingCutoverKey, strconv.FormatInt(cutover, 10))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := coordimport.EnsureSchema(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateNativeWorkerHandlingBoundary(ctx, store.DB(), version); err != nil {
		t.Fatal(err)
	}
	if err := inbox.ValidateWorkerCreationBoundary(ctx, store.DB(), version); err != nil {
		t.Fatal(err)
	}

	// 7589a7bf (the pre-reslice develop base) owns the original coordimport
	// v2 DDL and this writer contract: deterministic source IDs, canonical
	// batch/item digests, native message and recipient state but no sent event
	// or creation witness. Rebuild those ordinary records on the supported
	// Inbox 8 schema, using the retained statements rather than today's writer.
	hash := func(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }
	marshal := func(value any) []byte {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	batch := messageBatch(sender, recipient, 0)
	batch.Messages[0].Body = "Original historical request"
	reply := coordimportmodel.PreparedMessage{
		SourceKey: "reply", ReplyToSourceKey: "root", SenderWorkerID: recipient, RecipientWorkerID: sender,
		Body: "Original historical reply", CreatedAt: "2024-02-01T01:00:00Z",
		SeenAt: "2024-02-01T02:00:00Z", AcknowledgedAt: "2024-02-01T03:00:00Z",
	}
	batch.Messages = append(batch.Messages, reply)
	id := func(kind, key string) string {
		return kind + "_" + hash(marshal([]string{project, batch.Source, kind, "", key}))[:32]
	}
	conversation, rootID := id("conversation", "root"), id("message", "root")
	const importedAt = "2024-02-02T00:00:00Z"
	const revision = 1
	var actor string
	if err := store.DB().QueryRowContext(ctx, "SELECT principal_id FROM credentials WHERE is_admin=1").Scan(&actor); err != nil {
		t.Fatal(err)
	}
	if err := store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO inbox_conversations(project_id,id,root_message_id) VALUES(?,?,?)", project, conversation, rootID); err != nil {
			return err
		}
		for _, item := range batch.Messages {
			messageID := id("message", item.SourceKey)
			var nativeParent any
			var sourceParent string
			if item.ReplyToSourceKey != "" {
				sourceParent = id("message", item.ReplyToSourceKey)
				nativeParent = sourceParent
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_messages(project_id,id,conversation_id,sender_worker_id,recipient_worker_id,reply_to_message_id,body,created_at)
VALUES(?,?,?,?,?,?,?,?)`, project, messageID, conversation, item.SenderWorkerID, item.RecipientWorkerID, nativeParent, item.Body, item.CreatedAt); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_recipient_state(project_id,message_id,worker_id,seen,acknowledged,revision) VALUES(?,?,?,?,?,1)`,
				project, messageID, item.RecipientWorkerID, item.SeenAt != "", item.AcknowledgedAt != ""); err != nil {
				return err
			}
			raw := marshal(item)
			if _, err := tx.ExecContext(ctx, `INSERT INTO coordination_import_messages(project_id,source,source_key,message_id,conversation_id,reply_message_id,import_revision,item_sha256,source_sha256,item_json,created_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, project, batch.Source, item.SourceKey, messageID, conversation, sourceParent, revision, hash(raw), batch.SourceSHA256, string(raw), importedAt); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO coordination_import_state(project_id,revision) VALUES(?,?)", project, revision); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO coordination_import_batches(project_id,revision,source,source_sha256,payload_sha256,actor_id,worker_id,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			project, revision, batch.Source, batch.SourceSHA256, hash(marshal(batch)), actor, sender, importedAt); err != nil {
			return err
		}
		return core.AppendEvent(ctx, tx, core.Scope{ProjectID: project, PrincipalID: actor, WorkerID: sender},
			"coordination.imported", project, revision, map[string]int{"jobs": 0, "messages": len(batch.Messages)})
	}); err != nil {
		t.Fatal(err)
	}
	var mappings int
	var creationTable bool
	if err := store.DB().QueryRowContext(ctx, `SELECT (SELECT count(*) FROM coordination_import_messages),
EXISTS(SELECT 1 FROM sqlite_schema WHERE name='inbox_worker_creation')`).Scan(&mappings, &creationTable); err != nil || mappings != 2 || creationTable {
		t.Fatalf("fixture must be a real two-message Inbox 8 import without a v9 table: %d %t %v", mappings, creationTable, err)
	}
	tx, err := store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	t.Run("exhaustive same-transaction edges", func(t *testing.T) {
		if err := coordimport.ValidateSnapshot(ctx, tx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("full ancestry fallback", func(t *testing.T) {
		// Hide the concrete transaction type while keeping the same snapshot.
		if err := coordimport.ValidateSnapshot(ctx, struct{ coordimport.SnapshotReader }{tx}); err != nil {
			t.Fatal(err)
		}
	})
}
