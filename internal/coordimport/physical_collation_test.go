package coordimport_test

import (
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/coordimport"
)

func TestPreparedImportAcceptsLowercaseBinaryKeyCollation(t *testing.T) {
	f := newImportFixture(t)
	recipient := f.workerFor(f.project, "Recipient")
	for _, table := range []string{"coordination_import_records", "coordination_import_messages"} {
		redeclareMapping(t, f, table, func(ddl string) string {
			return strings.Replace(ddl, "PRIMARY KEY(project_id,source,source_key)", "PRIMARY KEY(project_id,source,source_key COLLATE binary)", 1)
		})
	}

	for i, key := range []string{"Root", "root"} {
		revision := int64(i)
		batch := messageBatch(f.worker, recipient, revision)
		batch.Messages[0].SourceKey = key
		batch.Jobs = preparedBatch(f.worker, revision).Jobs
		batch.Jobs[0].SourceKey = key
		receipt := checked[coordimport.Receipt](t, f.apply(batch, f.preview(batch), "binary-"+key), 200)
		if receipt.Counts.NewJobs != 1 || receipt.Counts.NewMessages != 1 {
			t.Fatalf("case-distinct mapping identity collapsed: %+v", receipt.Counts)
		}
	}
	assertImportSnapshot(t, f)
}
