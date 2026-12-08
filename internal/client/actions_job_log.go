package client

import (
	"context"
	"encoding/json"
	"net/http"
)

type ActionsJobLogOptions struct {
	JobID    int64  `json:"job_id"`
	Offset   *int64 `json:"offset,omitempty"`
	ScanFrom *int64 `json:"scan_from,omitempty"`
}
type ActionsJobLogText struct {
	Offset int64  `json:"offset"`
	Text   string `json:"text"`
}
type ActionsJobLog struct {
	ProjectID    string              `json:"project_id"`
	Repository   string              `json:"repository"`
	RepositoryID int64               `json:"repository_id"`
	ObservedAt   string              `json:"observed_at"`
	JobID        int64               `json:"job_id"`
	TotalBytes   int64               `json:"total_bytes"`
	TotalLines   int64               `json:"total_lines"`
	Truncated    bool                `json:"truncated"`
	ScannedBytes int64               `json:"scanned_bytes"`
	ResumeOffset *int64              `json:"resume_offset,omitempty"`
	FailureLines int64               `json:"failure_lines"`
	Excerpts     []ActionsJobLogText `json:"excerpts,omitempty"`
	MoreFailures []int64             `json:"more_failure_offsets,omitempty"`
	OmittedText  int                 `json:"omitted_excerpts,omitempty"`
	Tail         *ActionsJobLogText  `json:"tail,omitempty"`
	Page         *ActionsJobLogText  `json:"page,omitempty"`
	NextOffset   *int64              `json:"next_offset,omitempty"`
}

const actionsJobLogBytes = 96 << 10

func ValidateActionsJobLogOptions(o ActionsJobLogOptions) error {
	if o.JobID <= 0 || o.Offset != nil && *o.Offset < 0 || o.ScanFrom != nil && (*o.ScanFrom < 0 || o.Offset != nil) {
		return validation()
	}
	return nil
}

// ActionsJobLog reads one job log of the bound repository as failure excerpts
// (no offset) or one page of whole lines from offset.
func (c *Client) ActionsJobLog(ctx context.Context, o ActionsJobLogOptions) (ActionsJobLog, error) {
	if ValidateActionsJobLogOptions(o) != nil {
		return ActionsJobLog{}, validation()
	}
	body, err := json.Marshal(o)
	if err != nil {
		return ActionsJobLog{}, validation()
	}
	var out ActionsJobLog
	err = c.requestWithTimeout(ctx, http.MethodPost, c.projectPath("reviews", "actions-job-log", "observe"), nil, true, "", body, http.StatusOK, false, &out, actionsJobLogBytes, decodeReviewResponse, nil, ActionsDiagnosticBudget)
	if err != nil {
		return ActionsJobLog{}, actionsDiagnosticFailure(err)
	}
	if out.ProjectID != c.identity.ProjectID || out.JobID != o.JobID || out.TotalBytes < 0 || (o.Offset == nil) != (out.Page == nil) {
		return ActionsJobLog{}, invalidResponse()
	}
	return out, nil
}
