package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviews"
	"github.com/benhook1013/FireController/internal/reviewsize"
)

// FrontSnapshot is an as-of local explanation, never review/CI/merge authority.
type FrontSnapshot struct {
	ProjectID             string         `json:"project_id"`
	Configured            bool           `json:"configured"`
	RepositoryID          int64          `json:"repository_id"`
	ConfigurationRevision int64          `json:"configuration_revision"`
	PolicyRevision        int64          `json:"policy_revision"`
	SnapshotID            string         `json:"snapshot_id,omitempty"`
	Queue                 []int64        `json:"queue"`
	Channels              []FrontChannel `json:"channels"`
}

// FrontSourceProgress describes retained verified coverage, not the failing
// request: a bounded metadata window can have several reads in flight.
type FrontSourceProgress struct {
	VerifiedPullCount        int   `json:"verified_pull_count"`
	QueuePullCount           int   `json:"queue_pull_count"`
	NextUnverifiedPullNumber int64 `json:"next_unverified_pull_number,omitempty"`
}

// FrontQueuePriority is locally ordered remaining work, not verified eligibility.
type FrontQueuePriority struct {
	PullNumber int64  `json:"pull_number"`
	HeadSHA    string `json:"head_sha"`
	BaseSHA    string `json:"base_sha"`
	BaseRef    string `json:"base_ref"`
}

type FrontChannel struct {
	QueuedPriority   *FrontQueuePriority    `json:"queued_priority,omitempty"`
	SourceProgress   *FrontSourceProgress   `json:"source_progress,omitempty"`
	ReviewSize       *reviewsize.Assessment `json:"review_size,omitempty"`
	Channel          string                 `json:"channel"`
	State            string                 `json:"state"`
	Reason           string                 `json:"reason,omitempty"`
	PullNumber       int64                  `json:"pull_number,omitempty"`
	HeadSHA          string                 `json:"head_sha,omitempty"`
	BaseSHA          string                 `json:"base_sha,omitempty"`
	BaseRef          string                 `json:"base_ref,omitempty"`
	SourceObservedAt string                 `json:"source_observed_at,omitempty"`
	CheckedAt        string                 `json:"checked_at,omitempty"`
	// Selection is set only for a ready front: automatic (planning will pick
	// it), retained (an earlier automatic selection already consumed this
	// exact PR state), or manual (automatic scheduling is off for the lane).
	Selection string `json:"selection,omitempty"`
	// AccountWait reports a CLI account state that stops every CLI start:
	// "quota" (retry at AccountRetryAt) or "busy" (all slots in use).
	AccountWait    string `json:"account_wait,omitempty"`
	AccountRetryAt string `json:"account_retry_at,omitempty"`
	// BusyPullNumber names this project's PR whose CLI review is using the
	// busy account; zero means another project's review is using it.
	BusyPullNumber int64 `json:"busy_pull_number,omitempty"`
}

