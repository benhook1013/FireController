package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/reviews"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

func validateConfigurationShape(c Configuration) error {
	if c.QueueSortMode != "" && c.QueueSortMode != "auto" && c.QueueSortMode != "manual" {
		return invalid()
	}
	if !identifier.MatchString(c.CapabilityID) || c.ExpectedRevision == nil || *c.ExpectedRevision < 0 || c.Mode != "independent" && c.Mode != "stacked" || c.Queue == nil || len(c.Channels) == 0 || len(c.Channels) > 2 {
		return invalid()
	}
	numbers := map[int64]bool{}
	for _, n := range c.Queue {
		if n < 1 || n > 2147483647 || numbers[n] {
			return invalid()
		}
		numbers[n] = true
	}
	channels := map[string]bool{}
	for _, s := range c.Channels {
		if !validChannel(s) || channels[s] {
			return invalid()
		}
		channels[s] = true
	}
	return nil
}

func (e *Engine) validateConfiguration(c Configuration) error {
	if err := validateConfigurationShape(c); err != nil {
		return err
	}
	capability, ok := e.capabilities[c.CapabilityID]
	if !ok {
		return invalid()
	}
	for _, channel := range c.Channels {
		if !slices.Contains(capability.Channels, channel) {
			return invalid()
		}
	}
	return nil
}

