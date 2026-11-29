package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/benhook1013/FireController/internal/core"
)

// earlierQueuedReviewIntent preserves project queue priority even while the
// earlier request's timer is not due. It reserves no provider capacity. Both
// scheduler selection and the serialized attempt claim use this same snapshot
// check; allow_out_of_order concerns dependencies, not scheduling priority.
func (e *Engine) earlierQueuedReviewIntent(ctx context.Context, tx *sql.Tx, o Operation, c Configuration, revision int64) (*Operation, error) {
	return e.earlierQueuedReviewIntentWithWitness(ctx, tx, o, c, revision, nil, nil, false)
}

type queuePriorityKey struct {
	project string
	channel string
	pull    int64
}

// An empty predecessor set can be reused only inside one read transaction.
// Binding-dependent decisions still run separately for every candidate.
func (e *Engine) earlierQueuedReviewIntentInSnapshot(ctx context.Context, tx *sql.Tx, o Operation, c Configuration, revision int64, empty map[queuePriorityKey]bool) (*Operation, error) {
	return e.earlierQueuedReviewIntentWithWitness(ctx, tx, o, c, revision, empty, nil, true)
}

type queuePriorityPreflight struct {
	cause                  error
	predecessors           []Operation
	configuration          Configuration
	revision, repositoryID int64
}

func (p *queuePriorityPreflight) Error() string { return p.cause.Error() }
func (p *queuePriorityPreflight) Unwrap() error { return p.cause }

func (e *Engine) earlierQueuedReviewIntentWithWitness(ctx context.Context, tx *sql.Tx, o Operation, c Configuration, revision int64, empty map[queuePriorityKey]bool, witness *independentClaimWitness, collectPreflight bool) (*Operation, error) {
	position := slices.Index(c.Queue, o.PullNumber)
	if !validChannel(o.Channel) || o.State != "queued" || position < 1 || c.Paused || revision < o.ConfigurationRevision {
		return nil, nil
	}
	key := queuePriorityKey{o.ProjectID, o.Channel, o.PullNumber}
	if empty[key] {
		return nil, nil
	}
	queue, err := json.Marshal(c.Queue)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT o.id FROM review_operations o
JOIN json_each(?) q ON q.value=o.pull_number AND q.key<?
WHERE o.project_id=? AND o.channel=? AND o.state='queued' AND o.reason<>'cli_draft_wait'
AND NOT EXISTS (SELECT 1 FROM review_operation_waits w WHERE w.operation_id=o.id AND w.paused=1)
ORDER BY q.key,o.created_at,o.id`, string(queue), position, o.ProjectID, o.Channel)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(operationValue(&id)); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	// An exact empty predecessor set needs no applicability decision. The
	// selected operation still faces all normal guards at actual claim.
	if len(ids) == 0 {
		if empty != nil {
			empty[key] = true
		}
		return nil, nil
	}
	// Inapplicable requests must still reach normal StartAttempt hold handling,
	// rather than being hidden behind another intent indefinitely.
	valid, err := e.hostedPriorityBinding(ctx, tx, o)
	if err != nil || !valid {
		return nil, err
	}
	var preflight *queuePriorityPreflight
	var repositoryID int64
	for _, id := range ids {
		earlier, err := readOperation(ctx, tx, o.ProjectID, id)
		if err != nil {
			return nil, err
		}
		valid, err := e.hostedPriorityBinding(ctx, tx, earlier)
		if err != nil {
			// A proved conflict affects this earlier queued Hosted intent only.
			// Independent admission and dependency checks still run normally.
			var conflict *localSelectionCustodyConflict
			if o.Channel == "hosted" && errors.As(err, &conflict) &&
				conflict.project == earlier.ProjectID && conflict.operation == earlier.ID {
				continue
			}
			var local *pullSchedulingStateError
			if !errors.As(err, &local) || local.project != earlier.ProjectID || local.pull != earlier.PullNumber ||
				!independentClaimPair(c, revision, earlier, o) {
				return nil, err
			}
			if repositoryID == 0 {
				if readErr := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, o.ProjectID).Scan(&repositoryID); readErr != nil {
					return nil, readErr
				}
			}
			if witness != nil && witness.matches(e.sampleExecutionTime(), repositoryID, c, revision, earlier, o) {
				continue
			}
			if preflight == nil {
				preflight = &queuePriorityPreflight{cause: err, configuration: c, revision: revision, repositoryID: repositoryID}
			}
			preflight.predecessors = append(preflight.predecessors, earlier)
			// Only the supervisor's read pass collects additional pairs for
			// one trusted observation outside the claim transaction.
			if !collectPreflight {
				return nil, preflight
			}
			continue
		}
		if valid {
			return &earlier, nil
		}
	}
	if preflight != nil {
		return nil, preflight
	}
	return nil, nil
}

func (e *Engine) hostedPriorityBinding(ctx context.Context, tx *sql.Tx, o Operation) (bool, error) {
	// A proved custody hold is already ineligible; do not let it consult or
	// block unrelated source or provider evidence.
	if err := requireUnquarantinedSelectionLink(ctx, tx, o.ProjectID, o.ID); err != nil {
		if isLinkedSelectionCustodyHeld(err) {
			return false, nil
		}
		return false, err
	}
	var err error
	if o.Channel == "cli" {
		var dirty bool
		if err := tx.QueryRowContext(ctx, "SELECT "+comparisonDirtyExists, o.ProjectID, o.PullNumber, o.Channel).Scan(&dirty); err != nil {
			return false, err
		}
		if dirty {
			return false, nil
		}
	}
	if o.Channel == "hosted" {
		var installed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE key='schema:reviews')`).Scan(&installed); err != nil {
			return false, err
		}
		if installed {
			var repository int64
			err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, o.ProjectID).Scan(&repository)
			if err != nil {
				return false, err
			}
			pending, readErr := selectionExternalHostedPending(ctx, tx, o.ProjectID, repository, o.PullNumber)
			if readErr != nil {
				return false, readErr
			}
			if pending {
				return false, nil
			}
		}
	}
	_, err = e.currentExecutionContext(ctx, tx, o)
	if err == nil {
		return true, nil
	}
	// A proved mismatch removes only this candidate's priority. Its own
	// admission remains refused, and operational storage errors still return.
	var binding *operationSelectionBindingStateError
	var selection *retainedSelectionStateError
	if errors.As(err, &binding) || errors.As(err, &selection) {
		return false, nil
	}
	var refusal *core.Error
	if errors.As(err, &refusal) && refusal.Status >= 400 && refusal.Status < 500 {
		return false, nil
	}
	return false, err
}
