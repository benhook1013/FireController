package reviewexec

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

// ActionsJobLogBytes bounds one job-log answer, well under MCP transport limits.
const ActionsJobLogBytes = 96 << 10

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
type actionsJobLogReader interface {
	ReadActionsJobLog(context.Context, string, int64, int64, int64, int64) (reviewprovider.ActionsJobLog, error)
}

// ObserveActionsJobLog reads one job log of the bound repository through the
// shared one-shot diagnostic permit. offset -1 selects failure excerpts, from
// scanFrom when resuming a cut scan (-1 reads the end first).
func (e *Engine) ObserveActionsJobLog(ctx context.Context, scope core.Scope, jobID, offset, scanFrom int64) (ActionsJobLog, error) {
	if ctx == nil || e == nil || e.store == nil || jobID <= 0 || offset < -1 || scanFrom < -1 || offset >= 0 && scanFrom >= 0 {
		return ActionsJobLog{}, invalid()
	}
	answer, err := e.observeActionsRead(ctx, scope, &actionsDiagnosticRequest{jobID: jobID, offset: offset, scanFrom: scanFrom})
	return answer.log, err
}

func joinJobLog(lines []reviewprovider.ActionsJobLogLine) *ActionsJobLogText {
	if len(lines) == 0 {
		return nil
	}
	text := make([]string, len(lines))
	for i, line := range lines {
		text[i] = line.Text
	}
	return &ActionsJobLogText{Offset: lines[0].Offset, Text: strings.Join(text, "\n")}
}

func projectActionsJobLog(request *actionsDiagnosticRequest, facts reviewprovider.ActionsJobLog) (ActionsJobLog, error) {
	b := request.binding
	if facts.JobID != request.jobID || facts.TotalBytes < 0 {
		return ActionsJobLog{}, actionsDiagnosticUnavailable()
	}
	out := ActionsJobLog{ProjectID: b.project, Repository: b.repository, RepositoryID: b.repositoryID, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano), JobID: facts.JobID, TotalBytes: facts.TotalBytes, TotalLines: facts.TotalLines, Truncated: facts.Truncated, FailureLines: facts.Failures, MoreFailures: facts.MoreMarks, ScannedBytes: facts.ScannedBytes}
	if facts.ResumeOffset >= 0 && request.offset < 0 {
		resume := facts.ResumeOffset
		out.ResumeOffset = &resume
	}
	if request.offset >= 0 {
		out.Page = joinJobLog(facts.Page)
		if out.Page == nil {
			out.Page = &ActionsJobLogText{Offset: request.offset}
		}
		if facts.NextOffset >= 0 {
			next := facts.NextOffset
			out.NextOffset = &next
		}
	} else {
		for _, window := range facts.Excerpts {
			out.Excerpts = append(out.Excerpts, *joinJobLog(window))
		}
		out.Tail = joinJobLog(facts.Tail)
	}
	// Trim the earliest excerpts first: the latest failures and the tail are
	// usually the cause. Their offsets stay listed for paging.
	for {
		raw, err := json.Marshal(out)
		if err != nil {
			return ActionsJobLog{}, actionsDiagnosticUnavailable()
		}
		if len(raw)+1 <= ActionsJobLogBytes {
			return out, nil
		}
		if len(out.Excerpts) == 0 {
			return ActionsJobLog{}, actionsDiagnosticUnavailable()
		}
		out.MoreFailures = append([]int64{out.Excerpts[0].Offset}, out.MoreFailures...)
		out.Excerpts, out.OmittedText = out.Excerpts[1:], out.OmittedText+1
	}
}