// Configure retains every configuration revision. An update never silently
// rebinds an already queued request to another provider or source policy.
func (e *Engine) Configure(ctx context.Context, scope core.Scope, key string, c Configuration) (json.RawMessage, error) {
	if err := validateConfigurationShape(c); err != nil {
		return nil, err
	}
	if !identifier.MatchString(scope.ProjectID) {
		return nil, invalid()
	}
	return e.store.Mutate(ctx, scope, core.Mutation{Operation: "reviews.configure", Target: "configuration", Key: key, Request: c}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0) FROM review_execution_config WHERE project_id=?`, scope.ProjectID).Scan(&revision); err != nil {
			return nil, err
		}
		var previous Configuration
		if revision > 0 {
			var err error
			previous, _, err = readConfiguration(ctx, tx, scope.ProjectID)
			if err != nil {
				return nil, err
			}
		}
		if c.QueueSortMode != "" && !e.queueSortingWrites {
			return nil, core.Fail("queue_sorting_upgrade_required", "Queue sorting changes require compatible backup and rollback readers.", 409)
		}
		// Older clients omit sorting; do not silently reset an explicit project choice.
		if c.QueueSortMode == "" && revision > 0 {
			c.QueueSortMode = previous.QueueSortMode
		}
		if revision == 0 || c.CapabilityID != previous.CapabilityID {
			operator, err := core.IsInstanceAdministrator(ctx, tx, scope.PrincipalID)
			if err != nil {
				return nil, err
			}
			if !operator && e.managerSelectable[c.CapabilityID] {
				// A project manager may bind a capability the operator
				// marked manager_selectable; other bindings stay operator-only.
				operator = e.store.AuthorizeProjectManager(ctx, tx, scope) == nil
			}
			if !operator {
				return nil, core.Fail("operator_capability_binding_required", "A service operator must establish or change this project's provider capability unless it is marked manager-selectable and you manage this project; preserve its current capability_id.", 403)
			}
		}
		if err := e.validateConfiguration(c); err != nil {
			return nil, err
		}
		// Check current installation support before revision conflicts for new
		// writes. Authorized exact receipt replay has already returned from
		// Mutate, so removing a capability never invalidates historical recovery.
		if revision != *c.ExpectedRevision {
			return nil, conflict()
		}
		canonical, err := reviews.QueueMembershipActive(ctx, tx)
		if err != nil {
			return nil, err
		}
		if canonical {
			var operation string
			err = tx.QueryRowContext(ctx, `SELECT o.id FROM json_each(?2) old
 JOIN review_operations o ON o.project_id=?1 AND o.pull_number=old.value
 WHERE o.state NOT IN ('completed','held','failed','cancelled','rate_limited')
 AND old.value NOT IN (SELECT value FROM json_each(?3)) ORDER BY o.created_at,o.id LIMIT 1`, scope.ProjectID, encoded(previous.Queue), encoded(c.Queue)).Scan(&operation)
			if err == nil {
				return nil, queueOperationPending(operation)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		return e.persistConfiguration(ctx, tx, scope, previous, c, revision, 0, nil)
	})
}

// persistConfiguration is shared by full replacement and narrow
// ordinary queue edits. Callers establish authority and the exact prior revision.
// A nonnil order scopes bulk reorder publication to only the selected PR slots.
func (e *Engine) persistConfiguration(ctx context.Context, tx *sql.Tx, scope core.Scope, previous, c Configuration, revision, restore int64, order []int64) (Receipt, error) {
	if restore != 0 && e.publishQueue == nil {
		return Receipt{}, core.Fail("review_projection_unavailable", "Restoring a retired PR requires the native review queue projection.", 409)
	}
	if revision == math.MaxInt64 {
		return Receipt{}, core.Fail("revision_exhausted", "The execution configuration revision cannot advance further.", 409)
	}
	// Enrolling a new PR/channel installs the current project plan atomically.
	// Existing pairs are deliberately untouched by pause/order/capability
	// edits, including installations upgraded from unconfigured controls.
	defaults, err := enrollmentRoundDefaults(ctx, tx, scope.ProjectID)
	if err != nil {
		return Receipt{}, err
	}
	queries := newEnrollmentQueries(tx)
	defer queries.close()
	previouslyEnrolled := make(map[int64]bool, len(previous.Queue))
	for _, pull := range previous.Queue {
		previouslyEnrolled[pull] = true
	}
	for _, pull := range c.Queue {
		for _, channel := range c.Channels {
			if previouslyEnrolled[pull] && slices.Contains(previous.Channels, channel) {
				continue
			}
			// Removing and re-adding a legacy pair must not grant new rounds
			// over retained native work that was accepted without a control.
			var retained bool
			if err := queries.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE project_id=? AND pull_number=? AND channel=?)`, scope.ProjectID, pull, channel).Scan(&retained); err != nil {
				return Receipt{}, err
			}
			if retained {
				continue
			}
			bounds := defaults.CLI
			if channel == "hosted" {
				bounds = defaults.Hosted
			}
			if err := initializeRoundControlQueries(ctx, tx, queries, scope, pull, channel, bounds.Minimum, bounds.Maximum); err != nil {
				return Receipt{}, err
			}
		}
	}
	projectionChanged := false
	canonical, err := reviews.QueueMembershipActive(ctx, tx)
	if err != nil {
		return Receipt{}, err
	}
	written := canonical && (order == nil || !slices.Equal(previous.Queue, c.Queue))
	if written {
		if err := insertExecutionConfiguration(ctx, tx, scope.ProjectID, revision+1, c); err != nil {
			return Receipt{}, err
		}
	}
	if e.publishQueue != nil {
		publishedQueue := c.Queue
		if order != nil && !canonical {
			publishedQueue = order
		}
		projectionChanged, err = e.publishQueue(ctx, tx, scope, previous.Queue, publishedQueue, restore)
		if err != nil {
			return Receipt{}, err
		}
	}
	if order != nil && slices.Equal(previous.Queue, c.Queue) && !projectionChanged {
		return Receipt{ID: scope.ProjectID, State: "unchanged", Revision: revision}, nil
	}
	for _, number := range c.Queue {
		if !previouslyEnrolled[number] {
			if err := e.followExplicitWork(ctx, tx, scope, number); err != nil {
				return Receipt{}, err
			}
		}
	}
	revision++
	if !written {
		if err := insertExecutionConfiguration(ctx, tx, scope.ProjectID, revision, c); err != nil {
			return Receipt{}, err
		}
	}
	if err := core.AppendEvent(ctx, tx, scope, "reviews.configured", scope.ProjectID, revision, map[string]any{"revision": revision, "paused": c.Paused}); err != nil {
		return Receipt{}, err
	}
	return Receipt{ID: scope.ProjectID, State: "configured", Revision: revision}, nil
}

