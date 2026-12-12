package coordimport_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benhook1013/FireController/internal/coordimport"
	"github.com/benhook1013/FireController/internal/coordimportmodel"
	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/inbox"
)

func messageBatch(sender, recipient string, revision int64) coordimport.Batch {
	b := preparedBatch(sender, revision)
	b.Jobs = nil
	b.Messages = []coordimportmodel.PreparedMessage{{SourceKey: "root", SenderWorkerID: sender, RecipientWorkerID: recipient, Body: "Original historical <script>text</script>\nExact body", CreatedAt: "2024-02-01T00:00:00.123456789+01:00"}}
	return b
}
func assertImportSnapshot(t *testing.T, f *importFixture) {
	t.Helper()
	tx, err := f.store.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = coordimport.ValidateSnapshot(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
}
func TestPreparedMessagesMixedGraphReadsAndRetainedParentReplay(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	batch := messageBatch(f.worker, recipient, 0)
	root := batch.Messages[0]
	reply := root
	reply.SourceKey = "reply"
	reply.ReplyToSourceKey = "root"
	reply.SenderWorkerID = recipient
	reply.RecipientWorkerID = f.worker
	reply.Body = "Historical reply"
	reply.CreatedAt = "2024-02-01T01:00:00Z"
	reply.SeenAt = "2024-02-01T02:00:00Z"
	reply.AcknowledgedAt = "2024-02-01T03:00:00Z"
	batch.Messages = []coordimportmodel.PreparedMessage{reply, root}
	batch.Jobs = preparedBatch(f.worker, 0).Jobs
	before := f.snapshot(false)
	p := f.preview(batch)
	conserved(t, before, f.snapshot(false))
	if p.Counts.Messages != 2 || p.Counts.NewMessages != 2 || p.Counts.NewJobs != 1 {
		t.Fatal("mixed preview counts")
	}
	w := f.apply(batch, p, "mixed")
	receipt := checked[coordimport.Receipt](t, w, 200)
	if receipt.Revision != 1 || receipt.Counts != p.Counts || len(receipt.MessageMappings) != 2 || receipt.MessageMappings[0].SourceKey != "reply" || receipt.MessageMappings[1].SourceKey != "root" {
		t.Fatal("mixed receipt order/counts")
	}
	var receiptWire map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &receiptWire); err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(receipt)
	if err != nil || !json.Valid(want) {
		t.Fatal(err)
	}
	var canonicalWire map[string]json.RawMessage
	if err := json.Unmarshal(want, &canonicalWire); err != nil || !reflect.DeepEqual(receiptWire, canonicalWire) {
		t.Fatal("receipt contains fields beyond its declared wire contract", err)
	}
	rm, cm := receipt.MessageMappings[1], receipt.MessageMappings[0]
	if rm.ConversationID != cm.ConversationID {
		t.Fatal("reply conversation changed")
	}
	var parent, body, created string
	var rootSeq, childSeq int64
	if err := f.store.DB().QueryRow(`SELECT sequence FROM inbox_messages WHERE project_id=? AND id=?`, f.project, rm.MessageID).Scan(&rootSeq); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DB().QueryRow(`SELECT sequence,reply_to_message_id,body,created_at FROM inbox_messages WHERE project_id=? AND id=?`, f.project, cm.MessageID).Scan(&childSeq, &parent, &body, &created); err != nil {
		t.Fatal(err)
	}
	if rootSeq >= childSeq || parent != rm.MessageID || body != reply.Body || created != reply.CreatedAt {
		t.Fatal("unordered graph did not preserve native originals")
	}
	projectBase := "/api/v1/projects/" + f.project
	page := checked[struct {
		Items []struct {
			ID        string `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
		}
		HasMore bool `json:"has_more"`
	}](t, f.call("GET", projectBase+"/conversations/"+rm.ConversationID, f.admin, f.worker, "", nil), 200)
	if len(page.Items) != 2 || page.HasMore || page.Items[0].ID != rm.MessageID || page.Items[0].Body != root.Body || page.Items[0].CreatedAt != root.CreatedAt {
		t.Fatal("native conversation does not expose originals")
	}
	inbox := checked[struct {
		Items []struct {
			ID           string `json:"id"`
			Seen         bool   `json:"seen"`
			Acknowledged bool   `json:"acknowledged"`
		}
	}](t, f.call("GET", projectBase+"/inbox/"+recipient, f.admin, recipient, "", nil), 200)
	if len(inbox.Items) != 1 || inbox.Items[0].ID != rm.MessageID || inbox.Items[0].Seen || inbox.Items[0].Acknowledged {
		t.Fatal("imported pending message undiscoverable")
	}
	var historicalEvents, importEvents int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE event_type LIKE 'message.%'`).Scan(&historicalEvents); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE event_type='coordination.imported'`).Scan(&importEvents); err != nil {
		t.Fatal(err)
	}
	if historicalEvents != 0 || importEvents != 1 {
		t.Fatal("import replayed historical events")
	}
	assertImportSnapshot(t, f)
	// Evolve recipient state using the actual native API, then neither exact replay
	// nor a new-key unchanged batch may rewind it or replace original handling data.
	checked[map[string]any](t, f.call("POST", projectBase+"/messages/"+rm.MessageID+"/ack", f.admin, recipient, "ack", map[string]any{}), 200)
	replayBefore := f.snapshot(false)
	replay := f.apply(batch, p, "mixed")
	if replay.Body.String() != w.Body.String() {
		t.Fatal("exact replay changed")
	}
	conserved(t, replayBefore, f.snapshot(false))
	batch.ExpectedRevision = &receipt.Revision
	unchangedBefore := f.snapshot(true)
	unchanged := checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "unchanged"), 200)
	conserved(t, unchangedBefore, f.snapshot(true))
	if unchanged.Outcome != "unchanged" || unchanged.Revision != 1 || unchanged.Counts.UnchangedMessages != 2 || unchanged.Counts.NewMessages != 0 {
		t.Fatal("new-key import did not remain unchanged")
	}
	assertImportSnapshot(t, f)
	// A later batch explicitly selects a new reply to retained same-source history.
	next := messageBatch(recipient, f.worker, 1)
	next.Messages[0].SourceKey = "later"
	next.Messages[0].ReplyToSourceKey = "root"
	next.Messages[0].Body = "Later selected reply"
	nextPreview := f.preview(next)
	added := checked[coordimport.Receipt](t, f.apply(next, nextPreview, "later"), 200)
	if added.Revision != 2 || added.MessageMappings[0].ConversationID != rm.ConversationID {
		t.Fatal("retained parent source mapping lost")
	}
	f.restart()
	before = f.snapshot(false)
	again := f.apply(next, nextPreview, "later")
	checked[coordimport.Receipt](t, again, 200)
	conserved(t, before, f.snapshot(false))
	assertImportSnapshot(t, f)
	if f.lookups != 1 {
		t.Fatal("message import called repository provider")
	}
}

func TestPreparedMessagesGraphAuthorityAndAtomicRefusals(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	third := f.workerFor(f.project, "Third")
	foreign := f.workerFor(f.projectFor("owner/two"), "Foreign")
	initial := messageBatch(f.worker, recipient, 0)
	p := f.preview(initial)
	checked[coordimport.Receipt](t, f.apply(initial, p, "root"), 200)
	cases := map[string]func(*coordimport.Batch){
		"missing-parent":   func(b *coordimport.Batch) { b.Messages[0].ReplyToSourceKey = "not-imported" },
		"different-source": func(b *coordimport.Batch) { b.Source = "different"; b.Messages[0].ReplyToSourceKey = "root" },
		"third-participant": func(b *coordimport.Batch) {
			b.Messages[0].ReplyToSourceKey = "root"
			b.Messages[0].SenderWorkerID = third
		},
		"unmapped-worker":      func(b *coordimport.Batch) { b.Messages[0].RecipientWorkerID = "missing" },
		"cross-project-worker": func(b *coordimport.Batch) { b.Messages[0].RecipientWorkerID = foreign },
		"cycle": func(b *coordimport.Batch) {
			other := b.Messages[0]
			other.SourceKey = "second"
			other.ReplyToSourceKey = "later"
			b.Messages[0].ReplyToSourceKey = "second"
			b.Messages = append(b.Messages, other)
		},
		"changed-original": func(b *coordimport.Batch) {
			b.Messages[0].SourceKey = "root"
			b.Messages[0].Body = "Different original"
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			b := messageBatch(f.worker, recipient, 1)
			b.Messages[0].SourceKey = "later"
			change(&b)
			before := f.snapshot(false)
			w := f.call("POST", f.base()+"/preview", f.admin, f.worker, "", b)
			if name == "unmapped-worker" || name == "cross-project-worker" {
				errorIs(t, w, http.StatusNotFound, "not_found")
			} else {
				errorIs(t, w, http.StatusConflict, "coordination_import_conflict")
			}
			conserved(t, before, f.snapshot(false))
		})
	}
	badOffset := messageBatch(f.worker, recipient, 1)
	badOffset.Messages[0].SourceKey = "bad-offset"
	badOffset.Messages[0].CreatedAt = "2024-02-03T04:05:06+24:00"
	badOffset.Messages[0].SeenAt = ""
	badOffset.Messages[0].AcknowledgedAt = ""
	prior := f.snapshot(false)
	errorIs(t, f.call("POST", f.base()+"/preview", f.admin, f.worker, "", badOffset), 400, "validation_failed")
	conserved(t, prior, f.snapshot(false))

	b := messageBatch(f.worker, recipient, 1)
	b.Messages[0].SourceKey = "later"
	p = f.preview(b)
	token := "read-only-message-import"
	f.grant(f.project, token, false)
	before := f.snapshot(false)
	errorIs(t, f.call("POST", f.base()+"/apply", token, f.worker, "denied", coordimport.ApplyRequest{PreviewSHA256: p.PreviewSHA256, Batch: b}), 403, "forbidden")
	conserved(t, before, f.snapshot(false))
	other := f.workerFor(f.project, "Other importer")
	before = f.snapshot(false)
	errorIs(t, f.call("POST", f.base()+"/apply", f.admin, other, "wrong-worker", coordimport.ApplyRequest{PreviewSHA256: p.PreviewSHA256, Batch: b}), 409, "import_preview_mismatch")
	conserved(t, before, f.snapshot(false))
	// Stale preview/apply refuses after another valid import advances the same CAS.
	parallel := b
	parallel.Messages = append([]coordimportmodel.PreparedMessage(nil), b.Messages...)
	parallel.Messages[0].SourceKey = "parallel"
	checked[coordimport.Receipt](t, f.apply(parallel, f.preview(parallel), "parallel"), 200)
	before = f.snapshot(false)
	errorIs(t, f.apply(b, p, "stale"), 409, "coordination_import_conflict")
	conserved(t, before, f.snapshot(false))
}
func TestPreparedMessagesMixedFailureRollsBackEverything(t *testing.T) {
	for _, stage := range []string{"message-provenance", "event", "second-resync"} {
		t.Run(stage, func(t *testing.T) {
			f := newImportFixture(t)
			recipient := f.workerFor(f.project, "Recipient")
			b := messageBatch(f.worker, recipient, 0)
			b.Jobs = preparedBatch(f.worker, 0).Jobs
			wantMessages := 1
			if stage == "second-resync" {
				second := b.Messages[0]
				second.SourceKey = "second-recipient"
				second.RecipientWorkerID = f.workerFor(f.project, "Other recipient")
				b.Messages = append(b.Messages, second)
				wantMessages = 2
			}
			p := f.preview(b)
			trigger := `CREATE TRIGGER message_import_failure BEFORE INSERT ON coordination_import_messages BEGIN SELECT RAISE(ABORT,'controlled failure'); END`
			if stage == "event" {
				trigger = `CREATE TRIGGER message_import_failure BEFORE INSERT ON events WHEN NEW.event_type='coordination.imported' BEGIN SELECT RAISE(ABORT,'controlled failure'); END`
			}
			if stage == "second-resync" {
				trigger = `CREATE TRIGGER message_import_failure BEFORE INSERT ON events
				WHEN NEW.event_type='inbox.resync' AND EXISTS (SELECT 1 FROM events WHERE event_type='inbox.resync')
				BEGIN SELECT RAISE(ABORT,'controlled second marker failure'); END`
			}
			if _, err := f.store.DB().Exec(trigger); err != nil {
				t.Fatal(err)
			}
			before := f.snapshot(false)
			w := f.apply(b, p, "retryable")
			if w.Code != 500 {
				t.Fatalf("failure status %d", w.Code)
			}
			conserved(t, before, f.snapshot(false))
			if _, err := f.store.DB().Exec(`DROP TRIGGER message_import_failure`); err != nil {
				t.Fatal(err)
			}
			got := checked[coordimport.Receipt](t, f.apply(b, p, "retryable"), 200)
			if got.Revision != 1 || got.Counts.NewJobs != 1 || got.Counts.NewMessages != wantMessages {
				t.Fatal("rollback consumed key or leaked partial import")
			}
			if stage == "second-resync" {
				var markers int
				if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE event_type='inbox.resync'`).Scan(&markers); err != nil || markers != 2 {
					t.Fatalf("retry did not resync both recipients: count=%d, err=%v", markers, err)
				}
			}
			assertImportSnapshot(t, f)
		})
	}
}
func TestPreparedMessagesBoundsAndLegacyCanonicalBytes(t *testing.T) {
	worker := "worker_one"
	old := preparedBatch(worker, 0)
	normalized, raw, err := coordimport.Normalize(old)
	if err != nil {
		t.Fatal(err)
	}
	// Pinned v1 predecessor wire bytes (2c609aa6; before message support).
	const oldRaw = `{"version":1,"repository_id":991,"expected_revision":0,"source":"selected-legacy-export","source_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","jobs":[{"source_key":"original-job-17","title":"Retained \u003cliteral\u003e work","brief":"Original brief\nExact historical text \u003cscript\u003einert\u003c/script\u003e","worker_id":"worker_one","status":"blocked","created_at":"2024-03-01T01:02:03.123456789Z","updated_at":"2024-03-07T04:05:06+01:00","source_revision":9,"checkpoints":[{"source_key":"checkpoint-41","actor_id":"original-author","worker_id":"worker_one","done":"Original done\nline two","next":"Original next","blocker":"Original blocker","created_at":"2024-03-05T05:06:07Z","evidence":["source:old-proof-41"]},{"source_key":"checkpoint-55","actor_id":"second-author","worker_id":"","done":"Later source checkpoint","next":"Continue selected work","blocker":"","created_at":"2024-03-06T05:06:07.8Z","evidence":[]}]}]}`
	if string(raw) != oldRaw || strings.Contains(string(raw), "messages") {
		t.Fatal("jobs-only canonical wire changed")
	}
	oldReceipt := coordimport.Receipt{Mappings: []coordimport.Mapping{}, Counts: coordimport.Counts{Jobs: 1, Checkpoints: 2, NewJobs: 1}}
	r, err := json.Marshal(oldReceipt)
	if err != nil {
		t.Fatal(err)
	}
	const oldReceiptJSON = `{"revision":0,"outcome":"","counts":{"jobs":1,"checkpoints":2,"new_jobs":1,"unchanged_jobs":0},"mappings":[]}`
	if string(r) != oldReceiptJSON {
		t.Fatalf("jobs-only receipt wire changed: %s", r)
	}
	if !reflect.DeepEqual(normalized.Jobs, old.Jobs) {
		t.Fatal("normalization mutated original jobs")
	}
	b := messageBatch(worker, "worker_two", 0)
	b.Messages = nil
	if _, _, err := coordimport.Normalize(b); err == nil {
		t.Fatal("empty batch accepted")
	}
	for i := 0; i < 100; i++ {
		m := messageBatch(worker, "worker_two", 0).Messages[0]
		m.SourceKey = fmt.Sprintf("message-%03d", i)
		b.Messages = append(b.Messages, m)
	}
	n, raw, err := coordimport.Normalize(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Messages) != 100 || !strings.Contains(string(raw), `"jobs":[]`) {
		t.Fatal("messages-only normalized jobs not canonical empty array")
	}
	m := b.Messages[0]
	m.SourceKey = "message-101"
	b.Messages = append(b.Messages, m)
	if _, _, err := coordimport.Normalize(b); err == nil {
		t.Fatal("101 messages accepted")
	}
	b.Messages = b.Messages[:100]
	b.Messages[1].SourceKey = b.Messages[0].SourceKey
	if _, _, err := coordimport.Normalize(b); err == nil {
		t.Fatal("duplicate message source key accepted")
	}
	b.Messages = b.Messages[:1]
	b.Messages[0].Body = strings.Repeat("a", 16<<10)
	for len(b.Messages) < 20 {
		m := b.Messages[0]
		m.SourceKey = fmt.Sprint(len(b.Messages))
		b.Messages = append(b.Messages, m)
	}
	if _, _, err := coordimport.Normalize(b); err == nil {
		t.Fatal("oversized eventual apply accepted")
	}
}

