package reviewexec

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Auto-restack: when a stacked PR's parent moved or merged and its review is
// blocked on that, the controller merges the new base into the PR's branch
// and pushes with a lease. It never rebases (that drops merge-carried
// changes), never merges the PR and never pushes over commits it did not read. Conflicts go to the PR's owner through the PR's existing
// "review blocked" notice. See docs/review-source.md#auto-restack.

// RestackTarget is one PR whose review is held because its parent moved
// (parent_moved) or merged (parent_unavailable).
type RestackTarget struct {
	ProjectID    string
	RepositoryID int64
	PullNumber   int64
	Head         string
	Reason       string
}

// RestackOutcome reports what one attempt did. Outcome is pushed, conflict,
// busy (the owner pushed moments ago) or skipped (nothing to do).
type RestackOutcome struct {
	Outcome    string
	Parent     int64
	NewBase    string
	NewHead    string
	Retargeted string
	Conflicts  []string
}

// Restacker attempts one restack with a capability's GitHub credential and
// review workspace.
type Restacker func(context.Context, RestackTarget) (RestackOutcome, error)

// RestackPermission checks, once per process and repository, whether a
// capability's credential may push there. The implementation reports a
// refusal as a controller fault itself.
type RestackPermission func(ctx context.Context, repositoryID int64) (bool, error)

// SetRestackPermission installs the push-permission check for one capability.
func (e *Engine) SetRestackPermission(capabilityID string, check RestackPermission) {
	restacks.mu.Lock()
	defer restacks.mu.Unlock()
	if e.restackPermissions == nil {
		e.restackPermissions = map[string]RestackPermission{}
	}
	e.restackPermissions[capabilityID] = check
}

// restackPushAllowed is the cached permission per capability and repository.
func (e *Engine) restackPushAllowed(ctx context.Context, capability string, repository int64, diagnostics io.Writer) bool {
	key := fmt.Sprintf("%s/%d", capability, repository)
	restacks.mu.Lock()
	if allowed, ok := restacks.push[key]; ok {
		restacks.mu.Unlock()
		return allowed
	}
	check := e.restackPermissions[capability]
	restacks.mu.Unlock()
	if check == nil {
		return true
	}
	allowed, err := check(ctx, repository)
	if err != nil {
		unreadDiagnostic(diagnostics, "Auto-restack could not read push permission for repository %d: %v", repository, err)
		return false
	}
	unreadDiagnostic(diagnostics, "Auto-restack push permission for repository %d (%s): push=%t.", repository, capability, allowed)
	restacks.mu.Lock()
	restacks.push[key] = allowed
	restacks.mu.Unlock()
	return allowed
}

// RestackPushStatus lists the checked push permissions, "capability/repository" to allowed.
func RestackPushStatus() map[string]bool {
	restacks.mu.Lock()
	defer restacks.mu.Unlock()
	out := make(map[string]bool, len(restacks.push))
	for k, v := range restacks.push {
		out[k] = v
	}
	return out
}

// SetRestacker installs the restacker for one capability.
func (e *Engine) SetRestacker(capabilityID string, r Restacker) {
	restacks.mu.Lock()
	defer restacks.mu.Unlock()
	if e.restackers == nil {
		e.restackers = map[string]Restacker{}
	}
	e.restackers[capabilityID] = r
}

type restackRecord struct {
	outcome RestackOutcome
	at      time.Time
	// failingSince is when consecutive failed attempts began.
	failingSince time.Time
}

// restacks remembers the latest attempt per PR head, for retry spacing and
// for the owner's notice. It is process memory: a restart simply retries.
var restacks = struct {
	mu   sync.Mutex
	last map[string]restackRecord
	push map[string]bool
}{last: map[string]restackRecord{}, push: map[string]bool{}}

func restackKey(project string, pull int64, head string) string {
	return fmt.Sprintf("%s#%d@%s", project, pull, head)
}

const (
	restackInterval   = 3 * time.Minute
	restackRetryAfter = 15 * time.Minute
	// restackConflictRetry spaces retries of a conflicting head: only a parent
	// that moved again can change the result.
	restackConflictRetry = time.Hour
	restackFailingFor    = time.Hour
	// restackQuiet leaves a head its owner pushed this recently alone.
	restackQuiet = 15 * time.Minute
)

// restackRunning is set once this process runs restacks with at least one
// restacker, so the owner notice waits for a restack attempt.
var restackRunning atomic.Bool

