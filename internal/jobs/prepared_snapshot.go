package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"sort"
	"time"

	"github.com/benhook1013/FireController/internal/strictjson"
)

type PreparedSnapshotReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ValidatePreparedSnapshot verifies immutable imported originals, allowing the
// ordinary current job and later native revisions to evolve after adoption.
func ValidatePreparedSnapshot(ctx context.Context, db PreparedSnapshotReader, project, id string, item PreparedJob, checkpointIDs []string) error {
	item, err := NormalizePreparedJob(item)
	if err != nil {
		return err
	}
	if len(checkpointIDs) != len(item.Checkpoints) {
		return preparedJobInvalid()
	}
	originalEntry := historyEntry{Revision: 1}
	var state sql.NullString
	if err = db.QueryRowContext(ctx, `SELECT actor_id,CASE WHEN typeof(state_json)='text' AND length(CAST(state_json AS BLOB))<=? THEN state_json END,created_at FROM job_history WHERE project_id=? AND job_id=? AND revision=1`, maxJobContext, project, id).Scan(&originalEntry.ActorID, &state, &originalEntry.CreatedAt); err != nil {
		return err
	}
	originalEntry.State = []byte(state.String)
	if !state.Valid || !validStoredJobHistory(originalEntry, project, id) {
		return preparedJobInvalid()
	}
	var fields map[string]json.RawMessage
	if strictjson.Decode(originalEntry.State, &fields) != nil {
		return preparedJobInvalid()
	}
	rawProgress, provided := fields["progress"]
	// Prepared imports are written with canonical progress. The ordinary history
	// reader still accepts older native revisions written before progress existed.
	if !provided {
		return preparedJobInvalid()
	}
	delete(fields, "progress")
	baseBody, err := json.Marshal(fields)
	if err != nil {
		return preparedJobInvalid()
	}
	var original job
	if strictjson.Decode(baseBody, &original) != nil || originalEntry.ActorID != "imported-history" || originalEntry.CreatedAt != item.UpdatedAt || original != (job{ID: id, ProjectID: project, Title: item.Title, Brief: item.Brief, WorkerID: item.WorkerID, Status: item.Status, Revision: 1, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt}) {
		return preparedJobInvalid()
	}
	var importedProgress progress
	if bytes.Equal(bytes.TrimSpace(rawProgress), []byte("null")) || strictjson.Decode(rawProgress, &importedProgress) != nil {
		return preparedJobInvalid()
	}
	indices := make([]int, len(item.Checkpoints))
	for i := range indices {
		indices[i] = i
	}
	sort.Slice(indices, func(a, b int) bool {
		left, _ := time.Parse(time.RFC3339Nano, item.Checkpoints[indices[a]].CreatedAt)
		right, _ := time.Parse(time.RFC3339Nano, item.Checkpoints[indices[b]].CreatedAt)
		if !left.Equal(right) {
			return left.Before(right)
		}
		return checkpointIDs[indices[a]] < checkpointIDs[indices[b]]
	})
	expected := emptyProgress()
	if len(indices) > 0 {
		last := item.Checkpoints[indices[len(indices)-1]]
		expected = progress{Summary: last.Done, Next: last.Next, Blocker: last.Blocker, Evidence: last.Evidence}
	}
	if !validProgress(importedProgress) || !reflect.DeepEqual(importedProgress, expected) {
		return preparedJobInvalid()
	}
	var lastSequence int64
	for i, cp := range item.Checkpoints {
		var jobID, storedActor, worker, done, next, blocker, evidence, at string
		var rev, sequence int64
		if err = db.QueryRowContext(ctx, `SELECT job_id,job_revision,actor_id,worker_id,done,next,blocker,evidence_json,created_at,sequence FROM job_checkpoints WHERE project_id=? AND id=?`, project, checkpointIDs[i]).Scan(&jobID, &rev, &storedActor, &worker, &done, &next, &blocker, &evidence, &at, &sequence); err != nil {
			return err
		}
		var refs []string
		if json.Unmarshal([]byte(evidence), &refs) != nil || sequence <= lastSequence || jobID != id || rev != 1 || storedActor != cp.ActorID || worker != cp.WorkerID || done != cp.Done || next != cp.Next || blocker != cp.Blocker || at != cp.CreatedAt || !reflect.DeepEqual(refs, cp.Evidence) {
			return preparedJobInvalid()
		}
		lastSequence = sequence
	}
	return nil
}