func TestPreparedMessagesSnapshotCorruptionAndV1Upgrade(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	b := messageBatch(f.worker, recipient, 0)
	root := b.Messages[0]
	reply := root
	reply.SourceKey = "reply"
	reply.ReplyToSourceKey = "root"
	reply.SeenAt = "2024-03-01T00:00:00Z"
	reply.AcknowledgedAt = "2024-03-02T00:00:00Z"
	b.Messages = append(b.Messages, reply)
	receipt := checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "original"), 200)
	assertImportSnapshot(t, f)
	rootID, replyID := receipt.MessageMappings[0].MessageID, receipt.MessageMappings[1].MessageID
	tests := map[string]func() (string, []any){
		"native-original": func() (string, []any) { return `UPDATE inbox_messages SET body='changed' WHERE id=?`, []any{rootID} },
		"root-pointer":    func() (string, []any) { return `UPDATE inbox_conversations SET root_message_id=?`, []any{replyID} },
		"reply-baseline": func() (string, []any) {
			return `UPDATE coordination_import_messages SET reply_message_id='' WHERE source_key='reply'`, nil
		},
		"missing-source-parent": func() (string, []any) { return `DELETE FROM coordination_import_messages WHERE source_key='root'`, nil },
		"source-namespace": func() (string, []any) {
			return `UPDATE coordination_import_messages SET source='different' WHERE source_key='reply'`, nil
		},
		"imported-handling-regression": func() (string, []any) {
			return `UPDATE inbox_recipient_state SET acknowledged=0 WHERE message_id=?`, []any{replyID}
		},
		"missing-recipient-state": func() (string, []any) { return `DELETE FROM inbox_recipient_state WHERE message_id=?`, []any{replyID} },
		"recipient-revision": func() (string, []any) {
			return `UPDATE inbox_recipient_state SET revision=7 WHERE message_id=?`, []any{replyID}
		},
		"blob-source-key": func() (string, []any) {
			return `UPDATE coordination_import_messages SET source_key=CAST(source_key AS BLOB) WHERE source_key='reply'`, nil
		},
		"malformed-original": func() (string, []any) {
			return `UPDATE coordination_import_messages SET item_json='{}' WHERE source_key='reply'`, nil
		},
		"batch-missing-domain": func() (string, []any) {
			return `UPDATE metadata SET value='1' WHERE key='schema:coordination_import'`, nil
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			tx, err := f.store.DB().BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			query, args := change()
			if _, err = tx.Exec(query, args...); err != nil {
				t.Fatal(err)
			}
			if err = coordimport.ValidateSnapshot(context.Background(), tx); err == nil {
				t.Fatal("corruption admitted")
			}
		})
	}
	assertImportSnapshot(t, f)
	// Genuine predecessor domain fixture: preserve exact v1 tables and records,
	// remove only additive v2 table/metadata before exercising actual startup upgrade.
	t.Run("predecessor-v1", func(t *testing.T) {
		old := newImportFixture(t)
		jobs := preparedBatch(old.worker, 0)
		original := checked[coordimport.Receipt](t, old.apply(jobs, old.preview(jobs), "jobs"), 200)
		if original.Revision != 1 {
			t.Fatal("v1 source fixture")
		}
		if _, err := old.store.DB().Exec(`DROP TABLE coordination_import_messages`); err != nil {
			t.Fatal(err)
		}
		if _, err := old.store.DB().Exec(`UPDATE metadata SET value='1' WHERE key='schema:coordination_import'`); err != nil {
			t.Fatal(err)
		}
		assertImportSnapshot(t, old)
		var before string
		if err := old.store.DB().QueryRow(`SELECT item_json FROM coordination_import_records`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if err := coordimport.EnsureSchema(context.Background(), old.store); err != nil {
			t.Fatal(err)
		}
		var version, after string
		var hasMessages bool
		if err := old.store.DB().QueryRow(`SELECT value, EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='coordination_import_messages') FROM metadata WHERE key='schema:coordination_import'`).Scan(&version, &hasMessages); err != nil {
			t.Fatal(err)
		}
		if version != "2" || !hasMessages {
			t.Fatalf("v1 upgrade did not install v2 message provenance: version=%s table=%t", version, hasMessages)
		}
		if err := old.store.DB().QueryRow(`SELECT item_json FROM coordination_import_records`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if before != after {
			t.Fatal("v2 upgrade changed v1 original")
		}
		assertImportSnapshot(t, old)
	})
}

func maximumMixedMessageBatch(worker, recipient string) coordimport.Batch {
	b := messageBatch(worker, recipient, 0)
	m := b.Messages[0]
	b.Messages = nil
	for i := 0; i < 100; i++ {
		item := m
		item.SourceKey = fmt.Sprintf("root-%03d", i)
		b.Messages = append(b.Messages, item)
	}
	job := preparedBatch(worker, 0).Jobs[0]
	extra := job.Checkpoints[1]
	extra.SourceKey = "third"
	job.Checkpoints = append(job.Checkpoints, extra)
	extra.SourceKey = "fourth"
	job.Checkpoints = append(job.Checkpoints, extra)
	for i := 0; i < 25; i++ {
		item := job
		item.SourceKey = fmt.Sprintf("job-%02d", i)
		b.Jobs = append(b.Jobs, item)
	}
	return b
}

// Keep the public mixed maximum on the actual ordinary-runtime write budget.
func TestPreparedMessagesMaximumMixedBatchUsesOrdinaryWriteBudget(t *testing.T) {
	f := newImportFixture(t)
	b := maximumMixedMessageBatch(f.worker, f.workerFor(f.project, "Recipient"))
	receipt := checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "maximum-mixed"), 200)
	if len(receipt.Mappings) != 25 || len(receipt.MessageMappings) != 100 || receipt.Counts.NewMessages != 100 || receipt.Revision != 1 {
		t.Fatalf("maximum mixed receipt: %+v", receipt)
	}
	assertImportSnapshot(t, f)
}