type configurationWriter interface {
	reviews.HistoryQuery
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertExecutionConfiguration(ctx context.Context, q configurationWriter, project string, revision int64, config Configuration) error {
	body, err := reviews.StoredQueueConfiguration(ctx, q, project, encoded(config), config.Queue)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO review_execution_config(project_id,revision,body_json) VALUES(?,?,?)`, project, revision, body)
	return err
}

func readConfiguration(ctx context.Context, tx *sql.Tx, project string) (Configuration, int64, error) {
	var rawRevision, rawBody any
	var c Configuration
	err := tx.QueryRowContext(ctx, `SELECT revision,body_json FROM review_execution_config WHERE project_id=? ORDER BY revision DESC LIMIT 1`, project).Scan(&rawRevision, &rawBody)
	if errors.Is(err, sql.ErrNoRows) {
		return c, 0, core.Fail("reviews_unconfigured", "Review execution is not configured for this project.", 409)
	}
	if err != nil {
		return c, 0, err
	}
	revision, revisionOK := rawRevision.(int64)
	body, bodyOK := rawBody.(string)
	if bodyOK {
		body, err = reviews.ResolveQueueConfiguration(ctx, tx, project, body)
		if err != nil {
			return c, 0, err
		}
	}
	if !revisionOK || revision < 1 || !bodyOK || strictjson.Decode([]byte(body), &c) != nil || validateConfigurationShape(c) != nil {
		return c, 0, &automaticProjectStateError{newStoredUnavailable(storedConfigurationHistory, "Stored review configuration is unavailable.")}
	}
	return c, revision, nil
}

// Enqueue returns a durable compact receipt without contacting any provider or
// preparing a workspace. Exact key replay survives later config/head movement.
func (e *Engine) Enqueue(ctx context.Context, scope core.Scope, key string, r Request) (json.RawMessage, error) {
	if r.ExpectedConfigurationRevision < 1 || r.PullNumber < 1 || r.PullNumber > 2147483647 || !validChannel(r.Channel) || !sha.MatchString(r.HeadSHA) {
		return nil, invalid()
	}
	result, err := e.store.Mutate(ctx, scope, core.Mutation{Operation: "reviews.request", Target: "requests", Key: key, Request: r}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		receipt, err := e.enqueueRequestTx(ctx, tx, scope, r, "")
		if err == nil {
			err = e.followExplicitWork(ctx, tx, scope, r.PullNumber)
		}
		return receipt, err
	})
	if err == nil {
		select {
		case e.wake <- struct{}{}:
		default:
		}
	}
	return result, err
}

const (
	requestProjectCapacity = 32
	requestGlobalCapacity  = 256
)

// enqueueRequestTx shares native acceptance after the caller has established
// current authority. scope supplies checked attribution; it is not authentication.
// A selection or equivalent-source successor carries its original private binding.
func (e *Engine) enqueueRequestTx(ctx context.Context, tx *sql.Tx, scope core.Scope, r Request, binding string) (Receipt, error) {
	if err := requirePullScheduling(ctx, tx, scope.ProjectID, r.PullNumber); err != nil {
		return Receipt{}, err
	}
	c, revision, err := readConfiguration(ctx, tx, scope.ProjectID)
	if err != nil {
		return Receipt{}, err
	}
	if revision != r.ExpectedConfigurationRevision {
		return Receipt{}, configurationRevisionConflict(revision)
	}
	if c.Paused {
		return Receipt{}, core.Fail("reviews_paused", "Review execution is paused for this project.", 409)
	}
	if err = e.validateConfiguration(c); err != nil {
		return Receipt{}, core.Fail("capability_unavailable", "The configured review capability is unavailable.", 409)
	}
	if !slices.Contains(c.Queue, r.PullNumber) || !slices.Contains(c.Channels, r.Channel) {
		return Receipt{}, core.Fail("review_not_configured", "The selected PR or channel is not configured.", 409)
	}
	capability := e.capabilities[c.CapabilityID]
	if binding == "" {
		binding = capability.operationFingerprint(r.Channel)
	} else if !capability.matchesOperation(r.Channel, binding) {
		return Receipt{}, conflict()
	}
	var pending string
	err = tx.QueryRowContext(ctx, `SELECT id FROM review_operations WHERE project_id=? AND pull_number=? AND channel=? AND state IN ('queued','preparing','posting','active','uncertain') ORDER BY created_at,id LIMIT 1`, scope.ProjectID, r.PullNumber, r.Channel).Scan(&pending)
	if err == nil {
		channelName := "CLI"
		if r.Channel == "hosted" {
			channelName = "Hosted"
		}
		return Receipt{}, &core.Error{Code: "review_inflight", Message: "This PR already has a pending " + channelName + " review request; keep or control that original operation.", Status: 409, Details: map[string]string{"operation_id": pending}}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, err
	}
	if r.Channel == "hosted" {
		// Adopt reply-pending holds now: the periodic adoption can lag a new
		// request by a minute, which let FireMUD #3445 post a second allowance
		// query per head (8 Dec 2026) and burn chat allowance.
		if present, err := hostedReplyWaitsPresent(ctx, tx); err != nil {
			return Receipt{}, err
		} else if present {
			if err := e.adoptHostedReplyWaits(ctx, tx, e.sampleExecutionTime().UTC()); err != nil {
				return Receipt{}, err
			}
		}
		if err := requireNoHostedReplyWait(ctx, tx, scope.ProjectID, r.PullNumber, r.HeadSHA); err != nil {
			return Receipt{}, err
		}
	}
	if err := requireSourceObligationsClear(ctx, tx, scope.ProjectID, r.PullNumber); err != nil {
		return Receipt{}, err
	}
	if err := requireExternalHostedSettled(ctx, tx, scope.ProjectID, r.PullNumber, r.Channel); err != nil {
		return Receipt{}, err
	}
	policy, err := readPolicy(ctx, tx, scope.ProjectID)
	if err != nil {
		return Receipt{}, err
	}
	if err := checkIncomingRoutesForReview(ctx, tx, scope.ProjectID, r.PullNumber, policy.Policy); err != nil {
		return Receipt{}, err
	}
	var local, total int
	if err = tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(CASE WHEN project_id=? THEN 1 ELSE 0 END),0) FROM review_operations WHERE state IN ('queued','preparing','posting','active','uncertain')`, scope.ProjectID).Scan(&total, &local); err != nil {
		return Receipt{}, err
	}
	if local >= requestProjectCapacity || total >= requestGlobalCapacity {
		return Receipt{}, core.Fail("overloaded", "Review request capacity is occupied; recover or finish existing operations.", 503)
	}
	id, at := core.NewID("review_operation"), stamp()
	if _, err = tx.ExecContext(ctx, `INSERT INTO review_operations(id,project_id,actor_id,worker_id,configuration_revision,policy_revision,capability_fingerprint,pull_number,channel,head_sha,state,revision,reason,attempt_id,created_at,updated_at,allow_out_of_order,override_file_limit) VALUES(?,?,?,?,?,?,?,?,?,?,'queued',1,'','',?,?,?,?)`, id, scope.ProjectID, scope.PrincipalID, scope.WorkerID, revision, policy.Revision, binding, r.PullNumber, r.Channel, r.HeadSHA, at, at, r.AllowOutOfOrder, r.OverrideFileLimit); err != nil {
		return Receipt{}, err
	}
	if err = bindRoundControl(ctx, tx, Operation{ID: id, ProjectID: scope.ProjectID, PullNumber: r.PullNumber, Channel: r.Channel, State: "queued"}); err != nil {
		return Receipt{}, err
	}
	if err = core.AppendEvent(ctx, tx, scope, "review.requested", id, 1, map[string]any{"pull_number": r.PullNumber, "channel": r.Channel}); err != nil {
		return Receipt{}, err
	}
	return Receipt{ID: id, State: "queued", Revision: 1, ReviewSize: reviews.ReceiptReviewSize(ctx, tx, scope.ProjectID, r.PullNumber, r.HeadSHA)}, nil
}

