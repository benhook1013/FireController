package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// RoundProgressChannel contains current native allowance facts and optional
// private activity diagnostics. Pending counts operations bound to this epoch,
// not coverage or permission to dispatch.
type RoundProgressChannel struct {
	SubmissionEvidence          *SubmissionEvidence   `json:"submission_evidence,omitempty"`
	ActivityEvidence            *ActivityEvidence     `json:"activity_evidence,omitempty"`
	CancelledWait               *CancelledWait        `json:"cancelled_wait,omitempty"`
	Wait                        *OperationWait        `json:"wait,omitempty"`
	Queue                       *QueuedReviewPosition `json:"queue,omitempty"`
	SourceRetry                 *SourceRetry          `json:"source_retry,omitempty"`
	ReplyWait                   *HostedReplyWait      `json:"reply_wait,omitempty"`
	Channel                     string                `json:"channel"`
	Configured                  bool                  `json:"configured"`
	Revision                    int64                 `json:"revision"`
	Epoch                       int64                 `json:"epoch"`
	Closed                      bool                  `json:"closed"`
	Minimum                     int64                 `json:"minimum"`
	Maximum                     int64                 `json:"maximum"`
	MaximumUnbounded            bool                  `json:"maximum_unbounded,omitempty"`
	Taper                       int64                 `json:"taper"`
	Used                        int64                 `json:"used"`
	Dry                         int64                 `json:"dry"`
	Tapered                     bool                  `json:"tapered"`
	Pending                     int64                 `json:"pending"`
	PendingExecution            *int64                `json:"pending_execution,omitempty"`
	RetainedAdjudicationPending bool                  `json:"retained_adjudication_pending,omitempty"`
	FixesPending                bool                  `json:"fixes_pending,omitempty"`
	PendingAdjudication         *int64                `json:"pending_adjudication,omitempty"`
	// UnreadReviews marks a Hosted lane held by a finished review that could
	// not be imported and awaits an agent decision (recover or release).
	UnreadReviews bool `json:"unread_reviews,omitempty"`
	// QueuedSince is when the oldest request no attempt has taken was accepted.
	QueuedSince string `json:"queued_since,omitempty"`
	// DeploymentDraining marks a queued request that waits only because this
	// controller is draining new dispatch for a deployment.
	DeploymentDraining bool `json:"deployment_draining,omitempty"`
}

// CancelledWait identifies the unused baseline of an explicitly cancelled queued request.
type CancelledWait struct {
	BaselineAttemptID string `json:"baseline_attempt_id"`
	HeadSHA           string `json:"head_sha"`
	CancelledAt       string `json:"cancelled_at"`
}

type RoundProgressItem struct {
	PullNumber            int64                  `json:"pull_number"`
	Channels              []RoundProgressChannel `json:"channels"`
	IncomingRoutesPending *int64                 `json:"incoming_routes_pending,omitempty"`
}

type RoundProgress struct {
	HostedLaneHold *HostedLaneHold     `json:"hosted_lane_hold,omitempty"`
	ProjectID      string              `json:"project_id"`
	EvaluatedAt    string              `json:"evaluated_at"`
	Items          []RoundProgressItem `json:"items"`
}

func validRoundProgressNumbers(numbers []int64) bool {
	if len(numbers) < 1 || len(numbers) > 100 {
		return false
	}
	seen := make(map[int64]bool, len(numbers))
	for _, number := range numbers {
		if number < 1 || number > 2147483647 || seen[number] {
			return false
		}
		seen[number] = true
	}
	return true
}

// ReadRoundProgress reads one bounded, authorized local snapshot. It does not
// interpret imported history or collect source, captures, CI or provider state.
func (e *Engine) ReadRoundProgress(ctx context.Context, scope core.Scope, numbers []int64) (RoundProgress, error) {
	return e.readRoundProgress(ctx, scope, numbers, roundProgressView{})
}