func TestPreparedMessagesMaximumMixedPreviewAndRetainedBatchBounds(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	b := maximumMixedMessageBatch(f.worker, recipient)
	before := f.snapshot(false)
	p := f.preview(b)
	conserved(t, before, f.snapshot(false))
	if p.Counts != (coordimport.Counts{Jobs: 25, Checkpoints: 100, NewJobs: 25, Messages: 100, NewMessages: 100}) {
		t.Fatalf("maximum preview counts: %+v", p.Counts)
	}
	// Commit a full message batch here to exercise the retained message limit
	// under race. The ordinary budget test covers the full mixed apply.
	b.Jobs = nil
	receipt := checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "maximum-messages"), 200)
	if len(receipt.MessageMappings) != 100 || receipt.Counts.NewMessages != 100 || receipt.Revision != 1 {
		t.Fatal("maximum message batch was not fully admitted")
	}
	// Retained history can grow through another bounded batch. Reassigning its
	// extra message to an earlier 100-message batch is invalid provenance even
	// when the destination native graph and all source hashes remain genuine.
	next := messageBatch(f.worker, recipient, 1)
	next.Messages[0].SourceKey = "additional-root"
	next.Jobs = preparedBatch(f.worker, 1).Jobs
	added := checked[coordimport.Receipt](t, f.apply(next, f.preview(next), "additional"), 200)
	if added.Revision != 2 {
		t.Fatal("additional bounded history did not advance")
	}
	assertImportSnapshot(t, f)
	tx, err := f.store.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE coordination_import_messages SET import_revision=1,created_at=(SELECT created_at FROM coordination_import_batches WHERE project_id=? AND revision=1) WHERE project_id=? AND source_key='additional-root'`, f.project, f.project)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatal("batch corruption fixture did not move the additional message", n, err)
	}
	if err = coordimport.ValidateSnapshot(context.Background(), tx); err == nil {
		t.Fatal("oversized retained batch admitted")
	}
}
func TestPreparedMessagesMappedRecipientMissingRefusesPreview(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	b := messageBatch(f.worker, recipient, 0)
	receipt := checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "root"), 200)
	if _, err := f.store.DB().Exec(`DELETE FROM inbox_recipient_state WHERE message_id=?`, receipt.MessageMappings[0].MessageID); err != nil {
		t.Fatal(err)
	}
	b.ExpectedRevision = &receipt.Revision
	before := f.snapshot(false)
	errorIs(t, f.call("POST", f.base()+"/preview", f.admin, f.worker, "", b), 409, "coordination_import_conflict")
	conserved(t, before, f.snapshot(false))
}

func TestPreparedMessagesReadSparseRetainedAncestorsInEitherOrder(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	batch := messageBatch(f.worker, recipient, 0)
	template := batch.Messages[0]
	batch.Messages = nil
	for i := 0; i < 10; i++ {
		item := template
		item.SourceKey = fmt.Sprintf("sparse-%d", i)
		if i > 0 {
			item.ReplyToSourceKey = fmt.Sprintf("sparse-%d", i-1)
		}
		batch.Messages = append(batch.Messages, item)
	}
	initial := checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "seed-sparse-chain"), 200)
	if initial.Counts.NewMessages != 10 || initial.Revision != 1 {
		t.Fatalf("sparse fixture was not imported: %+v", initial)
	}
	original := batch.Messages
	batch.ExpectedRevision = &initial.Revision
	for _, order := range [][]int{{2, 5, 8}, {8, 5, 2}} {
		batch.Messages = []coordimportmodel.PreparedMessage{original[order[0]], original[order[1]], original[order[2]]}
		preview := f.preview(batch)
		got := checked[coordimport.Receipt](t, f.apply(batch, preview, fmt.Sprintf("sparse-%d-first", order[0])), 200)
		if got.Revision != 1 || got.Outcome != "unchanged" || got.Counts.UnchangedMessages != len(order) || len(got.MessageMappings) != len(order) {
			t.Fatalf("sparse retained batch %v: %+v", order, got)
		}
		for i, selected := range order {
			if got.MessageMappings[i] != initial.MessageMappings[selected] {
				t.Fatalf("source mapping changed in sparse order %v: %+v", order, got)
			}
		}
	}
}

func TestPreparedMixedSnapshotRequiresStandaloneMessageMapping(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	b := messageBatch(f.worker, recipient, 0)
	b.Jobs = preparedBatch(f.worker, 0).Jobs
	checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "mixed-originals"), 200)
	assertImportSnapshot(t, f)
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(t.Context(), "DELETE FROM coordination_import_messages WHERE project_id=?", f.project); err != nil {
		t.Fatal(err)
	}
	if err = coordimport.ValidateSnapshot(t.Context(), tx); err == nil {
		t.Fatal("job mapping obscured the missing standalone message mapping")
	}
}

func TestPreparedSnapshotRefusesLaterRevisionParent(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	b := messageBatch(f.worker, recipient, 0)
	checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "original-parent"), 200)
	b = messageBatch(f.worker, recipient, 1)
	b.Messages[0].SourceKey = "reply"
	b.Messages[0].ReplyToSourceKey = "root"
	checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "later-reply"), 200)
	assertImportSnapshot(t, f)
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Simulate a damaged historical import order while leaving both revisions
	// nonempty and preserving the related batch date and native thread graph.
	_, err = tx.ExecContext(t.Context(), `UPDATE coordination_import_messages SET import_revision=3-import_revision,
		created_at=(SELECT created_at FROM coordination_import_batches WHERE project_id=? AND revision=3-coordination_import_messages.import_revision)
		WHERE project_id=?`, f.project, f.project)
	if err != nil {
		t.Fatal(err)
	}
	if err = coordimport.ValidateSnapshot(t.Context(), tx); err == nil {
		t.Fatal("accepted a parent first imported after its reply")
	}
}

// Keep the native names, columns, indexes and foreign-key bindings. Only the
// relevant schema declaration differs in each disposable compatibility fixture.
func redeclareMapping(t *testing.T, f *importFixture, table string, change func(string) string) {
	t.Helper()
	tx, err := f.store.DB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var ddl string
	if err := tx.QueryRowContext(t.Context(), "SELECT sql FROM sqlite_schema WHERE type='table' AND name=?", table).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	next := change(ddl)
	if next == ddl {
		t.Fatal("fixture did not change its schema declaration")
	}
	for _, query := range []string{
		"ALTER TABLE " + table + " RENAME TO saved_mapping",
		next,
		"INSERT INTO " + table + " SELECT * FROM saved_mapping",
		"DROP TABLE saved_mapping",
	} {
		if _, err := tx.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestPreparedImportUsesExplicitBinaryMappingIdentity(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	for _, table := range []string{"coordination_import_records", "coordination_import_messages"} {
		redeclareMapping(t, f, table, func(ddl string) string {
			ddl = strings.Replace(ddl, "source_key TEXT NOT NULL", "source_key TEXT NOT NULL COLLATE NOCASE", 1)
			return strings.Replace(ddl, "PRIMARY KEY(project_id,source,source_key)", "PRIMARY KEY(project_id,source,source_key COLLATE BINARY)", 1)
		})
		// A lookup-only index must not tighten the writer's key contract.
		if _, err := f.store.DB().ExecContext(t.Context(), "CREATE INDEX "+table+"_lookup ON "+table+"(created_at)"); err != nil {
			t.Fatal(err)
		}
	}
	for i, key := range []string{"Root", "root"} {
		b := messageBatch(f.worker, recipient, int64(i))
		b.Messages[0].SourceKey = key
		b.Jobs = preparedBatch(f.worker, int64(i)).Jobs
		b.Jobs[0].SourceKey = key
		got := checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "separate-"+key), 200)
		if got.Counts.NewJobs != 1 || got.Counts.NewMessages != 1 {
			t.Fatalf("case-distinct mapping identity collapsed: %+v", got.Counts)
		}
	}
	assertImportSnapshot(t, f)
}

func TestPreparedImportSupportsImmediateBatchForeignKey(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	for _, table := range []string{"coordination_import_records", "coordination_import_messages"} {
		redeclareMapping(t, f, table, func(ddl string) string {
			return strings.Replace(ddl, " DEFERRABLE INITIALLY DEFERRED", "", 1)
		})
	}
	b := messageBatch(f.worker, recipient, 0)
	b.Jobs = preparedBatch(f.worker, 0).Jobs
	got := checked[coordimport.Receipt](t, f.apply(b, f.preview(b), "immediate-batch"), 200)
	if got.Counts.NewJobs != 1 || got.Counts.NewMessages != 1 {
		t.Fatalf("new mappings did not commit: %+v", got.Counts)
	}
	assertImportSnapshot(t, f)
}

func TestPreparedPendingMessagesRequireOnlyTheirRecipientsToResync(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Pending recipient")
	other := f.workerFor(f.project, "Acknowledged recipient")
	base := "/api/v1/projects/" + f.project
	type snapshot struct {
		Cursor string `json:"event_cursor"`
		Inbox  struct {
			Items []struct {
				ID           string `json:"id"`
				Seen         bool   `json:"seen"`
				Acknowledged bool   `json:"acknowledged"`
			} `json:"items"`
		} `json:"inbox"`
	}
	snap := func(worker string) snapshot {
		t.Helper()
		res := checked[snapshot](t, f.call("GET", base+"/inbox/"+worker+"/snapshot", f.admin, worker, "", nil), 200)
		if res.Cursor == "" {
			t.Fatal("missing snapshot cursor")
		}
		return res
	}
	getEvents := func(worker, cursor, options string) *httptest.ResponseRecorder {
		t.Helper()
		return f.call("GET", base+"/message-events?cursor="+url.QueryEscape(cursor)+options, f.admin, worker, "", nil)
	}
	saved, previousOther := snap(recipient), snap(other)
	if len(saved.Inbox.Items) != 0 || len(previousOther.Inbox.Items) != 0 {
		t.Fatal("fixture must start with an empty inbox")
	}
	batch := messageBatch(f.worker, recipient, 0)
	seen := batch.Messages[0]
	seen.SourceKey, seen.SeenAt = "seen", "2024-02-01T02:00:00Z"
	archived := seen
	archived.SourceKey, archived.RecipientWorkerID = "acknowledged", other
	archived.AcknowledgedAt = "2024-02-01T03:00:00Z"
	batch.Messages = append(batch.Messages, seen, archived)
	preview := f.preview(batch)
	receipt := checked[coordimport.Receipt](t, f.apply(batch, preview, "pending"), 200)

	requireResync := func(w *httptest.ResponseRecorder) {
		t.Helper()
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
			Cursor string `json:"cursor"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || w.Code != http.StatusConflict ||
			envelope.Error.Code != "resync_required" || envelope.Cursor != "" {
			t.Fatalf("expected explicit resync without cursor advancement: %d %s", w.Code, w.Body)
		}
	}
	requireResync(getEvents(recipient, saved.Cursor, ""))
	unaffected := checked[core.EventPage](t, getEvents(other, previousOther.Cursor, ""), 200)
	if len(unaffected.Items) != 0 || unaffected.Cursor == "" || unaffected.Cursor == previousOther.Cursor {
		t.Fatalf("acknowledged-only recipient feed did not skip silently: %+v", unaffected)
	}
	fresh := snap(recipient)
	want := map[string]bool{
		receipt.MessageMappings[0].MessageID: false,
		receipt.MessageMappings[1].MessageID: true,
	}
	if len(fresh.Inbox.Items) != len(want) {
		t.Fatalf("scoped snapshot failed to expose both pending imports: %+v", fresh.Inbox.Items)
	}
	for _, item := range fresh.Inbox.Items {
		if state, ok := want[item.ID]; !ok || state != item.Seen || item.Acknowledged {
			t.Fatalf("unexpected pending item %v", item)
		}
		delete(want, item.ID)
	}
	replayBefore := f.snapshot(false)
	checked[coordimport.Receipt](t, f.apply(batch, preview, "pending"), 200)
	conserved(t, replayBefore, f.snapshot(false))
	batch.ExpectedRevision = &receipt.Revision
	unchanged := checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "no-new-items"), 200)
	if unchanged.Outcome != "unchanged" {
		t.Fatal("no-op import was not retained as unchanged")
	}
	continued := checked[core.EventPage](t, getEvents(recipient, fresh.Cursor, ""), 200)
	if len(continued.Items) != 0 || continued.Cursor != fresh.Cursor {
		t.Fatalf("same-key or unchanged replay manufactured more event history: %+v", continued)
	}
	var historicalEvents, markers int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE event_type LIKE 'message.%'`).Scan(&historicalEvents); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM events WHERE event_type='inbox.resync'`).Scan(&markers); err != nil {
		t.Fatal(err)
	}
	if historicalEvents != 0 || markers != 1 {
		t.Fatalf("historical sends=%d, recipient markers=%d", historicalEvents, markers)
	}
	f.restart()
	requireResync(getEvents(recipient, saved.Cursor, ""))
	assertImportSnapshot(t, f)
}

