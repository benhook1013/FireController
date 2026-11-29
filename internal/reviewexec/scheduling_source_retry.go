package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const automaticSourceRetryDelay = 30 * time.Second

// The selection's retained monotonic revision is a conservative transition
// budget, not a retry counter. An ordinary failure is revision 3; each complete
// requeue/claim/failure costs three more revisions. Allowing only revisions <= 6
// permits at most two delayed retries of completed source holds. Restart
// recovery consumes this budget too, never replenishes it. Existing backup/restore retains both the
// revision and updated_at, so neither process restarts nor restore reset it.
func transientAutomaticSourceHold(r Run) bool {
	if !validChannel(r.Channel) || r.State != "held" || r.OperationID != "" || r.Revision < 3 || r.Revision > 6 {
		return false
	}
	switch r.Reason {
	case "source_budget_exhausted", "source_fetch_timeout", "source_provider_unavailable", "routed_findings_unavailable":
		return true
	}
	return false
}

// retryAutomaticSourceTx only requeues a previously accepted read-only intent.
// It is called after the normal coordinator's restore, authorizer, pause and
// active-operation checks, and only for an already suppressed semantic basis.
// No operation, attempt, grant or new selection is created here.
func (e *Engine) retryAutomaticSourceTx(ctx context.Context, tx *sql.Tx, project, basis string, schedulingRevision int64, now time.Time) (bool, error) {
	return e.retryAutomaticSourceChannelTx(ctx, tx, project, basis, schedulingRevision, now, "hosted")
}

func (e *Engine) retryAutomaticSourceChannelTx(ctx context.Context, tx *sql.Tx, project, basis string, schedulingRevision int64, now time.Time, channel string) (bool, error) {
	r, err := e.automaticSourceRetryCandidate(ctx, tx, project, basis, schedulingRevision, now, channel)
	if err != nil || r == nil {
		return false, err
	}
	if err = updateRunAt(ctx, tx, *r, "queued", "", "", now); err != nil {
		return false, err
	}
	return true, nil
}