// ReadRoundProgressStages splits the same occupancy into execution and
// adjudication without changing reservation or completion accounting.
func (e *Engine) ReadRoundProgressStages(ctx context.Context, scope core.Scope, numbers []int64) (RoundProgress, error) {
	return e.readRoundProgress(ctx, scope, numbers, roundProgressView{stages: true})
}

type roundProgressView struct {
	stages, queuePriority, queueDetails, queueCount, hostedLaneHold, activity, sourceRetry, sourceRetryTiming, replyWait, queuedSince, deploymentDraining, fixes, incomingRoutes bool
}

func (e *Engine) readRoundProgress(ctx context.Context, scope core.Scope, numbers []int64, view roundProgressView) (RoundProgress, error) {
	if ctx == nil || e == nil || e.store == nil || !identifier.MatchString(scope.ProjectID) || !validRoundProgressNumbers(numbers) {
		return RoundProgress{}, invalid()
	}
	numbers = append([]int64(nil), numbers...)
	out := RoundProgress{ProjectID: scope.ProjectID, Items: make([]RoundProgressItem, 0, len(numbers))}
	draining := view.deploymentDraining && e.deploymentDrain("status").Draining
	err := e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var queueConfig Configuration
		var queueRevision int64
		if view.queueDetails {
			queueConfig, queueRevision, _ = readConfiguration(ctx, tx, scope.ProjectID)
		}
		if view.hostedLaneHold && queueRevision > 0 {
			var err error
			out.HostedLaneHold, err = e.readHostedLaneHold(ctx, tx, scope.ProjectID, queueConfig.CapabilityID)
			if err != nil {
				return err
			}
		}
		var incoming map[int64]*int64
		if view.incomingRoutes {
			var err error
			incoming, err = readIncomingRouteProgress(ctx, tx, scope.ProjectID, numbers)
			if err != nil {
				return err
			}
		}
		for _, number := range numbers {
			item := RoundProgressItem{PullNumber: number, Channels: make([]RoundProgressChannel, 0, 2), IncomingRoutesPending: incoming[number]}
			for _, channel := range []string{"hosted", "cli"} {
				control, err := readRoundRecord(ctx, tx, scope.ProjectID, number, channel)
				if err != nil {
					return err
				}
				var execution, adjudication int64
				if control.Configured {
					// Older releases could leave undispatched requests on closed lanes.
					execution, adjudication, err = readRoundOccupancyStages(ctx, tx, control, "", control.Closed)
					if err != nil {
						return err
					}
				}
				progress := RoundProgressChannel{
					Channel: channel, Configured: control.Configured, Revision: control.Revision,
					Epoch: control.Epoch, Closed: control.Closed, Minimum: control.Minimum,
					Maximum: control.Maximum, MaximumUnbounded: control.MaximumUnbounded, Taper: control.Taper, Used: control.Used,
					Dry: control.Dry, Tapered: control.Tapered, Pending: execution + adjudication,
				}
				if view.stages {
					progress.PendingExecution, progress.PendingAdjudication = &execution, &adjudication
					if !control.Closed {
						progress.Wait, err = e.readChannelWait(ctx, tx, scope.ProjectID, number, channel, view.queuePriority)
						if err != nil {
							return err
						}
					}
					if progress.Wait == nil && progress.Pending == 0 {
						progress.CancelledWait, err = readChannelCancelledWait(ctx, tx, scope.ProjectID, number, channel)
						if err != nil {
							return err
						}
					}
				}
				if view.activity {
					progress.SubmissionEvidence, err = readSubmissionEvidence(ctx, tx, scope.ProjectID, number, channel)
					if err != nil {
						return err
					}
					progress.ActivityEvidence, err = readActivityEvidence(ctx, tx, scope.ProjectID, number, channel)
					if err != nil {
						return err
					}
				}
				if view.sourceRetry && !control.Closed {
					progress.SourceRetry, err = readChannelSourceRetry(ctx, tx, scope.ProjectID, number, channel)
					if err != nil {
						return err
					}
				}
				if view.replyWait && channel == "hosted" {
					progress.ReplyWait, err = readChannelHostedReplyWait(ctx, tx, scope.ProjectID, number)
					if err != nil {
						return err
					}
				}
				if view.queuedSince && !control.Closed && execution > 0 {
					progress.QueuedSince, err = readChannelQueuedSince(ctx, tx, scope.ProjectID, number, channel)
					if err != nil {
						return err
					}
					progress.DeploymentDraining = view.deploymentDraining && progress.QueuedSince != "" && draining
				}
				if view.sourceRetryTiming && progress.SourceRetry != nil {
					progress.SourceRetry.TimingState, err = sourceRetryTimingState(ctx, tx, progress.SourceRetry.AttemptID)
					if err != nil {
						return err
					}
				}
				if view.fixes {
					progress.FixesPending, err = pendingReviewFixes(ctx, tx, scope.ProjectID, number, channel)
					if err != nil {
						return err
					}
					if channel == "cli" {
						var retainedFixes bool
						progress.RetainedAdjudicationPending, retainedFixes, err = retainedCLIObligations(ctx, tx, scope.ProjectID, number)
						if err != nil {
							return err
						}
						progress.FixesPending = progress.FixesPending || retainedFixes
					}
					if channel == "hosted" {
						progress.UnreadReviews, err = hostedUnreadImportExists(ctx, tx, scope.ProjectID, number)
						if err != nil {
							return err
						}
					}
				}
				item.Channels = append(item.Channels, progress)
			}
			out.Items = append(out.Items, item)
		}
		if view.queueDetails && queueRevision > 0 {
			// Preserve the actual wait and round status if optional tooltip
			// details cannot finish within this read's remaining budget.
			if deadline, ok := ctx.Deadline(); ok {
				detailsCtx, cancel := context.WithDeadline(ctx, deadline.Add(-100*time.Millisecond))
				e.addQueuedReviewPositions(detailsCtx, tx, scope.ProjectID, queueConfig, queueRevision, out.Items, view.queueCount)
				cancel()
			}
		}
		out.EvaluatedAt = stamp()
		return nil
	})
	if err != nil {
		return RoundProgress{}, err
	}
	return out, nil
}