// lastRestack is the latest attempt's outcome for a PR head. A failure counts
// only after it has kept failing for restackFailingFor, so one GitHub blip
// does not reach the owner.
func lastRestack(project string, pull int64, head string, now time.Time) string {
	restacks.mu.Lock()
	defer restacks.mu.Unlock()
	record := restacks.last[restackKey(project, pull, head)]
	if record.outcome.Outcome == "failed" && now.Sub(record.failingSince) < restackFailingFor {
		return ""
	}
	return record.outcome.Outcome
}

// RestackConflict returns the owner-facing text for a PR head whose last
// restack conflicted, or "" when there is none.
func RestackConflict(project string, pull int64, head string) string {
	restacks.mu.Lock()
	record, ok := restacks.last[restackKey(project, pull, head)]
	restacks.mu.Unlock()
	if !ok {
		return ""
	}
	if record.outcome.Outcome == "failed" && time.Since(record.failingSince) >= restackFailingFor {
		return "Review blocked: FireController could not restack this PR onto its parent (see the controller log). Rebase it onto its parent's current head and push."
	}
	if record.outcome.Outcome != "conflict" {
		return ""
	}
	base := record.outcome.NewBase
	if len(base) > 12 {
		base = base[:12]
	}
	return fmt.Sprintf("Review blocked by conflict: FireController tried to restack this PR onto %s and it conflicts in %s. Merge the parent in yourself, resolve the conflict and push; nothing was pushed for you.", base, strings.Join(record.outcome.Conflicts, ", "))
}

// restacksPaused stops every automatic restack push.
const restacksPaused = true

// RunRestacks attempts restacks for blocked stacked PRs until ctx ends.
func (e *Engine) RunRestacks(ctx context.Context, diagnostics io.Writer) {
	// Paused 12 Dec 2026: a rebase restack dropped three published commits
	// from #163. Restacks merge now; they resume once a live off switch
	// exists, so a safety stop never waits behind a deploy.
	if restacksPaused {
		unreadDiagnostic(diagnostics, "Auto-restack is paused; no restack will push.")
		return
	}
	restacks.mu.Lock()
	restackRunning.Store(len(e.restackers) > 0)
	restacks.mu.Unlock()
	ticker := time.NewTicker(restackInterval)
	defer ticker.Stop()
	checked := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !checked {
				// First tick, not startup: keeps provider reads out of the
				// start-up path.
				checked = true
				e.restackPreflight(ctx, diagnostics)
			}
			e.restackPass(ctx, diagnostics)
		}
	}
}

