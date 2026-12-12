package reviewexec

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

const ciWatchFailedTestsBudget = 3 * time.Second

type CIWatchFailedJob struct {
	WorkflowID     int64    `json:"workflow_id"`
	RunID          int64    `json:"run_id"`
	RunAttempt     int64    `json:"run_attempt"`
	JobID          int64    `json:"job_id"`
	CheckRunID     int64    `json:"check_run_id"`
	GateCheckRunID int64    `json:"gate_check_run_id"`
	Tests          []string `json:"tests,omitempty"`
	// Name and URL are sent only to callers that opt in with X-FC-CI-Failed-Jobs.
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
}

type ciFailureNamesReader interface {
	CIFailedTestNames(context.Context, string, int64) []string
}

func ciWatchFailedJobDetails(o reviewprovider.CIObservation, checks []SourceCIContext) []CIWatchFailedJob {
	if o.Actions == nil || o.Actions.HeadSHA != o.SelectedCommitSHA || o.Actions.RepositoryID != o.Target.RepositoryID || !strings.EqualFold(o.Actions.Repository, o.Target.Repository) {
		return nil
	}
	var out []CIWatchFailedJob
	seenJobs := map[int64]bool{}
	seenChecks := map[int64]bool{}
	seenGate := map[int64]bool{}
	for _, check := range checks {
		if len(out) == 3 {
			break
		}
		if check.State != "failed" || check.CheckRun == nil || check.CheckRun.Status != "completed" || check.CheckRun.Conclusion != "failure" || seenGate[check.CheckRun.ID] {
			continue
		}
		gate := check.CheckRun.ID
		seenGate[gate] = true
		var attempt *reviewprovider.ActionsAttempt
		matches := 0
		for i := range o.Attempts {
			a := &o.Attempts[i]
			if !ciWatchCurrentFailureAttempt(o, *a) {
				continue
			}
			for _, j := range a.Jobs {
				if j.CheckRunID != gate {
					continue
				}
				matches++
				if validCIFailedJob(j, o.SelectedCommitSHA) && j.Name == check.Context {
					attempt = a
				}
			}
		}
		if matches != 1 || attempt == nil {
			continue
		}
		// CI may require only an aggregate job. Inspect other failures in the same
		// proven workflow attempt first; that is not a dependency-graph claim.
		ids, checkIDs := map[int64]int{}, map[int64]int{}
		for _, j := range attempt.Jobs {
			ids[j.ID]++
			checkIDs[j.CheckRunID]++
		}
		for _, gateOnly := range []bool{false, true} {
			for _, j := range attempt.Jobs {
				if len(out) == 3 {
					break
				}
				if (j.CheckRunID == gate) != gateOnly || !validCIFailedJob(j, o.SelectedCommitSHA) || ids[j.ID] != 1 || checkIDs[j.CheckRunID] != 1 || seenJobs[j.ID] || seenChecks[j.CheckRunID] {
					continue
				}
				seenJobs[j.ID] = true
				seenChecks[j.CheckRunID] = true
				row := CIWatchFailedJob{WorkflowID: attempt.WorkflowID, RunID: attempt.RunID, RunAttempt: attempt.RunAttempt, JobID: j.ID, CheckRunID: j.CheckRunID, GateCheckRunID: gate, Name: j.Name}
				out = append(out, row)
			}
		}
	}
	return out
}

func ciWatchCurrentFailureAttempt(o reviewprovider.CIObservation, a reviewprovider.ActionsAttempt) bool {
	if a.State != "complete" || a.HeadSHA != o.SelectedCommitSHA || a.RepositoryID != o.Target.RepositoryID || !strings.EqualFold(a.Repository, o.Target.Repository) || a.RunID <= 0 || a.RunAttempt <= 0 || a.WorkflowID <= 0 || a.CheckSuiteID <= 0 {
		return false
	}
	matches := 0
	for _, r := range o.Actions.Runs {
		if r.ID == a.RunID && r.RunAttempt == a.RunAttempt && r.CheckSuiteID == a.CheckSuiteID && r.WorkflowID == a.WorkflowID && r.RepositoryID == a.RepositoryID && r.HeadSHA == a.HeadSHA && strings.EqualFold(r.Repository, a.Repository) {
			matches++
		}
	}
	return matches == 1
}

func validCIFailedJob(j reviewprovider.ActionsJob, head string) bool {
	return j.ID > 0 && j.CheckRunID > 0 && j.HeadSHA == head && j.Status == "completed" && j.Conclusion == "failure"
}

func (s *lifecycleSchedule) claimCIFailureNames(b ciWatchBinding) (ciFailureNamesReader, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reader, ok := s.readers[b.capability].(ciFailureNamesReader)
	if !ok || s.ciFailureLogBusy[b.account] {
		return nil, nil
	}
	if s.ciFailureLogBusy == nil {
		s.ciFailureLogBusy = map[string]bool{}
	}
	s.ciFailureLogBusy[b.account] = true
	return reader, func() { s.mu.Lock(); defer s.mu.Unlock(); delete(s.ciFailureLogBusy, b.account) }
}

func enrichCIWatchFailures(ctx context.Context, reader ciFailureNamesReader, item *CIWatchItem) {
	item.FailureDetailState = "unavailable"
	item.FailedJobTests = append([]CIWatchFailedJob(nil), item.FailedJobTests...)
	for i := range item.FailedJobTests {
		if ctx.Err() != nil {
			return
		}
		row := &item.FailedJobTests[i]
		row.Tests = reader.CIFailedTestNames(ctx, item.failedJobRepository, row.JobID)
		if len(row.Tests) > 0 {
			item.FailureDetailState = "available"
		}
	}
}

// ciWatchFailedJobRows returns a copy of the failed job rows for one target.
// Job names and GitHub links are added only for callers that opted in, so
// strict older clients never receive fields they do not know.
func ciWatchFailedJobRows(rows []CIWatchFailedJob, target CIWatchTarget, repository string) []CIWatchFailedJob {
	if len(rows) == 0 {
		return nil
	}
	out := make([]CIWatchFailedJob, len(rows))
	for i, row := range rows {
		row.Tests = append([]string(nil), row.Tests...)
		if len(row.Tests) == 0 {
			row.Tests = nil
		}
		row.Name, row.URL = "", ""
		if target.IncludeFailedJobs {
			row.Name = ciWatchJobName(rows[i].Name)
			if ciWatchRepository.MatchString(repository) {
				row.URL = fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", repository, row.RunID, row.JobID)
			}
		}
		out[i] = row
	}
	return out
}

var ciWatchRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)

// ciWatchJobName keeps a provider job name short and printable.
func ciWatchJobName(name string) string {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	if r := []rune(name); len(r) > 200 {
		name = string(r[:200])
	}
	return name
}