func readOperation(ctx context.Context, tx EvidenceQuery, project, id string) (Operation, error) {
	o, err := readOperationBase(ctx, tx, project, id)
	if err == nil {
		o.Allowance, err = readHeldAllowance(ctx, tx, o)
	}
	if err == nil {
		o.Intent, err = readIntentProgress(ctx, tx, o)
	}
	return o, err
}

// retainedOperationDecodeError is produced only by a destination scanner after
// SQL has returned a value. Query, transaction and context errors never acquire
// this classification, so priority can isolate corrupt candidates safely.
type retainedOperationDecodeError struct{ error }

func (e *retainedOperationDecodeError) Unwrap() error { return e.error }

type operationValueScanner[T string | int64 | bool] struct{ destination *T }

func (s operationValueScanner[T]) Scan(value any) error {
	// SQLite returns TEXT as string and INTEGER as int64. Conversion here
	// would hide corrupt BLOB/text fields before candidate-local isolation.
	var native bool
	switch any(*s.destination).(type) {
	case string:
		_, native = value.(string)
	case int64:
		_, native = value.(int64)
	case bool:
		n, ok := value.(int64)
		native = ok && (n == 0 || n == 1)
	}
	if !native {
		return &retainedOperationDecodeError{core.Fail("storage_unavailable", "Stored review operation is unavailable.", 500)}
	}
	var decoded sql.Null[T]
	if err := decoded.Scan(value); err != nil || !decoded.Valid {
		return &retainedOperationDecodeError{core.Fail("storage_unavailable", "Stored review operation is unavailable.", 500)}
	}
	*s.destination = decoded.V
	return nil
}

func operationValue[T string | int64 | bool](destination *T) sql.Scanner {
	return operationValueScanner[T]{destination: destination}
}