func TestPreparedPendingMarkerPrecedesFollowingNativeSend(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	base := "/api/v1/projects/" + f.project
	snapshot := checked[struct {
		Cursor string `json:"event_cursor"`
	}](t, f.call("GET", base+"/inbox/"+recipient+"/snapshot", f.admin, recipient, "", nil), 200)
	if snapshot.Cursor == "" {
		t.Fatal("missing initial cursor")
	}
	batch := messageBatch(f.worker, recipient, 0)
	checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "pending-before-native"), 200)
	checked[map[string]any](t, f.call("POST", base+"/messages", f.admin, f.worker, "native-after-import", map[string]any{"recipient_worker_id": recipient, "body": "Native after pending import"}), 201)
	for _, options := range []string{"", "&wait_ms=100"} {
		resp := f.call("GET", base+"/message-events?cursor="+url.QueryEscape(snapshot.Cursor)+options, f.admin, recipient, "", nil)
		errorIs(t, resp, http.StatusConflict, "resync_required")
		var page core.EventPage
		if err := json.Unmarshal(resp.Body.Bytes(), &page); err != nil || page.Cursor != "" {
			t.Fatalf("import barrier advanced a retained cursor: %v", err)
		}
	}
}

func TestPreparedMessageImportKeepsRetainedDottedProjectAcrossPreviewApplyAndSnapshot(t *testing.T) {
	f := newImportFixture(t)
	f.project = "legacy.project"
	if _, err := f.store.DB().ExecContext(t.Context(), `INSERT INTO projects(id,name,github_repository_id,repository)
		VALUES('legacy.project','Retained project',993,'owner/legacy');
		INSERT INTO project_handles(project_id,handle) VALUES('legacy.project','legacy-handle');`); err != nil {
		t.Fatal(err)
	}
	f.worker = f.workerFor(f.project, "Legacy importer")
	recipient := f.workerFor(f.project, "Legacy recipient")
	batch := messageBatch(f.worker, recipient, 0)
	batch.RepositoryID = 993
	preview := f.preview(batch)
	// Both route selectors resolve to the same exact retained project.
	f.project = "legacy-handle"
	receipt := checked[coordimport.Receipt](t, f.apply(batch, preview, "retained-dotted-project"), 200)
	if receipt.Counts != preview.Counts || receipt.Revision != 1 || len(receipt.MessageMappings) != 1 {
		t.Fatalf("preview and apply disagree: %+v / %+v", preview, receipt)
	}
	assertImportSnapshot(t, f)
}

