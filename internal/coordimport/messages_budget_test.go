//go:build !race

package coordimport_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/benhook1013/FireController/internal/coordimport"
)

// The maximum mixed batch must pass through the real HTTP writer deadline
// without race instrumentation. Smaller graph and replay tests still run with it.
func TestPreparedMessagesMaximumMixedBatch(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	b := messageBatch(f.worker, recipient, 0)
	m := b.Messages[0]
	b.Messages = nil
	for i := 0; i < 100; i++ {
		item := m
		item.SourceKey = fmt.Sprintf("root-%03d", i)
		b.Messages = append(b.Messages, item)
	}
	job := preparedBatch(f.worker, 0).Jobs[0]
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
	before := f.snapshot(false)
	p := f.preview(b)
	conserved(t, before, f.snapshot(false))
	if p.Counts.Jobs != 25 || p.Counts.Checkpoints != 100 || p.Counts.Messages != 100 {
		t.Fatal("maximum preview counts")
	}
	receipt := checked[coordimport.Receipt](t, f.apply(b, p, "maximum"), 200)
	if len(receipt.Mappings) != 25 || len(receipt.MessageMappings) != 100 || receipt.Counts.NewMessages != 100 || receipt.Revision != 1 {
		t.Fatal("maximum receipt")
	}
	assertImportSnapshot(t, f)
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
	t.Run("retained_batch_limit", func(t *testing.T) {
		tx, err := f.store.DB().BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.Exec(`UPDATE coordination_import_messages SET import_revision=1,created_at=(SELECT created_at FROM coordination_import_batches WHERE project_id=? AND revision=1) WHERE project_id=? AND source_key='additional-root'`, f.project, f.project); err != nil {
			t.Fatal(err)
		}
		if err = coordimport.ValidateSnapshot(context.Background(), tx); err == nil {
			t.Fatal("oversized retained batch admitted")
		}
	})
}

// The ordinary supported-depth test exercises only the existing import
// APIs. Each chunk is a real approved import, not an injected native graph.
// A successful final apply must satisfy the actual Store writer deadline.
func TestPreparedMessageImportExtendsTenThousandRetainedMessages(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 10,000-message retained thread through the import API")
	}
	testPreparedMessageImportExtendsHistory(t, 10_000, 100, false)
}
