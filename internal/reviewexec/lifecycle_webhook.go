package reviewexec

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/githubhook"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

type lifecycleHint struct {
	wanted, done uint64
	attemptAt    time.Time
	head         string
}

const maxPendingWebhookTargets = 6400

func hasPendingLifecycleHint(d lifecycleDue) bool {
	return d.hints[lifecycleMetadata].wanted > d.hints[lifecycleMetadata].done ||
		d.hints[lifecycleEnrichment].wanted > d.hints[lifecycleEnrichment].done
}

// HintGitHub queues acquisition, never provider facts. Only already enrolled,
// visible PRs in the asserted stable repository can receive these local hints.
// webhookHintSlots bounds concurrent webhook hint reads.
var webhookHintSlots = make(chan struct{}, 2)

func (e *Engine) HintGitHub(ctx context.Context, hint githubhook.Hint) error {
	if ctx == nil || e == nil || e.store == nil {
		return invalid()
	}
	if hint.RepositoryID <= 0 || !hint.Metadata && !hint.CI || len(hint.PullNumbers) > 100 || hint.HeadSHA != "" && !sha.MatchString(hint.HeadSHA) {
		return nil
	}
	// A CI run fans out into dozens of check deliveries at once; each hint
	// reads the whole queue. Unbounded, they took every SQLite reader and shed
	// review preparation. Waiting here holds no reader; a hint that cannot get
	// a slot before its request ends is dropped like any failed hint, and CI
	// polling still covers it.
	select {
	case webhookHintSlots <- struct{}{}:
		defer func() { <-webhookHintSlots }()
	case <-ctx.Done():
		return lifecycleHintUnavailable()
	}
	e.lifecycleMu.RLock()
	watchSchedule := e.lifecycleSchedule
	e.lifecycleMu.RUnlock()
	type match struct {
		key          lifecycleKey
		metadata, ci bool
		head         string
		capability   string
	}
	var matches []match
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT p.id,c.body_json FROM projects p JOIN review_execution_config c ON c.project_id=p.id AND c.revision=(SELECT MAX(current.revision) FROM review_execution_config current WHERE current.project_id=p.id) WHERE p.github_repository_id=? ORDER BY p.id LIMIT 65`, hint.RepositoryID)
		if err != nil {
			return err
		}
		type project struct {
			id string
			c  Configuration
		}
		var projects []project
		for rows.Next() {
			var p project
			var body string
			if err = rows.Scan(&p.id, &body); err != nil {
				rows.Close()
				return err
			}
			body, err = reviews.ResolveQueueConfiguration(ctx, tx, p.id, body)
			if err != nil {
				rows.Close()
				return err
			}
			if len(projects) == 64 || strictjson.Decode([]byte(body), &p.c) != nil || validateConfigurationShape(p.c) != nil {
				rows.Close()
				return lifecycleHintUnavailable()
			}
			projects = append(projects, p)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, p := range projects {
			if len(p.c.Queue) == 0 {
				continue
			}
			rows, err := tx.QueryContext(ctx, `SELECT p.number,v.head_sha,v.base_sha,v.base_ref FROM json_each(?2) q
 JOIN review_current_pulls p ON p.project_id=?1 AND p.number=q.value
 JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision
 JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
 WHERE NOT EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=p.project_id AND r.number=p.number) ORDER BY q.key`, p.id, encoded(p.c.Queue))
			if err != nil {
				return err
			}
			for rows.Next() {
				var number int64
				var head, baseSHA, base string
				if err = rows.Scan(&number, &head, &baseSHA, &base); err != nil {
					rows.Close()
					return err
				}
				sameHead := hint.HeadSHA != "" && hint.HeadSHA == head
				knownCI, pending, irrelevant := false, false, false
				if watchSchedule != nil && hint.HeadSHA != "" {
					watchSchedule.mu.Lock()
					due := watchSchedule.due[lifecycleKey{p.id, number}]
					sameComparison := due.ciHead == head && due.ciBaseSHA == baseSHA && due.ciBaseRef == base
					knownCI = sameComparison && due.ciCommit == hint.HeadSHA
					pending = sameComparison && due.ciGateState == "pending"
					// A verdict known for this comparison is judged on its
					// required checks only. An event naming another check, or
					// a run or suite that is only starting (its required
					// checks report themselves), cannot move it.
					if sameComparison && (knownCI || sameHead) && slices.Contains([]string{"pending", "failure", "success", "not_required"}, due.ciGateState) {
						irrelevant = hint.Progress ||
							hint.CheckName != "" && due.ciRequiredNames != "" && !strings.Contains(due.ciRequiredNames, "\x00"+hint.CheckName+"\x00")
					}
					watchSchedule.mu.Unlock()
				}
				basePush := hint.BranchRef != "" && hint.BranchRef == base
				metadata := hint.Metadata && (slices.Contains(hint.PullNumbers, number) || sameHead || basePush)
				// A CI-only event cannot use its explicit PR number to refresh
				// a different head. A base push concerns that PR's current merge.
				// A newly started check cannot move an already pending verdict.
				ci := hint.CI && (sameHead || knownCI || basePush) && !(hint.Started && pending) && !irrelevant
				if metadata || ci {
					matches = append(matches, match{lifecycleKey{p.id, number}, metadata, ci, head, p.c.CapabilityID})
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return lifecycleHintUnavailable()
	}
	// A metadata event may move what selection would read from the observer.
	for _, match := range matches {
		if match.metadata {
			e.syncedPulls.drop(hint.RepositoryID, match.key.number)
		}
	}
	e.lifecycleMu.RLock()
	defer e.lifecycleMu.RUnlock()
	s := e.lifecycleSchedule
	if s == nil || !e.lifecycleRunning.Load() {
		if len(matches) == 0 {
			return nil
		}
		return lifecycleHintUnavailable()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	extra := 0
	for _, match := range matches {
		if s.readers[match.capability] == nil {
			return lifecycleHintUnavailable()
		}
		if !hasPendingLifecycleHint(s.due[match.key]) {
			extra++
		}
	}
	// Periodic observations may track many PRs. Only outstanding webhook
	// demand consumes this allowance, and repeat hints share an existing slot.
	if extra > 0 && len(s.due)+extra > maxPendingWebhookTargets {
		for _, d := range s.due {
			if hasPendingLifecycleHint(d) {
				extra++
			}
			if extra > maxPendingWebhookTargets {
				return lifecycleHintUnavailable()
			}
		}
	}
	// Admission is complete. Mutate both kinds of demand under one lock,
	// including watches of PRs that are not enrolled in the lifecycle queue.
	s.hintCIWatchesLocked(hint)
	for _, match := range matches {
		due := s.due[match.key]
		if match.metadata {
			due.hints[lifecycleMetadata].wanted++
		}
		if match.ci {
			due.hints[lifecycleEnrichment].wanted++
			due.hints[lifecycleEnrichment].head = match.head
		}
		s.due[match.key] = due
	}
	return nil
}

func lifecycleHintUnavailable() error {
	return core.Fail("overloaded", "GitHub observation hints cannot currently be scheduled.", 503)
}