func (e *Engine) restackPass(ctx context.Context, diagnostics io.Writer) {
	restacks.mu.Lock()
	installed := len(e.restackers) > 0
	restacks.mu.Unlock()
	if !installed {
		return
	}
	type candidate struct {
		target     RestackTarget
		capability string
	}
	var due []candidate
	now := time.Now()
	err := readOnly(ctx, e.store.DB(), func(ctx context.Context, tx *sql.Tx) error {
		pulls, err := blockedPullsFor(ctx, tx, now.Add(-30*time.Minute), restackHolds, true)
		if err != nil {
			return err
		}
		for _, p := range pulls {
			if !slices.Contains(restackHolds, p.Reason) {
				continue
			}
			restacks.mu.Lock()
			record, tried := restacks.last[restackKey(p.ProjectID, p.PullNumber, p.Head)]
			restacks.mu.Unlock()
			if tried && (record.outcome.Outcome == "conflict" && now.Sub(record.at) < restackConflictRetry ||
				record.outcome.Outcome != "busy" && now.Sub(record.at) < restackRetryAfter) {
				continue
			}
			busy, err := restackBusy(ctx, tx, p.ProjectID, p.PullNumber)
			if err != nil {
				return err
			}
			if busy {
				continue
			}
			config, _, err := readConfiguration(ctx, tx, p.ProjectID)
			if err != nil {
				continue
			}
			var repository sql.NullInt64
			if err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, p.ProjectID).Scan(&repository); err != nil || !repository.Valid {
				continue
			}
			due = append(due, candidate{RestackTarget{ProjectID: p.ProjectID, RepositoryID: repository.Int64, PullNumber: p.PullNumber, Head: p.Head, Reason: p.Reason}, config.CapabilityID})
		}
		return nil
	})
	if err != nil {
		unreadDiagnostic(diagnostics, "Auto-restack could not list candidates: %v", err)
		return
	}
	for _, c := range due {
		restacks.mu.Lock()
		restacker := e.restackers[c.capability]
		restacks.mu.Unlock()
		if restacker == nil || ctx.Err() != nil || !e.restackPushAllowed(ctx, c.capability, c.target.RepositoryID, diagnostics) {
			continue
		}
		attemptCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		outcome, err := restacker(attemptCtx, c.target)
		cancel()
		if err != nil {
			unreadDiagnostic(diagnostics, "Auto-restack of PR #%d (%s) failed: %v", c.target.PullNumber, c.target.ProjectID, err)
			outcome = RestackOutcome{Outcome: "failed"}
		}
		restacks.mu.Lock()
		if len(restacks.last) > 4096 {
			clear(restacks.last)
		}
		key := restackKey(c.target.ProjectID, c.target.PullNumber, c.target.Head)
		previous, had := restacks.last[key]
		record := restackRecord{outcome: outcome, at: time.Now()}
		switch {
		case had && previous.outcome.Outcome == "conflict" && outcome.Outcome != "pushed" && outcome.Outcome != "conflict":
			// Keep the owner's conflict notice steady; only a new result replaces it.
			record = previous
			record.at = time.Now()
		case outcome.Outcome == "failed" && had && previous.outcome.Outcome == "failed":
			record.failingSince = previous.failingSince
		case outcome.Outcome == "failed":
			record.failingSince = record.at
		}
		restacks.last[key] = record
		restacks.mu.Unlock()
		switch outcome.Outcome {
		case "pushed":
			unreadDiagnostic(diagnostics, "Auto-restack pushed PR #%d (%s) onto %s as %s%s.", c.target.PullNumber, c.target.ProjectID, outcome.NewBase, outcome.NewHead, retargetNote(outcome))
		case "conflict":
			unreadDiagnostic(diagnostics, "Auto-restack of PR #%d (%s) conflicts in %s; left to its owner.", c.target.PullNumber, c.target.ProjectID, strings.Join(outcome.Conflicts, ", "))
		}
	}
}

func retargetNote(o RestackOutcome) string {
	if o.Retargeted == "" {
		return ""
	}
	return ", base retargeted to " + o.Retargeted
}

// restackHolds are the selection holds a restack can clear.
var restackHolds = []string{"parent_moved", "parent_unavailable"}

// restackBusy is true while an agent is working on the PR: a review is
// running on it, or accepted findings still wait for their fixes.
func restackBusy(ctx context.Context, tx *sql.Tx, project string, pull int64) (bool, error) {
	var running bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE project_id=? AND pull_number=? AND state IN ('preparing','posting','active','uncertain'))`, project, pull).Scan(&running); err != nil || running {
		return running, err
	}
	for _, channel := range []string{"hosted", "cli"} {
		pending, err := pendingReviewFixes(ctx, tx, project, pull, channel)
		if err != nil || pending {
			return pending, err
		}
	}
	return false, nil
}

// restackPreflight checks push permission at start for every project
// repository a restacker could touch, so a credential that cannot push shows
// as a controller fault at once instead of on the first stacked PR.
func (e *Engine) restackPreflight(ctx context.Context, diagnostics io.Writer) {
	type target struct {
		capability string
		repository int64
	}
	var targets []target
	err := readOnly(ctx, e.store.DB(), func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,github_repository_id FROM projects WHERE github_repository_id IS NOT NULL ORDER BY id LIMIT 200`)
		if err != nil {
			return err
		}
		type project struct {
			id         string
			repository int64
		}
		var projects []project
		for rows.Next() {
			var p project
			if err = rows.Scan(&p.id, &p.repository); err != nil {
				rows.Close()
				return err
			}
			projects = append(projects, p)
		}
		if err = rows.Close(); err != nil {
			return err
		}
		for _, p := range projects {
			config, _, err := readConfiguration(ctx, tx, p.id)
			if err != nil || config.CapabilityID == "" {
				continue
			}
			t := target{config.CapabilityID, p.repository}
			if !slices.Contains(targets, t) {
				targets = append(targets, t)
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			unreadDiagnostic(diagnostics, "Auto-restack could not list repositories for the push check: %v", err)
		}
		return
	}
	for _, t := range targets {
		restacks.mu.Lock()
		installed := e.restackers[t.capability] != nil
		restacks.mu.Unlock()
		if installed && ctx.Err() == nil {
			checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			e.restackPushAllowed(checkCtx, t.capability, t.repository, diagnostics)
			cancel()
		}
	}
}