func TestPreparedImportUTF16ReadsRetainedJobAndMessageDigests(t *testing.T) {
	ctx := t.Context()
	f := &importFixture{t: t, dir: filepath.Join(t.TempDir(), "private")}
	if err := os.Mkdir(f.dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.dir, "firecontroller.sqlite")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	predecessor, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := predecessor.ExecContext(ctx, `PRAGMA encoding='UTF-16le'; CREATE TABLE encoding_seed(value); DROP TABLE encoding_seed;`); err != nil {
		_ = predecessor.Close()
		t.Fatal(err)
	}
	if err := predecessor.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f.store != nil {
			_ = f.store.Close()
		}
	})
	f.open()
	var encoding string
	if err := f.store.DB().QueryRowContext(ctx, "PRAGMA encoding").Scan(&encoding); err != nil || encoding != "UTF-16le" {
		t.Fatalf("native store must retain the actual predecessor encoding: %q, %v", encoding, err)
	}
	token, err := os.ReadFile(filepath.Join(f.dir, "bootstrap-admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	f.admin = strings.TrimSpace(string(token))
	f.project = f.projectFor("owner/one")
	f.worker = f.workerFor(f.project, "Importer")
	recipient := f.workerFor(f.project, "Recipient")
	batch := messageBatch(f.worker, recipient, 0)
	// The wire limit is 16 KiB, which occupies 32 KiB in UTF-16le.
	batch.Messages[0].Body = strings.Repeat("a", inbox.MaxBodyBytes)
	batch.Jobs = preparedBatch(f.worker, 0).Jobs
	receipt := checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "utf16-first"), 200)
	if receipt.Revision != 1 || receipt.Counts.NewJobs != 1 || receipt.Counts.NewMessages != 1 {
		t.Fatal("fresh UTF-16 import did not record both native mappings", receipt)
	}
	if len(receipt.MessageMappings) != 1 {
		t.Fatalf("expected one native message mapping: %+v", receipt.MessageMappings)
	}
	var storedBodyBytes int
	if err := f.store.DB().QueryRowContext(ctx, `SELECT octet_length(body) FROM inbox_messages WHERE project_id=? AND id=?`,
		f.project, receipt.MessageMappings[0].MessageID).Scan(&storedBodyBytes); err != nil || storedBodyBytes != 2*inbox.MaxBodyBytes {
		t.Fatalf("UTF-16 body storage size = %d, want %d: %v", storedBodyBytes, 2*inbox.MaxBodyBytes, err)
	}
	batch.ExpectedRevision = &receipt.Revision
	preview := f.preview(batch)
	if preview.Counts.UnchangedMessages != 1 || preview.Counts.UnchangedJobs != 1 {
		t.Fatal("retained UTF-16 digests did not compare as exact replays", preview)
	}
	second := checked[coordimport.Receipt](t, f.apply(batch, preview, "utf16-unchanged"), 200)
	if second.Revision != receipt.Revision || second.Outcome != "unchanged" {
		t.Fatal("UTF-16 exact selection created a new revision", second)
	}
	assertImportSnapshot(t, f)
}