func isRetainedOperationDecodeError(err error) bool {
	var malformed *retainedOperationDecodeError
	return errors.As(err, &malformed)
}

func readOperationBase(ctx context.Context, tx EvidenceQuery, project, id string) (Operation, error) {
	o, err := readOperationIdentity(ctx, tx, project, id)
	if err == nil {
		o.Wait, err = readOperationWait(ctx, tx, o)
		if err == nil && o.State == "queued" && o.Reason == sourceRetryReason && (o.Wait == nil || o.Wait.SourceRetry == nil) {
			err = waitUnavailable()
		}
	}
	return o, err
}

// Capacity reads the operation binding without loading its wait projection.
func readOperationIdentity(ctx context.Context, tx EvidenceQuery, project, id string) (Operation, error) {
	var o Operation
	orderColumn, limitColumn, err := operationFlagColumns(ctx, tx)
	if err != nil {
		return o, err
	}
	err = tx.QueryRowContext(ctx, `SELECT id,project_id,actor_id,worker_id,configuration_revision,policy_revision,capability_fingerprint,pull_number,channel,head_sha,state,revision,reason,attempt_id,created_at,updated_at,`+orderColumn+`,`+limitColumn+` FROM review_operations WHERE project_id=? AND id=?`, project, id).Scan(operationValue(&o.ID), operationValue(&o.ProjectID), operationValue(&o.ActorID), operationValue(&o.WorkerID), operationValue(&o.ConfigurationRevision), operationValue(&o.PolicyRevision), operationValue(&o.CapabilityFingerprint), operationValue(&o.PullNumber), operationValue(&o.Channel), operationValue(&o.HeadSHA), operationValue(&o.State), operationValue(&o.Revision), operationValue(&o.Reason), operationValue(&o.AttemptID), operationValue(&o.CreatedAt), operationValue(&o.UpdatedAt), operationValue(&o.AllowOutOfOrder), operationValue(&o.OverrideFileLimit))
	if errors.Is(err, sql.ErrNoRows) {
		return o, core.Fail("not_found", "The review operation is unavailable in this project.", 404)
	}
	return o, err
}

// Older retained snapshots supply false only for flags introduced after their
// declared version. Missing or malformed current columns fail the operation read.
func operationFlagColumns(ctx context.Context, q EvidenceQuery) (string, string, error) {
	var version string
	if err := q.QueryRowContext(ctx, `SELECT value FROM metadata WHERE key='schema:review_execution'`).Scan(&version); err != nil {
		return "", "", err
	}
	const order = `CASE WHEN typeof(allow_out_of_order)='integer' AND allow_out_of_order IN (0,1) THEN allow_out_of_order END`
	const limit = `CASE WHEN typeof(override_file_limit)='integer' AND override_file_limit IN (0,1) THEN override_file_limit END`
	switch version {
	case "1", "2", "3", "4", "5", "6":
		return "0", "0", nil
	case "7":
		return order, "0", nil
	case "8", "9", "10", "11", "12", "13":
		return order, limit, nil
	default:
		return "", "", adjudicationStorageError()
	}
}

func (e *Engine) ReadOperation(ctx context.Context, scope core.Scope, id string) (Operation, error) {
	return e.readOperationProjection(ctx, scope, id, false)
}

// Evidence is optional response metadata, never written into the operation
// journal. Read both identities under one authorization and database snapshot.
func (e *Engine) readOperationProjection(ctx context.Context, scope core.Scope, id string, evidence bool, sourceDetails ...bool) (Operation, error) {
	if !identifier.MatchString(id) {
		return Operation{}, invalid()
	}
	var o Operation
	err := e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		o, err = readOperation(ctx, tx, scope.ProjectID, id)
		if err == nil && evidence {
			var facts operationEvidenceFacts
			facts, err = operationStatusEvidence(ctx, tx, o)
			o.EvidenceID = facts.ID
		}
		if err == nil && len(sourceDetails) > 0 && sourceDetails[0] {
			o.SourceRefusal, err = readSourceRefusal(ctx, tx, o)
			if o.SourceRefusal != nil && o.SourceRefusal.BaseRef != "" && (len(sourceDetails) < 2 || !sourceDetails[1]) {
				o.SourceRefusal = nil
			}
		}
		if err == nil && len(sourceDetails) > 2 && sourceDetails[2] {
			o.HostedQuery, err = readHostedQueryDiagnostic(ctx, tx, o)
		}
		if err == nil {
			o.Wait, err = e.operationWaitView(ctx, tx, o)
		}
		return err
	})
	return o, err
}
