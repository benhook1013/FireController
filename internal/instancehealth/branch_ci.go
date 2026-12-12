package instancehealth

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
)

// branchCIKind is a watched branch whose head CI is red: something merged or
// pushed there broke it, and every PR based on it inherits the break. The
// branches are each project's own setting (core.WatchedBranches); see
// docs/instance-health.md#watched-branch-ci.
const branchCIKind = "branch_ci_failed"

// A red branch is a warning to the operators at once and pushed once it has
// stayed red this long, so a flaky check rerun green inside it stays quiet.
const branchCIEscalate = time.Hour

// BranchCIReader reads a branch head, that commit's CI and its Actions runs.
// The GitHub source reader of the project's review capability provides all.
type BranchCIReader interface {
	BranchHead(ctx context.Context, repository, branch string) (string, error)
	CIResults(ctx context.Context, repository, head string) (reviewprovider.CIResultInventory, error)
	ActionsRunsForHead(ctx context.Context, repository string, repositoryID int64, head string) (reviewprovider.ActionsHeadInventory, error)
}

// withoutWorkflowRunSuites drops the check runs of Actions runs that are not
// the branch's own CI. GitHub files every workflow_run run under the default
// branch head whatever triggered it, so a PR's publish callback failing would
// otherwise read as that branch being red. GitHub-managed "dynamic" runs
// (Automatic Dependency Submission) fail on registry rate limits such as Maven
// Central's 429 (FireMUD develop, 12 Dec 2026). Neither kind breaks a PR based
// on the branch.
func withoutWorkflowRunSuites(inv reviewprovider.CIResultInventory, runs reviewprovider.ActionsHeadInventory) reviewprovider.CIResultInventory {
	callback := map[int64]bool{}
	for _, r := range runs.Runs {
		if r.Event == "workflow_run" || r.Event == "dynamic" {
			callback[r.CheckSuiteID] = true
		}
	}
	if len(callback) == 0 {
		return inv
	}
	checks := make([]reviewprovider.CICheckRun, 0, len(inv.Checks))
	for _, c := range inv.Checks {
		if !callback[c.SuiteID] {
			checks = append(checks, c)
		}
	}
	inv.Checks = checks
	return inv
}

// branchVerdict is one head's CI: red names the failed checks; pending means
// not every check finished; neither with no checks means unknown.
type branchVerdict struct {
	failed  []string
	pending bool
	checks  int
}

// verdictOf judges the newest run of each check and the newest state of each
// commit status on one head. Cancelled, skipped and neutral are not failures:
// a superseded push cancels its runs.
func verdictOf(inv reviewprovider.CIResultInventory) branchVerdict {
	type run struct {
		at   time.Time
		id   int64
		fail bool
		done bool
	}
	newest := map[string]run{}
	keep := func(key string, r run) {
		if old, ok := newest[key]; !ok || r.at.After(old.at) || r.at.Equal(old.at) && r.id > old.id {
			newest[key] = r
		}
	}
	for _, c := range inv.Checks {
		at := c.StartedAt
		if c.CompletedAt.After(at) {
			at = c.CompletedAt
		}
		switch c.Conclusion {
		case "failure", "timed_out", "startup_failure":
			keep("check:"+c.Name, run{at, c.ID, true, c.Status == "completed"})
		default:
			keep("check:"+c.Name, run{at, c.ID, false, c.Status == "completed"})
		}
	}
	for _, s := range inv.Statuses {
		keep("status:"+s.Context, run{s.UpdatedAt, s.ID, s.State == "failure" || s.State == "error", s.State != "pending"})
	}
	var v branchVerdict
	for key, r := range newest {
		v.checks++
		if !r.done {
			v.pending = true
			continue
		}
		if r.fail {
			v.failed = append(v.failed, key[strings.IndexByte(key, ':')+1:])
		}
	}
	sort.Strings(v.failed)
	return v
}

func branchSubject(project, branch string) string { return project + " " + branch }

// branchCI reads every watched branch head and returns the branch_ci_failed
// finding. A branch that cannot be read or is still running keeps its issue
// as it is; only a finished green head or a branch no longer watched clears it.
func (m *Monitor) branchCI(ctx context.Context, now time.Time) finding {
	f := finding{kind: branchCIKind, keep: map[string]bool{}}
	var watches []core.ProjectBranchWatch
	if err := m.store.BackgroundRead(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		watches, err = core.AllWatchedBranches(ctx, tx)
		return err
	}); err != nil {
		m.config.Report(err)
		return f
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for _, w := range watches {
		reader := m.config.BranchCI(ctx, w.ProjectID)
		for _, branch := range w.Branches {
			subject := branchSubject(w.ProjectID, branch)
			if reader == nil || ctx.Err() != nil {
				f.keep[subject] = true
				continue
			}
			head, err := reader.BranchHead(ctx, w.Repository, branch)
			if err != nil {
				f.keep[subject] = true
				continue
			}
			inv, err := reader.CIResults(ctx, w.Repository, head)
			if err != nil {
				f.keep[subject] = true
				continue
			}
			v := verdictOf(inv)
			if len(v.failed) > 0 || v.pending {
				// Only an unfinished or red head pays for the Actions read.
				runs, err := reader.ActionsRunsForHead(ctx, w.Repository, w.RepositoryID, head)
				if err != nil {
					f.keep[subject] = true
					continue
				}
				v = verdictOf(withoutWorkflowRunSuites(inv, runs))
			}
			key := w.ProjectID + "\x00" + branch
			switch {
			case len(v.failed) > 0:
				f.problems = append(f.problems, observation{kind: branchCIKind, subject: subject, severity: "warning", escalate: branchCIEscalate, detail: m.branchDetail(w, branch, head, key, v.failed)})
			case v.pending || v.checks == 0:
				f.keep[subject] = true
			default:
				m.mu.Lock()
				if m.lastGreen == nil {
					m.lastGreen = map[string]string{}
				}
				m.lastGreen[key] = head
				m.mu.Unlock()
			}
		}
	}
	f.ok = true
	return f
}

// branchDetail names the red head, its failed checks and, when this process
// saw the branch green earlier, the commit range that broke it.
func (m *Monitor) branchDetail(w core.ProjectBranchWatch, branch, head, key string, failed []string) string {
	names := failed
	if len(names) > 3 {
		names = append(append([]string{}, names[:3]...), fmt.Sprintf("%d more", len(failed)-3))
	}
	detail := fmt.Sprintf("%s branch %s is red at %s: %s failed.", w.ProjectName, branch, head[:12], strings.Join(names, ", "))
	m.mu.Lock()
	green := m.lastGreen[key]
	m.mu.Unlock()
	if green != "" && green != head {
		detail += fmt.Sprintf(" Last green %s; the break is in https://github.com/%s/compare/%s...%s .", green[:12], w.Repository, green[:12], head[:12])
	}
	return detail + " Every PR based on this branch inherits the break; fix the branch first."
}