const channelQueuedSinceSQL = `SELECT min(created_at) FROM review_operations INDEXED BY review_round_operations_scope
	WHERE project_id=? AND pull_number=? AND channel=? AND state='queued' AND attempt_id=''`

// The oldest accepted request that no attempt has taken yet. An empty result
// leaves the field out rather than inventing a time.
func readChannelQueuedSince(ctx context.Context, tx *sql.Tx, project string, pull int64, channel string) (string, error) {
	var since sql.NullString
	err := tx.QueryRowContext(ctx, channelQueuedSinceSQL, project, pull, channel).Scan(&since)
	if err != nil {
		return "", err
	}
	if _, parseErr := time.Parse(time.RFC3339Nano, since.String); !since.Valid || parseErr != nil {
		return "", nil
	}
	return since.String, nil
}

// Match the receiving-policy projection in one bounded, indexed local read.
// Do not turn an invalidated fact into a misleading zero.
func readIncomingRouteProgress(ctx context.Context, tx *sql.Tx, project string, numbers []int64) (map[int64]*int64, error) {
	body, err := json.Marshal(numbers)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.value,
  (SELECT count(*) FROM review_route_policy_facts f WHERE f.project_id=? AND f.target_pull_number=p.value AND f.active=1 AND f.pending=1),
  EXISTS(SELECT 1 FROM review_route_policy_invalidations i WHERE i.project_id=? AND i.target_pull_number=p.value)
 FROM json_each(?) p`, project, project, string(body))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]*int64, len(numbers))
	for rows.Next() {
		var n, count int64
		var dirty bool
		if err := rows.Scan(&n, &count, &dirty); err != nil {
			return nil, err
		}
		if !dirty && count >= 0 && count <= 1<<53-1 {
			out[n] = &count
		}
	}
	return out, rows.Err()
}

// Source-only waits need not have an allowance timer. Only read the retry
// attached to a current queued operation, never an older stopped attempt.
// Per-lane reads name the lane index: without it SQLite walks every project
// operation in creation order to avoid a small sort, once per lane.
const channelSourceRetrySQL = `SELECT id FROM review_operations INDEXED BY review_round_operations_scope WHERE project_id=? AND pull_number=? AND channel=? AND state='queued' AND reason=? AND attempt_id='' ORDER BY created_at,id LIMIT 1`

func readChannelSourceRetry(ctx context.Context, tx *sql.Tx, project string, number int64, channel string) (*SourceRetry, error) {
	var id string
	err := tx.QueryRowContext(ctx, channelSourceRetrySQL, project, number, channel, sourceRetryReason).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o, err := readOperationBase(ctx, tx, project, id)
	if err != nil {
		return nil, err
	}
	if o.Wait == nil || o.Wait.SourceRetry == nil {
		return nil, waitUnavailable()
	}
	return o.Wait.SourceRetry, nil
}

// Project only a current queued intent, never infer a timer from a held run.
func (e *Engine) readChannelWait(ctx context.Context, tx *sql.Tx, project string, number int64, channel string, queuePriority bool) (*OperationWait, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT o.id FROM review_operations o JOIN review_operation_waits w ON w.operation_id=o.id WHERE o.project_id=? AND o.pull_number=? AND o.channel=? AND o.state='queued' AND o.attempt_id='' ORDER BY o.created_at,o.id LIMIT 1`, project, number, channel).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o, err := readOperationBase(ctx, tx, project, id)
	if err != nil {
		return nil, err
	}
	wait, err := e.operationWaitView(ctx, tx, o)
	if err != nil {
		return nil, err
	}
	if !queuePriority || channel != "hosted" || wait == nil || wait.Paused {
		return wait, nil
	}
	// Reuse actual accepted-intent admission priority, not the first PR with
	// remaining rounds. The latter may be skipped legitimately by lookahead.
	// These are bounded local reads in this same authorized snapshot; no source
	// refresh or provider request is performed. An unavailable hint leaves the
	// original retained timer intact rather than fabricating a queue blocker.
	configuration, revision, err := readConfiguration(ctx, tx, project)
	if err != nil {
		return wait, nil
	}
	earlier, err := e.earlierQueuedReviewIntent(ctx, tx, o, configuration, revision)
	if err == nil && earlier != nil {
		copy := *wait
		copy.QueueAheadPullNumber = earlier.PullNumber
		wait = &copy
	}
	return wait, nil
}

