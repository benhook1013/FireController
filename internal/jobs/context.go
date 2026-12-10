package jobs

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
)

const maxJobContext = core.RetainedJobHistoryFixedBytes

func contextUnavailable() error {
	return core.Fail("storage_unavailable", "Stored job context is unavailable.", 500)
}
func contextTime(value string) bool {
	at, err := time.Parse(time.RFC3339Nano, value)
	return err == nil && !at.IsZero() && len(value) <= 64
}

// A stored owner is an opaque retained assignment recipient, not a worker
// selector. The assignment envelope supplies the existing size bound.
func validRetainedJobOwner(value string) bool {
	if value == "" {
		return true
	}
	if len(value) > core.MaxEventPayloadBytes || !utf8.ValidString(value) {
		return false
	}
	encoded, err := json.Marshal(struct {
		RecipientWorkerID string `json:"recipient_worker_id"`
	}{RecipientWorkerID: value})
	return err == nil && len(encoded) <= core.MaxEventPayloadBytes
}

// The callers bind this field to the authenticated or joined stored project.
// Its JSON form must be valid UTF-8, but it is not a route selector.
func validStoredJobProjectID(value string) bool {
	return value != "" && utf8.ValidString(value)
}

func validContextJob(value job) bool {
	return validPrimaryID(value.ID) && validStoredJobProjectID(value.ProjectID) && validRetainedJobOwner(value.WorkerID) && value.Revision > 0 && value.Title == strings.TrimSpace(value.Title) && utf8.ValidString(value.Title) && utf8.ValidString(value.Brief) && validateContent(value.Title, value.Brief, value.Status) == nil && contextTime(value.CreatedAt) && contextTime(value.UpdatedAt)
}
func validContextCheckpoint(value fullCheckpoint, current job) bool {
	return value.ProjectID == current.ProjectID && value.JobID == current.ID && validPrimaryID(value.ID) && validPrimaryID(value.ActorID) && (value.WorkerID == "" || validPrimaryID(value.WorkerID)) && value.Sequence > 0 && value.JobRevision <= current.Revision && contextTime(value.CreatedAt) && value.Evidence != nil && validateCheckpoint(checkpointRequest{ExpectedJobRevision: value.JobRevision, Done: value.Done, Next: value.Next, Blocker: &value.Blocker, Evidence: value.Evidence}) == nil
}