// Keep a small real-API counterpart in the instrumented suite: cross two
// chunk boundaries and replay the final committed append without extra writes.
func TestPreparedMessageImportExtendsRetainedHistoryAcrossChunks(t *testing.T) {
	testPreparedMessageImportExtendsHistory(t, 16, 8, true)
}

func testPreparedMessageImportExtendsHistory(t *testing.T, depth, chunk int, checkReplay bool) {
	t.Helper()
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	key := func(i int) string { return fmt.Sprintf("historical-message-%05d", i) }
	revision := int64(0)
	for first := 0; first <= depth; first += chunk {
		b := messageBatch(f.worker, recipient, revision)
		b.Messages = nil
		for i := first; i < min(first+chunk, depth+1); i++ {
			item := coordimportmodel.PreparedMessage{
				SourceKey: key(i), SenderWorkerID: f.worker, RecipientWorkerID: recipient,
				Body: "Historical conversation", CreatedAt: "2024-02-01T00:00:00Z",
			}
			if i != 0 {
				item.ReplyToSourceKey = key(i - 1)
			}
			b.Messages = append(b.Messages, item)
		}
		began := time.Now()
		preview := f.preview(b)
		previewElapsed := time.Since(began)
		began = time.Now()
		idempotencyKey := "history-depth-" + key(first)
		response := f.apply(b, preview, idempotencyKey)
		receipt := checked[coordimport.Receipt](t, response, http.StatusOK)
		applyElapsed := time.Since(began)
		if receipt.Revision != revision+1 || receipt.Counts.NewMessages != len(b.Messages) || len(receipt.MessageMappings) != len(b.Messages) {
			t.Fatalf("depth %d: wrong committed receipt: %+v", first, receipt)
		}
		revision = receipt.Revision
		if first == depth {
			t.Logf("one appended message after %d retained: preview %s; apply %s", depth, previewElapsed, applyElapsed)
			if checkReplay {
				before := f.snapshot(false)
				replayed := f.apply(b, preview, idempotencyKey)
				checked[coordimport.Receipt](t, replayed, http.StatusOK)
				if replayed.Body.String() != response.Body.String() {
					t.Fatal("final append did not replay its exact receipt")
				}
				conserved(t, before, f.snapshot(false))
				assertImportSnapshot(t, f)
			}
		}
	}
}

