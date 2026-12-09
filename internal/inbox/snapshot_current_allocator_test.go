package inbox_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/backup"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
)

func TestCurrentInboxUTF16AllocatorFencesPreserveNormalDeliveryAndBackup(t *testing.T) {
	f := setupWithInboxEncoding(t, inbox.EnsureSchema, true)
	ctx := t.Context()
	const boundary int64 = 1000000000
	// Model a current database whose previously allocated IDs are already
	// large. Move only the ordinary monotone allocators and their cutover
	// fences, before sending any messages; no older schema is installed.
	tx, err := f.store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, name := range []string{"events", "inbox_messages"} {
		var previous int64
		err := tx.QueryRowContext(ctx, "SELECT seq FROM sqlite_sequence WHERE name=?", name).Scan(&previous)
		if err == sql.ErrNoRows {
			_, err = tx.ExecContext(ctx, "INSERT INTO sqlite_sequence(name,seq) VALUES (?,?)", name, boundary)
		} else if err == nil {
			if previous >= boundary {
				t.Fatalf("fixture allocator %s started beyond the boundary: %d", name, previous)
			}
			_, err = tx.ExecContext(ctx, "UPDATE sqlite_sequence SET seq=? WHERE name=?", boundary, name)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{inbox.NativeWorkerHandlingCutoverKey, inbox.WorkerCreationCutoverKey} {
		result, err := tx.ExecContext(ctx, "UPDATE metadata SET value=CAST(? AS TEXT) WHERE key=?", boundary, key)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); n != 1 || err != nil {
			t.Fatalf("fixture fence %s update: %d, %v", key, n, err)
		}
		var bytes int
		if err := tx.QueryRowContext(ctx, "SELECT length(CAST(value AS BLOB)) FROM metadata WHERE key=?", key).Scan(&bytes); err != nil || bytes != 20 {
			t.Fatalf("fixture fence %s is not a ten-digit UTF-16 value: %d, %v", key, bytes, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := inbox.EnsureSchema(ctx, f.store); err != nil {
		t.Fatalf("canonical current Inbox fences failed startup: %v", err)
	}
	workerMessage := f.send(f.a, f.clientA, f.sender, f.recipient, "Normal delivery after a high allocator fence", "", "")
	controllerMessage := controllerNotice(t, f, "current-high-fence", f.recipient, "Normal controller notice after a high allocator fence")
	for _, id := range []string{workerMessage.ID, controllerMessage} {
		if outcome := f.transition(f.a, f.clientA, f.recipient, id, "ack", "").Outcome; outcome != "acknowledged" {
			t.Fatalf("high-fence acknowledgement for %s returned %q", id, outcome)
		}
		var sequence int64
		if err := f.store.DB().QueryRowContext(ctx, "SELECT sequence FROM inbox_messages WHERE project_id=? AND id=?", f.a, id).Scan(&sequence); err != nil || sequence <= boundary {
			t.Fatalf("normal delivery did not allocate after the retained fence: %d, %v", sequence, err)
		}
	}
	if err := inbox.ValidateSnapshot(ctx, f.store.DB(), inbox.WorkerCreationSchemaVersion); err != nil {
		t.Fatalf("current snapshot failed after valid delivery: %v", err)
	}
	b, err := backup.Create(ctx, f.store, f.directory, filepath.Join(t.TempDir(), "bundle"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backup.Inspect(ctx, b.Path); err != nil {
		t.Fatalf("inspect canonical current Inbox bundle: %v", err)
	}
}

func TestCurrentInboxUTF16BEBackupActivationPreservesMessage(t *testing.T) {
	for _, retainedRecipient := range []bool{false, true} {
		name := "max_body"
		if retainedRecipient {
			name = "max_body_with_retained_recipient"
		}
		t.Run(name, func(t *testing.T) {
			f := setupInboxEncoding(t, inbox.EnsureSchema, "UTF-16BE")
			ctx := t.Context()
			sender, recipient := f.sender, f.recipient
			if retainedRecipient {
				recipient = strings.Repeat("r", 256)
				if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO workers(project_id,id,name) VALUES (?,?,?)`,
					f.a, recipient, "Retained recipient"); err != nil {
					t.Fatal(err)
				}
			}
			body := strings.Repeat("x", inbox.MaxBodyBytes)
			message := f.send(f.a, f.clientA, sender, recipient, body, "", "")
			bundle, err := backup.Create(ctx, f.store, f.directory, filepath.Join(t.TempDir(), "bundle"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := backup.Inspect(ctx, bundle.Path); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "inactive")
			restored, err := backup.Restore(ctx, bundle.Path, dest)
			if err != nil {
				t.Fatal(err)
			}
			token := filepath.Join(t.TempDir(), "activation.token")
			if err := os.WriteFile(token, []byte("synthetic-current-inbox-restored-activation-token"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := backup.Activate(ctx, dest, backup.ActivationRequest{
				ExpectedInstanceID: restored.InstanceID, FencedPredecessorID: restored.SourceInstanceID, AdminTokenFile: token,
			}); err != nil {
				t.Fatal(err)
			}
			reopened, err := core.Open(ctx, dest)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := inbox.EnsureSchema(ctx, reopened); err != nil {
				t.Fatal(err)
			}
			var storedSender, storedRecipient, storedBody string
			var storedBodyBytes int
			if err := reopened.DB().QueryRowContext(ctx, `SELECT sender_worker_id,recipient_worker_id,body,octet_length(body)
				FROM inbox_messages WHERE project_id=? AND id=?`, f.a, message.ID).Scan(
				&storedSender, &storedRecipient, &storedBody, &storedBodyBytes); err != nil {
				t.Fatal(err)
			}
			if storedSender != sender || storedRecipient != recipient || storedBody != body || storedBodyBytes != 2*inbox.MaxBodyBytes {
				t.Fatal("activation did not preserve the exact UTF-16 message")
			}
		})
	}
}