// ReadFronts reuses the admission evaluator against current local policy and
// obligations in one authorized transaction. It never refreshes provider facts.
func (e *Engine) ReadFronts(ctx context.Context, scope core.Scope) (FrontSnapshot, error) {
	if ctx == nil || e == nil || e.store == nil || !identifier.MatchString(scope.ProjectID) {
		return FrontSnapshot{}, invalid()
	}
	out := FrontSnapshot{ProjectID: scope.ProjectID, Queue: []int64{}, Channels: []FrontChannel{}}
	err := e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, scope.ProjectID).Scan(&out.RepositoryID); err != nil {
			return err
		}
		var hasWorkspace bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_workspace')`).Scan(&hasWorkspace); err != nil {
			return err
		}
		if hasWorkspace {
			err := tx.QueryRowContext(ctx, `SELECT snapshot_id FROM review_workspace WHERE project_id=?`, scope.ProjectID).Scan(&out.SnapshotID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		c, revision, err := readConfiguration(ctx, tx, scope.ProjectID)
		if err != nil {
			var failure *core.Error
			if errors.As(err, &failure) && failure.Code == "reviews_unconfigured" {
				return nil
			}
			return err
		}
		policy, err := readPolicy(ctx, tx, scope.ProjectID)
		if err != nil {
			return err
		}
		out.Configured = true
		out.ConfigurationRevision = revision
		out.PolicyRevision = policy.Revision
		order, err := orderedConfiguredQueue(ctx, tx, scope.ProjectID, c)
		if err != nil {
			return err
		}
		configuredQueue := c.Queue
		c.Queue = order
		out.Queue = append(out.Queue, order...)
		var recoveryHeld bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE (key='restore:provider_state' AND value='held') OR (key='restore:state' AND value='inactive'))`).Scan(&recoveryHeld); err != nil {
			return err
		}
		var localPulls map[int64]localFrontPull
		for _, channel := range c.Channels {
			value := FrontChannel{Channel: channel, State: "unknown", Reason: "source_frame_unavailable"}
			frame, found, err := readFrontFrame(ctx, tx, scope.ProjectID, channel)
			if err != nil {
				var failure *core.Error
				if errors.As(err, &failure) && failure.Code == "storage_unavailable" {
					value.Reason = "source_frame_invalid"
					out.Channels = append(out.Channels, value)
					continue
				}
				return err
			}
			if found {
				value.CheckedAt = frame.checkedAt
				value.SourceObservedAt = frame.observedAt
			}
			switch {
			case recoveryHeld:
				value.State = "held"
				value.Reason = "restore_recovery_held"
			case c.Paused:
				value.State = "held"
				value.Reason = "reviews_paused"
			case e.validateConfiguration(c) != nil:
				value.Reason = "capability_unavailable"
			case policy.Revision < 1:
				value.Reason = "policy_unconfigured"
			case !found:
			case frame.repository != out.RepositoryID:
				value.Reason = "repository_changed"
			case frame.configuration != revision:
				value.Reason = "configuration_changed"
			case !frontMatchesQueueOrder(frame, configuredQueue, c.Queue):
				value.Reason = "configuration_changed"
			case frame.sourceReason != "":
				value.Reason = frame.sourceReason
				verified := 0
				for _, p := range frame.prefix {
					if p.SourceReason == "pull_scheduling_paused" {
						break
					}
					verified++
				}
				value.SourceProgress = &FrontSourceProgress{VerifiedPullCount: verified, QueuePullCount: len(c.Queue)}
				if verified < len(c.Queue) {
					value.SourceProgress.NextUnverifiedPullNumber = c.Queue[verified]
				}
			default:
				matches, visible, err := frontVisibleMatches(ctx, tx, scope.ProjectID, out.SnapshotID, frame.prefix)
				if err != nil {
					return err
				}
				if !matches {
					value.Reason = "visible_source_changed"
					break
				}
				result, err := e.evaluateFront(ctx, tx, Run{ProjectID: scope.ProjectID, Channel: channel}, out.RepositoryID, frame.plans(), frame.complete)
				if err != nil {
					return err
				}
				if result.state == "ready" && !visible[result.plan.Pull.Number] {
					result = evaluatedFront{state: "unknown", reason: "workspace_unavailable"}
				}
				value.State = result.state
				value.Reason = result.reason
				if result.plan != nil {
					p := result.plan.Pull
					value.PullNumber = p.Number
					value.HeadSHA = p.HeadSHA
					value.BaseSHA = p.BaseSHA
					value.BaseRef = p.BaseRef
					value.SourceObservedAt = result.plan.ObservedAt
				}
			}
			if localFrontFallback(value) && out.SnapshotID != "" {
				if localPulls == nil {
					localPulls, err = readLocalFrontPulls(ctx, tx, scope.ProjectID, out.SnapshotID, c.Queue)
					if err != nil {
						return err
					}
				}
				if local, found, err := localChannelFront(ctx, tx, scope.ProjectID, c.Queue, channel, localPulls); err != nil {
					return err
				} else if found {
					value = local
				}
			}
			// Keep priority separate from failed/stale provider checks and admission
			// holds. Local controls can establish order without authorizing a run.
			if out.SnapshotID != "" {
				if localPulls == nil {
					localPulls, err = readLocalFrontPulls(ctx, tx, scope.ProjectID, out.SnapshotID, c.Queue)
					if err != nil {
						return err
					}
				}
				local, found, err := localChannelFront(ctx, tx, scope.ProjectID, c.Queue, channel, localPulls)
				if err != nil {
					return err
				}
				if found {
					value.QueuedPriority = &FrontQueuePriority{PullNumber: local.PullNumber, HeadSHA: local.HeadSHA, BaseSHA: local.BaseSHA, BaseRef: local.BaseRef}
				}
			}
			// A CLI quota wait, or every account slot in use, stops every CLI
			// start before source checks (scheduling_automatic.go). It applies to
			// every CLI lane, so report it for the channel, and a ready or
			// first-in-line front would otherwise read as up next.
			if capability, ok := e.capabilities[c.CapabilityID]; ok && channel == "cli" {
				now := e.sampleExecutionTime()
				due, err := cliAccountRetryDeadline(ctx, tx, capability, now)
				if err != nil {
					return err
				}
				if now.Before(due) {
					value.AccountWait, value.AccountRetryAt = "quota", due.UTC().Format(time.RFC3339Nano)
				} else if free, err := e.cliAccountFree(ctx, tx, capability.Provider, capability.Account); err != nil {
					return err
				} else if free <= 0 {
					value.AccountWait = "busy"
					if err := tx.QueryRowContext(ctx, `SELECT pull_number FROM review_operations WHERE project_id=? AND channel='cli' AND state IN ('preparing','posting','active') ORDER BY updated_at,id LIMIT 1`, scope.ProjectID).Scan(&value.BusyPullNumber); err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
				}
				front := value.PullNumber > 0 && (value.State == "ready" || value.State == "held" && value.Reason == "local_queue_position")
				if front && value.AccountWait == "quota" {
					value.State, value.Reason, value.Selection = "held", "cli_quota_wait", ""
				} else if front && value.AccountWait == "busy" && value.BusyPullNumber != value.PullNumber {
					value.State, value.Reason, value.Selection = "held", "cli_lane_busy", ""
				}
			}
			if value.Reason == "review_evidence_pending" && value.PullNumber > 0 {
				fixesPending, err := pendingReviewFixes(ctx, tx, scope.ProjectID, value.PullNumber, channel)
				if err != nil {
					return err
				}
				if fixesPending {
					value.Reason = "review_fixes_pending"
				}
			}
			if value.State == "ready" && value.PullNumber > 0 {
				if value.Selection, err = frontSelection(ctx, tx, scope.ProjectID, channel, value.PullNumber); err != nil {
					return err
				}
			}
			if value.PullNumber > 0 {
				value.ReviewSize = reviews.CurrentReviewSize(ctx, tx, scope.ProjectID, value.PullNumber)
			}
			out.Channels = append(out.Channels, value)
		}
		return nil
	})
	if err != nil {
		return FrontSnapshot{}, err
	}
	return out, nil
}

func frontMatchesQueueOrder(frame frontFrame, configured, current []int64) bool {
	if len(frame.prefix) > 0 && frame.prefix[0].SelectionOrder != nil {
		return slices.Equal(frame.prefix[0].SelectionOrder, current)
	}
	return slices.Equal(configured, current)
}

// Visibility is a local acquisition fact, not a demand to import old history.
func frontVisibleMatches(ctx context.Context, tx *sql.Tx, project, snapshot string, prefix []frontPull) (bool, map[int64]bool, error) {
	visible := make(map[int64]bool, len(prefix))
	var hasProjection bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='review_current_pulls')`).Scan(&hasProjection); err != nil {
		return false, nil, err
	}
	pulls := make([]int64, 0, len(prefix))
	for _, p := range prefix {
		if p.SourceReason == "pull_scheduling_paused" {
			continue
		}
		if !hasProjection && p.VisibleAtAcquisition {
			return false, nil, nil
		}
		pulls = append(pulls, p.Number)
	}
	if !hasProjection || len(pulls) == 0 {
		return true, visible, nil
	}
	var retired bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_current_retired WHERE project_id=? AND number IN (SELECT value FROM json_each(?)))`, project, encoded(pulls)).Scan(&retired); err != nil {
		return false, nil, err
	}
	if retired {
		return false, nil, nil
	}
	relation, err := reviews.QueuePullReadRelation(ctx, tx)
	if err != nil {
		return false, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT number,state,head_sha,base_sha,base_ref FROM `+relation+` WHERE project_id=? AND snapshot_id=? AND number IN (SELECT value FROM json_each(?))`, project, snapshot, encoded(pulls))
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	facts := make(map[int64]localFrontPull, len(pulls))
	for rows.Next() {
		var number int64
		var item localFrontPull
		if err := rows.Scan(&number, &item.state, &item.head, &item.base, &item.ref); err != nil {
			return false, nil, err
		}
		facts[number] = item
	}
	if err := rows.Err(); err != nil {
		return false, nil, err
	}
	for _, p := range prefix {
		if p.SourceReason == "pull_scheduling_paused" {
			continue
		}
		item, found := facts[p.Number]
		if !found {
			if p.VisibleAtAcquisition {
				return false, nil, nil
			}
			continue
		}
		visible[p.Number] = true
		expected := p.State
		if p.Merged {
			expected = "merged"
		}
		if item.state != expected || item.head != p.HeadSHA || item.base != p.BaseSHA || item.ref != p.BaseRef {
			return false, nil, nil
		}
	}
	return true, visible, nil
}