func TestPreparedMessagesDamagedOriginalIsMappingConflict(t *testing.T) {
	for _, selectAncestor := range []bool{false, true} {
		t.Run(fmt.Sprintf("ancestor=%t", selectAncestor), func(t *testing.T) {
			f := newImportFixture(t)
			recipient := f.workerFor(f.project, "Recipient")
			root := messageBatch(f.worker, recipient, 0)
			receipt := checked[coordimport.Receipt](t, f.apply(root, f.preview(root), "original"), 200)
			wanted := messageBatch(f.worker, recipient, 1)
			if selectAncestor {
				wanted.Messages[0].SourceKey = "child"
				wanted.Messages[0].ReplyToSourceKey = "root"
				checked[coordimport.Receipt](t, f.apply(wanted, f.preview(wanted), "child"), 200)
				wanted = messageBatch(f.worker, recipient, 2)
				wanted.Messages[0].SourceKey = "grandchild"
				wanted.Messages[0].ReplyToSourceKey = "child"
			}
			preview := f.preview(wanted)
			if _, err := f.store.DB().Exec("UPDATE inbox_messages SET body=? WHERE project_id=? AND id=?", "Retained fixture mismatch", f.project, receipt.MessageMappings[0].MessageID); err != nil {
				t.Fatal(err)
			}
			errorIs(t, f.call("POST", f.base()+"/preview", f.admin, f.worker, "", wanted), 409, "coordination_import_conflict")
			errorIs(t, f.apply(wanted, preview, "after-damage"), 409, "coordination_import_conflict")
		})
	}
}