// This read-only check is shared by preflight and writer revalidation.
func (e *Engine) automaticSourceRetryCandidate(ctx context.Context, tx *sql.Tx, project, basis string, schedulingRevision int64, now time.Time, channel string) (*Run, error) {
	if !validChannel(channel) {
		return nil, schedulingUnavailable()
	}
	var id string
	var retainedRevision any
	err := tx.QueryRowContext(ctx, `SELECT s.id,a.scheduling_revision FROM review_selections s JOIN review_automatic_selections a ON a.selection_id=s.id AND a.project_id=s.project_id WHERE s.project_id=? AND s.channel=? AND s.state='held' AND s.reason<>'linked_selection_quarantined' AND s.operation_id IS NULL AND s.revision BETWEEN 3 AND 6 AND (a.scheduling_revision=? OR (s.channel='hosted' AND typeof(a.scheduling_revision)='integer' AND a.scheduling_revision BETWEEN 1 AND ?-1)) AND (a.basis_sha256=? OR a.settled_basis_sha256=?) ORDER BY s.created_at DESC,s.id LIMIT 1`, project, channel, schedulingRevision, schedulingRevision, basis, basis).Scan(&id, &retainedRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := readRun(ctx, tx, project, id)
	if err != nil {
		return nil, err
	}
	if !transientAutomaticSourceHold(r) {
		return nil, nil
	}
	updated, err := time.Parse(time.RFC3339Nano, r.UpdatedAt)
	if err != nil {
		return nil, runUnavailable()
	}
	if now.Before(updated.Add(automaticSourceRetryDelay)) {
		return nil, nil
	}
	superseded, err := automaticSourceSuperseded(ctx, tx, r)
	if err != nil || superseded {
		return nil, err
	}
	configuration, _, reason, err := e.runBinding(ctx, tx, r)
	if err != nil || reason != "" {
		return nil, err
	}
	accepted, validRevision := retainedRevision.(int64)
	if !validRevision || accepted < 1 {
		return nil, schedulingUnavailable()
	}
	if accepted != schedulingRevision {
		generation, err := schedulingAuthorityContinuity(ctx, tx, project, r.ActorID, accepted, schedulingRevision, true)
		if err != nil || generation == 0 {
			return nil, err
		}
	}
	if r.Reason == "routed_findings_unavailable" {
		// A repaired projection can have the same source digest as before
		// invalidation. Reconsider the same intent, but do not spend its
		// bounded source retries while a configured pull's route facts are
		// dirty. Check the whole bounded queue: an eligible pull may depend
		// on an ancestor outside its current waiting cutoff.
		var dirty bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM json_each(?) q JOIN review_route_policy_invalidations i
			ON i.project_id=? AND i.target_pull_number=q.value)`, encoded(configuration.Queue), project).Scan(&dirty)
		if err != nil || dirty {
			return nil, err
		}
	}
	return &r, nil
}

// Recheck recovery fences during every admission snapshot, including after
// source I/O. Interrupted initial reads retain ordinary authorization continuity.
// Both recovery paths respect newer intent. Completed source holds require the
// exact accepted revision unless a pending Hosted retry proves unchanged
// persisted authority and lane basis. Incomplete evidence remains conservative.
func automaticSourceRecoveryFence(ctx context.Context, tx *sql.Tx, r Run) (string, error) {
	if !validChannel(r.Channel) || r.Revision < 4 {
		return "", nil
	}
	var retainedRevision any
	err := tx.QueryRowContext(ctx, `SELECT scheduling_revision FROM review_automatic_selections WHERE project_id=? AND selection_id=?`, r.ProjectID, r.ID).Scan(&retainedRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Compare native SQLite integers, not values coerced by Scan into int64.
	accepted, validRevision := retainedRevision.(int64)
	if !validRevision || accepted < 1 {
		return "", schedulingUnavailable()
	}
	current, err := readScheduling(ctx, tx, r.ProjectID)
	if err != nil {
		return "", err
	}
	if current.Revision == 0 {
		return "automation_authorization_changed", nil
	}
	initial, err := automaticSourceInitialRead(ctx, tx, r)
	if err != nil {
		return "", err
	}
	if initial {
		proved, err := verifiedInitialAutomaticSourceAcceptance(ctx, tx, r)
		if err != nil {
			return "", err
		}
		if !proved {
			return "selection_superseded", nil
		}
	} else if accepted != current.Revision {
		if r.Channel != "hosted" || r.State == "selected" || r.OperationID != "" || accepted >= current.Revision {
			return "automation_authorization_changed", nil
		}
		completed, err := verifiedCompletedAutomaticSourceHistory(ctx, tx, r)
		if err != nil {
			return "", err
		}
		if !completed {
			return "automation_authorization_changed", nil
		}
		generation, err := schedulingAuthorityContinuity(ctx, tx, r.ProjectID, r.ActorID, accepted, current.Revision, true)
		if err != nil {
			return "", err
		}
		if generation == 0 {
			return "automation_authorization_changed", nil
		}
	}
	superseded, err := automaticSourceSuperseded(ctx, tx, r)
	if err != nil {
		return "", err
	}
	if superseded {
		return "selection_superseded", nil
	}
	return "", nil
}

// Only a complete canonical source journal distinguishes a completed retry
// from an unproved interrupted read. Settings authority cannot supply that proof.
func verifiedCompletedAutomaticSourceHistory(ctx context.Context, tx *sql.Tx, r Run) (bool, error) {
	if r.Revision < 4 || r.Revision > 10000 {
		return false, nil
	}
	acceptance, err := readSelectionRequestedEvent(ctx, tx, r)
	if err != nil || acceptance.sequence == 0 || acceptance.Origin != selectionOriginAutomatic {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT revision,sequence,actor_id,typeof(event_type),
 CASE WHEN typeof(payload_json)='text' AND length(CAST(payload_json AS BLOB))<=4096 THEN payload_json END
 FROM events WHERE project_id=? AND resource_id=? AND (event_type='review.selection_updated'
 OR (typeof(event_type)='blob' AND CAST(event_type AS TEXT)='review.selection_updated'))
 ORDER BY revision,sequence LIMIT ?`, r.ProjectID, r.ID, r.Revision+1)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	previous, sequence, next, completed := "queued", acceptance.sequence, int64(2), false
	for rows.Next() {
		var revision, order, actor any
		var eventType string
		var body sql.NullString
		if err := rows.Scan(&revision, &order, &actor, &eventType, &body); err != nil {
			return false, err
		}
		ord, ok := order.(int64)
		if revision != next || next > r.Revision || !ok || ord <= sequence || actor != r.ActorID || eventType != "text" || !body.Valid {
			return false, nil
		}
		var event struct {
			Reason string `json:"reason"`
			State  string `json:"state"`
		}
		if json.Unmarshal([]byte(body.String), &event) != nil || encoded(event) != body.String {
			return false, nil
		}
		switch event.State {
		case "selecting":
			if previous != "queued" || event.Reason != "" {
				return false, nil
			}
		case "queued":
			if (previous != "selecting" && previous != "held") || event.Reason != "" {
				return false, nil
			}
		case "held":
			if previous != "selecting" {
				return false, nil
			}
			switch event.Reason {
			case "source_budget_exhausted", "source_fetch_timeout", "source_provider_unavailable", "routed_findings_unavailable":
				completed = true
			default:
				return false, nil
			}
		default:
			return false, nil
		}
		if next == r.Revision && (event.State != r.State || event.Reason != r.Reason) {
			return false, nil
		}
		previous, sequence, next = event.State, ord, next+1
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return completed && next == r.Revision+1, nil
}

// An interrupted read can relax exact-revision continuity only when this
// selection durably recorded its automatic acceptance. The common decoder
// validates the unique revision-one event and binds its actor, worker and lane.
func verifiedInitialAutomaticSourceAcceptance(ctx context.Context, q EvidenceQuery, r Run) (bool, error) {
	event, err := readSelectionRequestedEvent(ctx, q, r)
	if err != nil {
		return false, err
	}
	return event.sequence > 0 && event.Origin == selectionOriginAutomatic, nil
}

// A revision alone cannot distinguish restart recovery from a completed hold.
// Prove every retained transition was an unfinished read before relaxing the
// exact-revision fence. A held event (whatever its reason), missing/duplicate
// revision, non-increasing event sequence or malformed payload keeps that fence. Aggregate in SQL rather than
// copying an unbounded event history into each admission snapshot.
func automaticSourceInitialRead(ctx context.Context, tx *sql.Tx, r Run) (bool, error) {
	acceptance, err := readSelectionRequestedEvent(ctx, tx, r)
	if err != nil || acceptance.sequence == 0 {
		return false, err
	}
	var count, distinct, first, last, invalid int64
	err = tx.QueryRowContext(ctx, `WITH transitions AS (
 SELECT revision,sequence,actor_id,payload_json,event_type,lag(sequence) OVER (ORDER BY revision,sequence) AS previous_sequence
 FROM events WHERE project_id=? AND resource_id=? AND (event_type='review.selection_updated'
 OR (typeof(event_type)='blob' AND CAST(event_type AS TEXT)='review.selection_updated'))
 )
 SELECT count(*),count(DISTINCT revision),COALESCE(min(revision),0),COALESCE(max(revision),0),COALESCE(sum(
 CASE WHEN typeof(revision)='integer' AND typeof(sequence)='integer' AND sequence>? AND
 typeof(actor_id)='text' AND actor_id=? AND typeof(event_type)='text' AND
 (previous_sequence IS NULL OR sequence>previous_sequence) AND typeof(payload_json)='text' THEN
  CASE WHEN payload_json=json_object('reason','','state',CASE WHEN revision%2=0 THEN 'selecting' ELSE 'queued' END)
  AND (revision<>? OR payload_json=json_object('reason','','state',?)) THEN 0 ELSE 1 END
 ELSE 1 END),0)
 FROM transitions`, r.ProjectID, r.ID, acceptance.sequence, r.ActorID, r.Revision, r.State).Scan(&count, &distinct, &first, &last, &invalid)
	if err != nil {
		return false, err
	}
	return count == r.Revision-1 && distinct == count && first == 2 && last == r.Revision && invalid == 0, nil
}

func automaticSourceSuperseded(ctx context.Context, tx *sql.Tx, r Run) (bool, error) {
	// Any later or simultaneous same-channel intent supersedes this recovery, even if
	// that intent was cancelled, denied, held or completed. A directly submitted
	// operation is also a fence; never recover behind its cancellation/uncertainty.
	// A positively bound selection child uses its parent's acceptance order,
	// not the later operation creation event. Missing custody remains a fence.
	// Match the closed canonical acceptance shapes without parsing untrusted
	// payloads. Channel and worker are restricted to JSON-safe native IDs,
	// so SQLite json_object emits the same bytes as selectionRequestedEvent.
	// Event sequence is the durable acceptance order even if the wall clock
	// moves backwards. Legacy eventless rows stay readable, but their
	// timestamps cannot prove same-channel precedence for automatic recovery.
	var accepted int64
	err := tx.QueryRowContext(ctx, `SELECT sequence FROM events WHERE project_id=? AND resource_id=? AND event_type='review.selection_requested' AND revision=1 ORDER BY sequence DESC LIMIT 1`, r.ProjectID, r.ID).Scan(&accepted)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var superseded bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM review_selections s WHERE s.project_id=? AND s.channel=? AND s.id<>?
 AND NOT EXISTS(SELECT 1 FROM events e WHERE e.project_id=s.project_id AND e.resource_id=s.id AND e.event_type='review.selection_requested' AND e.revision=1)
) OR EXISTS(
 SELECT 1 FROM review_operations o WHERE o.project_id=? AND o.channel=?
 AND NOT EXISTS(SELECT 1 FROM events e WHERE e.project_id=o.project_id AND e.resource_id=o.id AND e.event_type='review.requested' AND e.revision=1)
) OR EXISTS(
 SELECT 1 FROM events e JOIN review_selections s ON s.project_id=e.project_id AND s.id=e.resource_id
 WHERE e.project_id=? AND e.sequence>? AND e.event_type='review.selection_requested' AND e.revision=1 AND s.channel=?
) OR EXISTS(
 SELECT 1 FROM events e JOIN review_operations o ON o.project_id=e.project_id AND o.id=e.resource_id
 WHERE e.project_id=? AND e.sequence>? AND e.event_type='review.requested' AND e.revision=1 AND o.channel=?
 AND NOT EXISTS(
   SELECT 1 FROM review_selections parent
   JOIN events accept ON accept.project_id=parent.project_id AND accept.resource_id=parent.id
     AND accept.event_type='review.selection_requested' AND accept.revision=1
   WHERE parent.project_id=o.project_id AND parent.operation_id=o.id AND parent.state='selected'
     AND parent.actor_id=o.actor_id AND parent.worker_id=o.worker_id AND parent.channel=o.channel
     AND parent.configuration_revision=o.configuration_revision AND parent.policy_revision=o.policy_revision
     AND parent.capability_fingerprint=o.capability_fingerprint
     AND parent.expected_pull_number IN (0,o.pull_number)
     AND accept.actor_id=parent.actor_id AND typeof(accept.sequence)='integer'
     AND accept.sequence>0 AND accept.sequence<e.sequence
     AND typeof(accept.payload_json)='text' AND length(CAST(accept.payload_json AS BLOB))<=4096
     AND (accept.payload_json=json_object('channel',parent.channel)
          OR (typeof(parent.worker_id)='text' AND length(parent.worker_id) BETWEEN 1 AND 128
              AND parent.worker_id NOT GLOB '*[^A-Za-z0-9_-]*'
              AND instr(parent.worker_id,char(0))=0
              AND accept.payload_json IN (
                json_object('channel',parent.channel,'origin','explicit','worker_id',parent.worker_id),
                json_object('channel',parent.channel,'origin','automatic','worker_id',parent.worker_id))))
     AND (SELECT count(*) FROM events witness WHERE witness.project_id=parent.project_id AND witness.resource_id=parent.id
          AND witness.event_type='review.selection_requested' AND witness.revision=1)=1
 )
)`, r.ProjectID, r.Channel, r.ID, r.ProjectID, r.Channel, r.ProjectID, accepted, r.Channel, r.ProjectID, accepted, r.Channel).Scan(&superseded)
	return superseded, err
}
