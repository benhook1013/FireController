package jobs

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/benhook1013/FireController/internal/core"
)

func jobHistoryUnavailable() error {
	return core.Fail("storage_unavailable", "Stored job history is unavailable.", http.StatusInternalServerError)
}

// Native snapshots before unified progress legitimately omit progress. Validate
// both supported shapes without changing their retained representation.
// A normal history read also has an absolute response ceiling, independent
// of the additional allowance used to verify an opaque retained project ID.
const boundedHistoryReadState = `CASE WHEN octet_length(h.state_json)<=?*octet_length('a') THEN ` + retainedHistoryState + ` END`

func validStoredJobHistory(item historyEntry, projectID, jobID string) bool {
	return len(item.State) <= maxProgressHistory && fitsRetainedHistoryState(len(item.State), len(projectID)) && validStoredJobHistoryContents(item, projectID, jobID)
}

func validStoredJobHistoryContents(item historyEntry, projectID, jobID string) bool {
	_, _, valid := decodeStoredJobHistory(item, projectID, jobID)
	return valid
}

func decodeStoredJobHistory(item historyEntry, projectID, jobID string) (job, *progress, bool) {
	var fields map[string]json.RawMessage
	if rejectNullFields(item.State, &fields) != nil {
		return job{}, nil, false
	}
	for _, name := range []string{"id", "project_id", "title", "brief", "worker_id", "status", "revision", "created_at", "updated_at"} {
		if _, ok := fields[name]; !ok {
			return job{}, nil, false
		}
	}
	var retainedProgress *progress
	if raw, ok := fields["progress"]; ok {
		var p progress
		if rejectNullFields(raw, &p) != nil || !validProgress(p) {
			return job{}, nil, false
		}
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw, &nested) != nil {
			return job{}, nil, false
		}
		for _, name := range []string{"summary", "next", "blocker", "evidence"} {
			value, ok := nested[name]
			if !ok || strings.TrimSpace(string(value)) == "null" {
				return job{}, nil, false
			}
		}
		retainedProgress = &p
		delete(fields, "progress")
	}
	flat, err := json.Marshal(fields)
	var state job
	valid := err == nil && rejectNullFields(flat, &state) == nil && state.ID == jobID && state.ProjectID == projectID && state.Revision == item.Revision && validContextJob(state) && validPrimaryID(item.ActorID) && contextTime(item.CreatedAt)
	return state, retainedProgress, valid
}