const channelCancelledWaitSQL = `SELECT o.id FROM review_operations o INDEXED BY review_round_operations_scope JOIN review_operation_waits w ON w.operation_id=o.id WHERE o.project_id=? AND o.pull_number=? AND o.channel=? AND o.state='cancelled' AND o.attempt_id='' AND w.baseline_attempt_id IS NOT NULL ORDER BY o.created_at DESC,o.id DESC LIMIT 1`

func readChannelCancelledWait(ctx context.Context, tx *sql.Tx, project string, number int64, channel string) (*CancelledWait, error) {
	var id string
	err := tx.QueryRowContext(ctx, channelCancelledWaitSQL, project, number, channel).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// This validates the original unused attempt, its owning operation and the
	// retained allowance proof, not just an arbitrary held/cancelled state pair.
	o, err := readOperationBase(ctx, tx, project, id)
	if err != nil {
		return nil, err
	}
	if o.ProjectID != project || o.PullNumber != number || o.Channel != channel || o.State != "cancelled" || o.AttemptID != "" || o.Wait == nil || o.Wait.BaselineAttemptID == "" || !sha.MatchString(o.HeadSHA) {
		return nil, waitUnavailable()
	}
	if _, ok := attemptRecordedTime(o.UpdatedAt); !ok {
		return nil, waitUnavailable()
	}
	return &CancelledWait{BaselineAttemptID: o.Wait.BaselineAttemptID, HeadSHA: o.HeadSHA, CancelledAt: o.UpdatedAt}, nil
}
