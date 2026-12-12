package coordimport

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/inbox"
	"github.com/benhook1013/FireController/internal/jobs"
)

func TestRetainedApplyRequestBytesMatchesNormalizedWireFraming(t *testing.T) {
	const at = "2026-12-01T00:00:00Z"
	var expected int64 = 24
	job := jobs.PreparedJob{SourceKey: "job-é", Title: "Résumé & notes", Brief: "Work update", WorkerID: "worker-a", Status: "active", SourceRevision: 1, CreatedAt: at, UpdatedAt: at}
	message := inbox.PreparedMessage{SourceKey: "message-é", SenderWorkerID: "worker-a", RecipientWorkerID: "worker-b", Body: "Café 🐇 says \"ready\".\n<ok>", CreatedAt: at}
	otherMessage := message
	otherMessage.SourceKey = "message-next"
	otherJob := job
	otherJob.SourceKey = "job-next"

	for _, tt := range []struct {
		name string
		jobs []jobs.PreparedJob
		msgs []inbox.PreparedMessage
	}{
		{"jobs_only", []jobs.PreparedJob{job, otherJob}, nil},
		{"messages_only", nil, []inbox.PreparedMessage{message, otherMessage}},
		{"both_arrays", []jobs.PreparedJob{job, otherJob}, []inbox.PreparedMessage{message, otherMessage}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			batch, _, err := Normalize(Batch{Version: 1, RepositoryID: 1, ExpectedRevision: &expected, Source: "Résumé & <notes>", SourceSHA256: strings.Repeat("a", 64), Jobs: tt.jobs, Messages: tt.msgs})
			if err != nil {
				t.Fatal(err)
			}
			var fragments int64
			count := func(item any) {
				t.Helper()
				data, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				fragments += int64(len(data))
			}
			for _, item := range batch.Jobs {
				count(item)
			}
			for _, item := range batch.Messages {
				count(item)
			}
			wrapped, err := json.Marshal(ApplyRequest{PreviewSHA256: strings.Repeat("0", 64), Batch: batch})
			if err != nil {
				t.Fatal(err)
			}
			got, err := retainedApplyRequestBytes(batch.Source, batch.SourceSHA256, expected, int64(len(batch.Jobs)), int64(len(batch.Messages)), fragments)
			if err != nil || got != int64(len(wrapped)) {
				t.Fatalf("retained request is %d bytes, actual wire is %d bytes: %v", got, len(wrapped), err)
			}
		})
	}
}
