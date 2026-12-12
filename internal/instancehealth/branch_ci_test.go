package instancehealth_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/backuphealth"
	"github.com/FireController-FireDevOps/FireController/internal/instancehealth"
	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

type fakeBranches struct {
	heads   map[string]string
	results map[string]reviewprovider.CIResultInventory
	runs    map[string]reviewprovider.ActionsHeadInventory
}

func (f *fakeBranches) ActionsRunsForHead(_ context.Context, _ string, _ int64, head string) (reviewprovider.ActionsHeadInventory, error) {
	return f.runs[head], nil
}

func (f *fakeBranches) BranchHead(_ context.Context, _, branch string) (string, error) {
	if head, ok := f.heads[branch]; ok {
		return head, nil
	}
	return "", errors.New("unreadable")
}

func (f *fakeBranches) CIResults(_ context.Context, _, head string) (reviewprovider.CIResultInventory, error) {
	return f.results[head], nil
}

func checkRun(id int64, name, status, conclusion string, at time.Time) reviewprovider.CICheckRun {
	return reviewprovider.CICheckRun{ID: id, SuiteID: 1, Name: name, Status: status, Conclusion: conclusion, StartedAt: at, CompletedAt: at}
}

// A watched branch whose head CI is red opens one branch_ci_failed issue for
// the operators, naming the broken range once it was seen green. Running,
// unreadable or cancelled-only heads leave the issue as it is; a green head
// or unwatching the branch clears it. The list is set at project creation
// and replaced under a revision guard.
func TestWatchedBranchCIAlertsOperators(t *testing.T) {
	f := setup(t)
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.home+"/health/settings", f.admin, "", map[string]any{"operations_home_project_id": f.home, "operators": []string{f.operator}}); w.Code != http.StatusOK {
		t.Fatal("settings", w.Code, w.Body.String())
	}
	game := f.create("/api/v1/projects", map[string]any{"name": "Game", "repository": "example/game", "watched_branches": []string{"main", "develop"}})
	if w := f.do(http.MethodGet, "/api/v1/projects/"+game+"/watched-branches", f.admin, "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"branches":["main","develop"],"revision":1`) {
		t.Fatal("created list", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.other+"/watched-branches", f.admin, "", map[string]any{"expected_revision": 1, "branches": []string{"main"}}); w.Code != http.StatusConflict {
		t.Fatal("stale revision accepted", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPut, "/api/v1/projects/"+f.other+"/watched-branches", f.admin, "", map[string]any{"expected_revision": 0, "branches": []string{"refs/heads/main"}}); w.Code != http.StatusBadRequest {
		t.Fatal("ref accepted", w.Code, w.Body.String())
	}

	green, red, redder := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	t0 := time.Now().UTC().Add(-time.Hour)
	reader := &fakeBranches{heads: map[string]string{"main": green, "develop": green}, results: map[string]reviewprovider.CIResultInventory{
		green: {Checks: []reviewprovider.CICheckRun{checkRun(1, "Validation", "completed", "success", t0), checkRun(2, "Docs", "completed", "skipped", t0)}},
		// A failed run rerun green is green; a cancelled one is not a failure.
		red: {Checks: []reviewprovider.CICheckRun{checkRun(3, "Validation", "completed", "failure", t0), checkRun(4, "Validation", "completed", "success", t0.Add(time.Minute)), checkRun(5, "Lint", "completed", "cancelled", t0)},
			Statuses: []reviewprovider.CICommitStatus{{ID: 6, Context: "Smoke Gate", State: "failure", UpdatedAt: t0}}},
		redder: {Checks: []reviewprovider.CICheckRun{checkRun(7, "Validation", "in_progress", "", t0), checkRun(8, "Compile", "completed", "failure", t0)}},
	}, runs: map[string]reviewprovider.ActionsHeadInventory{}}
	// Suite 1 is the branch's own push CI.
	for _, head := range []string{red, redder} {
		reader.runs[head] = reviewprovider.ActionsHeadInventory{Runs: []reviewprovider.ActionsHeadRun{{CheckSuiteID: 1, Event: "push"}}}
	}
	now := time.Now().UTC()
	newMonitor := func() *instancehealth.Monitor {
		return instancehealth.New(f.store, instancehealth.Config{DataDir: f.dir, Now: func() time.Time { return now }, LocalBackup: func(context.Context, *sql.Tx) (backuphealth.LocalRecord, error) {
			return backuphealth.LocalRecord{}, nil
		}, BranchCI: func(context.Context, string) instancehealth.BranchCIReader { return reader }})
	}
	m := newMonitor()
	branchIssues := func() map[string]instancehealth.Issue {
		out := map[string]instancehealth.Issue{}
		for name, issue := range issues(t, f.store) {
			if issue.Kind == "branch_ci_failed" {
				out[name] = issue
			}
		}
		return out
	}
	countNotices := func() (sent int) {
		_ = f.store.DB().QueryRow(`SELECT count(*) FROM inbox_messages WHERE body LIKE 'FireController health %branch_ci_failed%'`).Scan(&sent)
		return sent
	}
	detail := func(subject string) string {
		var out string
		_ = f.store.DB().QueryRow(`SELECT detail FROM instance_health_issues WHERE kind='branch_ci_failed' AND subject=? AND state='open'`, subject).Scan(&out)
		return out
	}
	_ = m.Check(t.Context())
	if got := branchIssues(); len(got) != 0 {
		t.Fatal("green branches alerted", got)
	}
	before := len(pending(t, f.store, f.operator))
	reader.heads["develop"] = red
	_ = m.Check(t.Context())
	subject := "branch_ci_failed:" + game + " develop"
	if got := branchIssues(); len(got) != 1 || got[subject+"/open"].Severity != "warning" {
		t.Fatal("want one open develop issue", got)
	}
	notices := pending(t, f.store, f.operator)
	if len(notices) != before+1 || !strings.Contains(notices[len(notices)-1], "Smoke Gate failed") || strings.Contains(notices[len(notices)-1], "Validation") || !strings.Contains(notices[len(notices)-1], "example/game/compare/"+green[:12]+"..."+red[:12]) {
		t.Fatal("notice", notices[before:])
	}
	// A restarted controller (every deploy) still knows the last green head,
	// and a new head failing the same checks keeps the one issue silently.
	m = newMonitor()
	opened := countNotices()
	sameCause := strings.Repeat("f", 40)
	reader.results[sameCause] = reader.results[red]
	reader.runs[sameCause] = reader.runs[red]
	reader.heads["develop"] = sameCause
	_ = m.Check(t.Context())
	if got := branchIssues(); len(got) != 1 || !strings.Contains(detail(game+" develop"), "compare/"+green[:12]+"..."+sameCause[:12]) || countNotices() != opened {
		t.Fatal("restart lost the last green, or the same failures notified again", got)
	}
	// A different set of failed checks is a new break and is notified again
	// (7e26126 then a474836 sat silent for an hour, 12 Dec 2026). Still red,
	// running or unreadable keeps the one issue; after an hour it is critical.
	reader.heads["develop"] = redder
	now = now.Add(2 * time.Hour)
	_ = m.Check(t.Context())
	notices = pending(t, f.store, f.operator)
	// The new notice replaces the issue's earlier one in the inbox.
	if got := branchIssues(); len(got) != 1 || got[subject+"/open"].Severity != "critical" || len(notices) != before+1 || !strings.Contains(notices[len(notices)-1], "issue changed") || !strings.Contains(notices[len(notices)-1], "Compile failed") {
		t.Fatal("changed failures not notified", got, notices[before:])
	}
	at := countNotices()
	_ = m.Check(t.Context())
	if countNotices() != at {
		t.Fatal("unchanged failures notified again")
	}
	delete(reader.heads, "develop")
	_ = m.Check(t.Context())
	reader.heads["develop"] = strings.Repeat("d", 40)
	_ = m.Check(t.Context())
	if got := branchIssues(); len(got) != 1 || got[subject+"/open"].State != "open" {
		t.Fatal("unknown head cleared the issue", got)
	}
	reader.heads["develop"] = green
	_ = m.Check(t.Context())
	if got := branchIssues(); len(got) != 1 || got[subject+"/resolved"].State != "resolved" {
		t.Fatal("green head left it open", got)
	}
	// Only the branch's own push CI counts. A PR's workflow_run callback is
	// filed under the default branch head; GitHub's dynamic Automatic
	// Dependency Submission fails on registry 429s; another app or a run kind
	// GitHub adds later is not the branch's CI either. Failed or still
	// running, none of them makes the head red.
	callback := strings.Repeat("e", 40)
	push, publish := checkRun(9, "Validation", "completed", "success", t0), checkRun(10, "Resolve Exact Runtime Publication Source", "completed", "failure", t0)
	running := checkRun(11, "Build Runtime Images", "in_progress", "", t0)
	// GitHub's Automatic Dependency Submission hit Maven Central's 429.
	submission := checkRun(12, "submit-gradle", "completed", "failure", t0)
	future := checkRun(13, "Something new", "completed", "failure", t0)
	app := checkRun(14, "Another app", "completed", "failure", t0)
	push.SuiteID, publish.SuiteID, running.SuiteID, submission.SuiteID, future.SuiteID, app.SuiteID = 20, 21, 22, 23, 24, 25
	reader.results[callback] = reviewprovider.CIResultInventory{Checks: []reviewprovider.CICheckRun{push, publish, running, submission, future, app}}
	reader.runs[callback] = reviewprovider.ActionsHeadInventory{Runs: []reviewprovider.ActionsHeadRun{{CheckSuiteID: 20, Event: "push"}, {CheckSuiteID: 21, Event: "workflow_run"}, {CheckSuiteID: 22, Event: "workflow_run"}, {CheckSuiteID: 23, Event: "dynamic"}, {CheckSuiteID: 24, Event: "some_future_event"}}}
	reader.heads["develop"] = callback
	_ = m.Check(t.Context())
	if got := branchIssues(); len(got) != 1 || got[subject+"/resolved"].State != "resolved" {
		t.Fatal("workflow_run callback reopened the issue", got)
	}
	// Unwatching a red branch clears its issue too.
	reader.heads["main"] = red
	_ = m.Check(t.Context())
	if got := branchIssues(); got["branch_ci_failed:"+game+" main/open"].State != "open" || !strings.Contains(detail(game+" main"), "Last green "+green[:12]) {
		t.Fatal("main not alerted", got)
	}
	if w := f.do(http.MethodPut, "/api/v1/projects/"+game+"/watched-branches", f.admin, "", map[string]any{"expected_revision": 1, "branches": []string{"develop"}}); w.Code != http.StatusOK {
		t.Fatal("replace", w.Code, w.Body.String())
	}
	_ = m.Check(t.Context())
	if got := branchIssues(); got["branch_ci_failed:"+game+" main/resolved"].State != "resolved" {
		t.Fatal("unwatched branch kept its issue", got)
	}
}
