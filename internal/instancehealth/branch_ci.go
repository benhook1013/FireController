package instancehealth

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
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

// ownChecks keeps only the check runs of the branch's own CI: Actions runs
// triggered by a push to it. Everything else GitHub files under the head is
// left out by construction, whatever its kind: workflow_run callbacks of PRs
// (filed under the default branch head), GitHub-managed dynamic runs such as
// Automatic Dependency Submission failing on a registry 429 (FireMUD develop,
// 12 Dec 2026), other apps' check runs and any kind GitHub adds later.
// Commit statuses stay: a project posts them on purpose.
func ownChecks(inv reviewprovider.CIResultInventory, runs reviewprovider.ActionsHeadInventory) reviewprovider.CIResultInventory {
	push := map[int64]bool{}
	for _, r := range runs.Runs {
		if r.Event == "push" {
			push[r.CheckSuiteID] = true
		}
	}
	checks := make([]reviewprovider.CICheckRun, 0, len(inv.Checks))
	for _, c := range inv.Checks {
		if push[c.SuiteID] {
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

// branchStatePrefix keys each watched branch's persisted state in metadata,
// so a restart (every deploy) keeps the last green head and the failure set
// the operators were last told about.
const branchStatePrefix = "instance_health:branch_ci:"

// branchState is one watched branch's last head seen green and the failed
// checks of its current red streak (empty while not red).
type branchState struct {
	Green  string   `json:"green,omitempty"`
	Failed []string `json:"failed,omitempty"`
}

// branchCI reads every watched branch head and returns the branch_ci_failed
// finding. A branch that cannot be read or is still running keeps its issue
// as it is; only a finished green head or a branch no longer watched clears it.
func (m *Monitor) branchCI(ctx context.Context, now time.Time) finding {
	f := finding{kind: branchCIKind, keep: map[string]bool{}}
	var watches []core.ProjectBranchWatch
	states, stored := map[string]branchState{}, map[string]string{}
	if err := m.store.BackgroundRead(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		if watches, err = core.AllWatchedBranches(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT key,value FROM metadata WHERE key LIKE 'instance\_health:branch\_ci:%' ESCAPE '\'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key, value string
			if err = rows.Scan(&key, &value); err != nil {
				return err
			}
			subject := strings.TrimPrefix(key, branchStatePrefix)
			stored[subject] = value
			var state branchState
			if json.Unmarshal([]byte(value), &state) == nil {
				states[subject] = state
			}
		}
		return rows.Err()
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
				v = verdictOf(ownChecks(inv, runs))
			}
			state := states[subject]
			switch {
			case len(v.failed) > 0:
				// A new failure set while already red is a new break: tell
				// the operators again (7e26126 then a474836, 12 Dec 2026).
				changed := len(state.Failed) > 0 && !slices.Equal(state.Failed, v.failed)
				state.Failed = v.failed
				f.problems = append(f.problems, observation{kind: branchCIKind, subject: subject, severity: "warning", escalate: branchCIEscalate, renotify: changed, detail: branchDetail(w, branch, head, state.Green, v.failed)})
			case v.pending || v.checks == 0:
				f.keep[subject] = true
			default:
				state = branchState{Green: head}
			}
			states[subject] = state
		}
	}
	m.saveBranchStates(ctx, watches, states, stored)
	f.ok = true
	return f
}

// saveBranchStates writes the states that changed and drops those of
// branches no longer watched. A failed write only costs the next notice's
// accuracy, so it is reported, not fatal.
func (m *Monitor) saveBranchStates(ctx context.Context, watches []core.ProjectBranchWatch, states map[string]branchState, stored map[string]string) {
	watched := map[string]bool{}
	for _, w := range watches {
		for _, branch := range w.Branches {
			watched[branchSubject(w.ProjectID, branch)] = true
		}
	}
	upsert, drop := map[string]string{}, []string{}
	for subject, state := range states {
		if !watched[subject] {
			continue
		}
		raw, err := json.Marshal(state)
		if err != nil {
			m.config.Report(err)
			return
		}
		if stored[subject] != string(raw) {
			upsert[subject] = string(raw)
		}
	}
	for subject := range stored {
		if !watched[subject] {
			drop = append(drop, subject)
		}
	}
	if len(upsert) == 0 && len(drop) == 0 {
		return
	}
	if err := m.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		for subject, value := range upsert {
			if _, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, branchStatePrefix+subject, value); err != nil {
				return err
			}
		}
		for _, subject := range drop {
			if _, err := tx.ExecContext(ctx, `DELETE FROM metadata WHERE key=?`, branchStatePrefix+subject); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		m.config.Report(err)
	}
}

// branchDetail is the one message for every project's red branch: the red
// head, its failed checks, and the last green head with the compare link of
// the break, or plainly that no green head has been seen yet.
func branchDetail(w core.ProjectBranchWatch, branch, head, green string, failed []string) string {
	names := failed
	if len(names) > 3 {
		names = append(append([]string{}, names[:3]...), fmt.Sprintf("%d more", len(failed)-3))
	}
	detail := fmt.Sprintf("%s branch %s is red at %s: %s failed.", w.ProjectName, branch, head[:12], strings.Join(names, ", "))
	switch {
	case green != "" && green != head:
		detail += fmt.Sprintf(" Last green %s; the break is in https://github.com/%s/compare/%s...%s .", green[:12], w.Repository, green[:12], head[:12])
	case green == "":
		detail += " FireController has not seen this branch green yet, so it cannot name the commit range of the break."
	}
	return detail + " Every PR based on this branch inherits the break; fix the branch first."
}
