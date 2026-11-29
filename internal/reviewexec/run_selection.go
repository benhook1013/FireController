package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

type RunRequest struct {
	Channel                       string `json:"channel"`
	ExpectedPullNumber            *int64 `json:"expected_pull_number,omitempty"`
	ExpectedConfigurationRevision *int64 `json:"expected_configuration_revision,omitempty"`
	origin                        string
}
type Run struct {
	ID                    string `json:"id"`
	ProjectID             string `json:"project_id"`
	ActorID               string `json:"actor_id"`
	WorkerID              string `json:"worker_id"`
	Channel               string `json:"channel"`
	ConfigurationRevision int64  `json:"configuration_revision"`
	PolicyRevision        int64  `json:"policy_revision"`
	CapabilityFingerprint string `json:"-"`
	ExpectedPullNumber    int64  `json:"expected_pull_number"`
	State                 string `json:"state"`
	Reason                string `json:"reason"`
	Revision              int64  `json:"revision"`
	OperationID           string `json:"operation_id,omitempty"`
	CreatedAt             string `json:"created_at"`
	UpdatedAt             string `json:"updated_at"`
}

const runColumns = `id,project_id,actor_id,worker_id,channel,configuration_revision,policy_revision,capability_fingerprint,expected_pull_number,state,reason,revision,COALESCE(operation_id,''),created_at,updated_at`

func validRunID(id string) bool    { return hostedObservationID(id, "review_selection_") }
func runPending(state string) bool { return state == "queued" || state == "selecting" }
func runUnavailable() error {
	return automaticProjectStateFailure("storage_unavailable", "Stored review selection is unavailable.", 500)
}
func validRun(r Run) bool {
	created, e1 := time.Parse(time.RFC3339Nano, r.CreatedAt)
	updated, e2 := time.Parse(time.RFC3339Nano, r.UpdatedAt)
	if !validRunID(r.ID) || !identifier.MatchString(r.ProjectID) || !identifier.MatchString(r.ActorID) || !identifier.MatchString(r.WorkerID) || !validChannel(r.Channel) || r.ConfigurationRevision < 1 || r.PolicyRevision < 1 || !hash.MatchString(r.CapabilityFingerprint) || r.ExpectedPullNumber < 0 || r.ExpectedPullNumber > 2147483647 || r.Revision < 1 || len(r.CreatedAt) > 64 || len(r.UpdatedAt) > 64 || e1 != nil || e2 != nil || created.IsZero() || updated.Before(created) {
		return false
	}
	switch r.State {
	case "queued", "selecting":
		return r.OperationID == "" && r.Reason == ""
	case "selected":
		return identifier.MatchString(r.OperationID) && r.Reason == ""
	case "held":
		return r.OperationID == "" && identifier.MatchString(r.Reason)
	case "empty":
		return r.OperationID == "" && r.Reason == "queue_complete"
	}
	return false
}

// A retained selection decode refusal is local to the positively scoped row.
type retainedSelectionStateError struct{ error }

func (e *retainedSelectionStateError) Unwrap() error { return e.error }

func readRun(ctx context.Context, q EvidenceQuery, project, id string) (Run, error) {
	var r Run
	err := scanRoundValues(q.QueryRowContext(ctx, `SELECT `+runColumns+` FROM review_selections WHERE project_id=? AND id=?`, project, id), &r.ID, &r.ProjectID, &r.ActorID, &r.WorkerID, &r.Channel, &r.ConfigurationRevision, &r.PolicyRevision, &r.CapabilityFingerprint, &r.ExpectedPullNumber, &r.State, &r.Reason, &r.Revision, &r.OperationID, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return r, core.Fail("not_found", "The review selection is unavailable in this project.", 404)
	}
	if automaticProjectRefused(err) {
		return Run{}, &retainedSelectionStateError{runUnavailable()}
	}
	if err != nil {
		return r, err
	}
	if !validRun(r) {
		return Run{}, &retainedSelectionStateError{runUnavailable()}
	}
	if r.State == "selected" {
		child, err := readOperation(ctx, q, r.ProjectID, r.OperationID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Run{}, runUnavailable()
			}
			var failure *core.Error
			if errors.As(err, &failure) && failure.Code == "not_found" {
				return Run{}, runUnavailable()
			}
			return Run{}, err
		}
		if child.ActorID != r.ActorID || child.WorkerID != r.WorkerID || child.Channel != r.Channel || child.ConfigurationRevision != r.ConfigurationRevision || child.PolicyRevision != r.PolicyRevision || child.CapabilityFingerprint != r.CapabilityFingerprint || r.ExpectedPullNumber != 0 && child.PullNumber != r.ExpectedPullNumber {
			return Run{}, &operationSelectionBindingStateError{runUnavailable()}
		}
	}
	return r, nil
}
func (e *Engine) ReadRun(ctx context.Context, scope core.Scope, id string) (Run, error) {
	if !validRunID(id) {
		return Run{}, invalid()
	}
	var r Run
	err := e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		r, err = readRun(ctx, tx, scope.ProjectID, id)
		return err
	})
	return r, err
}
func (e *Engine) EnqueueRun(ctx context.Context, scope core.Scope, key string, input RunRequest) (json.RawMessage, error) {
	if !validChannel(input.Channel) || !identifier.MatchString(scope.WorkerID) || input.ExpectedPullNumber != nil && (*input.ExpectedPullNumber < 1 || *input.ExpectedPullNumber > 2147483647) || input.ExpectedConfigurationRevision != nil && (*input.ExpectedConfigurationRevision < 1 || *input.ExpectedConfigurationRevision == math.MaxInt64) {
		return nil, invalid()
	}
	if input.ExpectedPullNumber != nil {
		v := *input.ExpectedPullNumber
		input.ExpectedPullNumber = &v
	}
	if input.ExpectedConfigurationRevision != nil {
		v := *input.ExpectedConfigurationRevision
		input.ExpectedConfigurationRevision = &v
	}
	input.origin = selectionOriginExplicit
	out, err := e.store.Mutate(ctx, scope, core.Mutation{Operation: "reviews.run", Target: "channel-selection", Key: key, Request: input}, func(ctx context.Context, tx *sql.Tx) (any, error) {
		return e.enqueueRunTx(ctx, tx, scope, input)
	})
	if err == nil {
		select {
		case e.runWake <- struct{}{}:
		default:
		}
	}
	return out, err
}

// enqueueRunTx is shared by explicit requests and the reauthorized automatic coordinator.
func (e *Engine) enqueueRunTx(ctx context.Context, tx *sql.Tx, scope core.Scope, input RunRequest) (Receipt, error) {
	c, revision, err := readConfiguration(ctx, tx, scope.ProjectID)
	if err != nil {
		return Receipt{}, err
	}
	if input.ExpectedConfigurationRevision != nil && *input.ExpectedConfigurationRevision != revision {
		return Receipt{}, configurationRevisionConflict(revision)
	}
	if c.Paused {
		return Receipt{}, core.Fail("reviews_paused", "Review execution is paused for this project.", 409)
	}
	if !slices.Contains(c.Channels, input.Channel) {
		return Receipt{}, core.Fail("review_not_configured", "The selected PR or channel is not configured.", 409)
	}
	if e.validateConfiguration(c) != nil {
		return Receipt{}, core.Fail("capability_unavailable", "The configured review capability is unavailable.", 409)
	}
	policy, err := readPolicy(ctx, tx, scope.ProjectID)
	if err != nil {
		return Receipt{}, err
	}
	if slices.Contains(policy.Policy.PausedChannels, input.Channel) {
		return Receipt{}, core.Fail("reviews_paused", "Review execution is paused for this channel.", 409)
	}
	if policy.Revision < 1 {
		return Receipt{}, core.Fail("reviews_policy_unconfigured", "Configure project review requirements before selecting a review.", 409)
	}
	var pendingID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM review_selections WHERE project_id=? AND channel=? AND state IN ('queued','selecting')`, scope.ProjectID, input.Channel).Scan(&pendingID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Receipt{}, err
	}
	if err == nil {
		pending, err := readRun(ctx, tx, scope.ProjectID, pendingID)
		if err != nil {
			return Receipt{}, err
		}
		return Receipt{}, &core.Error{Code: "review_busy", Status: 409,
			Message: "A selection in this channel is already pending. This start was not accepted; read the existing selection with reviews run-read --selection-id " + pending.ID + " (MCP review_selection_read).",
			Details: map[string]string{"selection_id": pending.ID, "channel": pending.Channel, "state": pending.State}}
	}
	var total, local int64
	if err = tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(project_id=?),0) FROM review_selections WHERE state IN ('queued','selecting')`, scope.ProjectID).Scan(&total, &local); err != nil {
		return Receipt{}, err
	}
	if local >= 32 || total >= 256 {
		return Receipt{}, core.Fail("overloaded", "Review selection capacity is occupied.", 503)
	}
	expected := int64(0)
	if input.ExpectedPullNumber != nil {
		expected = *input.ExpectedPullNumber
	}
	id, at := core.NewID("review_selection"), stamp()
	_, err = tx.ExecContext(ctx, `INSERT INTO review_selections(id,project_id,actor_id,worker_id,channel,configuration_revision,policy_revision,capability_fingerprint,expected_pull_number,state,reason,revision,operation_id,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,'queued','',1,NULL,?,?)`, id, scope.ProjectID, scope.PrincipalID, scope.WorkerID, input.Channel, revision, policy.Revision, e.capabilities[c.CapabilityID].Fingerprint, expected, at, at)
	if err != nil {
		return Receipt{}, err
	}
	if err = core.AppendEvent(ctx, tx, scope, "review.selection_requested", id, 1, selectionRequestedEvent{Channel: input.Channel, Origin: input.origin, WorkerID: scope.WorkerID}); err != nil {
		return Receipt{}, err
	}
	return Receipt{ID: id, State: "queued", Revision: 1}, nil
}

func (e *Engine) runBinding(ctx context.Context, tx *sql.Tx, r Run) (Configuration, int64, string, error) {
	if err := e.requireAutomaticRun(ctx, tx, r); err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Status == 403 {
			return Configuration{}, 0, "automation_authorization_changed", nil
		}
		return Configuration{}, 0, "", err
	}
	if reason, err := automaticSourceRecoveryFence(ctx, tx, r); err != nil || reason != "" {
		return Configuration{}, 0, reason, err
	}
	c, revision, err := readConfiguration(ctx, tx, r.ProjectID)
	if err != nil {
		return c, 0, "", err
	}
	if revision != r.ConfigurationRevision || c.Paused || !slices.Contains(c.Channels, r.Channel) || e.validateConfiguration(c) != nil || e.capabilities[c.CapabilityID].Fingerprint != r.CapabilityFingerprint {
		return c, 0, "configuration_changed", nil
	}
	allowed, err := actorAllowed(ctx, tx, r.ProjectID, r.ActorID, r.WorkerID)
	if err != nil {
		return c, 0, "", err
	}
	if !allowed {
		return c, 0, "authorization_changed", nil
	}
	policy, err := readPolicy(ctx, tx, r.ProjectID)
	if err != nil {
		return c, 0, "", err
	}
	if policy.Revision != r.PolicyRevision || slices.Contains(policy.Policy.PausedChannels, r.Channel) {
		return c, 0, "policy_changed", nil
	}
	var repository int64
	if err = tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, r.ProjectID).Scan(&repository); err != nil {
		return c, 0, "", err
	}
	if repository < 1 {
		return c, 0, "repository_changed", nil
	}
	var busy bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations o
 WHERE o.project_id=? AND o.channel=? AND o.state IN ('queued','preparing','posting','active','uncertain')
 AND NOT (o.channel='hosted' AND o.state='queued' AND EXISTS(SELECT 1 FROM review_pull_scheduling p
   WHERE p.project_id=o.project_id AND p.pull_number=o.pull_number AND typeof(p.paused)='integer' AND p.paused=1)))`, r.ProjectID, r.Channel).Scan(&busy); err != nil {
		return c, 0, "", err
	}
	attribution, err := automaticSelectionBinding(ctx, tx, r)
	if err != nil {
		return c, 0, "", err
	}
	if attribution.revision != 0 {
		// The prefix planner owns queued candidacy, including exact local
		// pause refusals. Executing or uncertain requests fence the lane.
		if busy {
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE project_id=? AND channel=? AND state IN ('preparing','posting','active','uncertain'))`, r.ProjectID, r.Channel).Scan(&busy); err != nil {
				return c, 0, "", err
			}
		}
	} else if r.Channel == "hosted" {
		// Explicit Hosted selections require proved pause authority before
		// yielding an existing queued operation.
		unproved, err := unprovedQueuedHostedPause(ctx, tx, r.ProjectID)
		if err != nil {
			return c, 0, "", err
		}
		if busy && !unproved {
			busy, err = e.explicitHostedLaneBusy(ctx, tx, r.ProjectID)
			if err != nil {
				return c, 0, "", err
			}
		}
		busy = busy || unproved
	}
	if busy {
		return c, repository, "review_inflight", nil
	}
	return c, repository, "", nil
}
func updateRun(ctx context.Context, tx *sql.Tx, r Run, state, reason, operation string) error {
	return updateRunAt(ctx, tx, r, state, reason, operation, time.Now())
}
func updateRunAt(ctx context.Context, tx *sql.Tx, r Run, state, reason, operation string, now time.Time) error {
	if r.Revision == math.MaxInt64 {
		return runUnavailable()
	}
	old, _ := time.Parse(time.RFC3339Nano, r.UpdatedAt)
	if now.Before(old) {
		now = old
	}
	at := now.UTC().Format(time.RFC3339Nano)
	var link any
	if operation != "" {
		link = operation
	}
	res, err := tx.ExecContext(ctx, `UPDATE review_selections SET state=?,reason=?,operation_id=?,revision=revision+1,updated_at=? WHERE project_id=? AND id=? AND revision=? AND state=?`, state, reason, link, at, r.ProjectID, r.ID, r.Revision, r.State)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return conflict()
	}
	return core.AppendEvent(ctx, tx, core.Scope{ProjectID: r.ProjectID, PrincipalID: r.ActorID, WorkerID: r.WorkerID}, "review.selection_updated", r.ID, r.Revision+1, map[string]any{"state": state, "reason": reason})
}

// RecoverReviewRuns resets only read-only unfinished selection. Linked native
// actions are terminal selection rows and are never reselected or duplicated.
func (e *Engine) RecoverReviewRuns(ctx context.Context) error {
	var changed []string
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT project_id,id,`+selectionClaimRevision+` FROM review_selections WHERE state='selecting' ORDER BY id LIMIT 257`)
		if err != nil {
			return err
		}
		type key struct {
			p, id    any
			revision int64
		}
		var keys []key
		for rows.Next() {
			var k key
			if err = rows.Scan(&k.p, &k.id, &k.revision); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, k)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(keys) > 256 {
			return runUnavailable()
		}
		for _, k := range keys {
			project, projectOK := k.p.(string)
			id, idOK := k.id.(string)
			if !projectOK || !idOK {
				if _, err := quarantineNativeSelection(ctx, tx, k.p, k.id, "selecting", k.revision); err != nil && !selectionCustodyUnproved(err) {
					return err
				}
				continue
			}
			r, err := readRun(ctx, tx, project, id)
			if automaticProjectRefused(err) || err == nil && r.Revision == math.MaxInt64 {
				didChange, err := quarantineSelection(ctx, tx, Run{ProjectID: project, ID: id, State: "selecting", Revision: k.revision})
				if selectionCustodyUnproved(err) {
					// Only the pre-write row-local refusal is isolated. Keep
					// the original link intact and recover other rows.
					continue
				}
				if err != nil {
					return err
				}
				if didChange {
					changed = append(changed, id)
				}
				continue
			}
			if err != nil {
				return err
			}
			state, reason := "queued", ""
			if _, err := automaticSelectionBinding(ctx, tx, r); automaticProjectRefused(err) {
				state = "held"
				var holdErr error
				reason, holdErr = selectionLocalHoldReason(ctx, tx, r)
				if holdErr != nil {
					return holdErr
				}
			} else if err != nil {
				return err
			}
			if err = updateRun(ctx, tx, r, state, reason, ""); err != nil {
				return err
			}
			changed = append(changed, r.ID)
		}
		return nil
	})
	if err == nil {
		for _, id := range changed {
			e.notifyOperation(id)
		}
	}
	return err
}

// WaitRun shares the finite operation-wait subscription capacity; every read
// reauthorizes, and cancellation detaches without canceling accepted work.
func (e *Engine) WaitRun(ctx context.Context, scope core.Scope, id string, seconds int) (Run, bool, error) {
	if ctx == nil || !validRunID(id) || !identifier.MatchString(scope.PrincipalID) || seconds < 0 || seconds > 900 {
		return Run{}, false, invalid()
	}
	ctx, cleanupWait := e.resultWaitContext(ctx)
	defer cleanupWait()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	read := func() (Run, error) {
		var r Run
		err := core.RetryReadAdmission(ctx, deadline, func(readCtx context.Context) error {
			var readErr error
			r, readErr = e.ReadRun(readCtx, scope, id)
			return readErr
		})
		if ctx.Err() != nil {
			return Run{}, resultWaitCanceled(ctx, "The accepted selection wait was canceled; its request is retained.")
		}
		return r, err
	}
	if seconds == 0 {
		r, err := read()
		return r, err == nil && !runPending(r.State), err
	}
	waiter := &operationWaiter{principal: scope.PrincipalID, changed: make(chan struct{}, 1)}
	e.operationMu.Lock()
	if e.operationWaiterCount >= 256 || e.operationWaiterPrincipals[waiter.principal] >= 8 {
		e.operationMu.Unlock()
		return Run{}, false, &core.Error{Code: "overloaded", Message: "Too many review result waits are open; read the retained selection.", Status: 503, Details: map[string]string{"reason": "operation_wait_capacity"}}
	}
	if e.operationWaiters == nil {
		e.operationWaiters = map[string]map[*operationWaiter]struct{}{}
		e.operationWaiterPrincipals = map[string]int{}
	}
	if e.operationWaiters[id] == nil {
		e.operationWaiters[id] = map[*operationWaiter]struct{}{}
	}
	e.operationWaiters[id][waiter] = struct{}{}
	e.operationWaiterCount++
	e.operationWaiterPrincipals[waiter.principal]++
	e.operationMu.Unlock()
	defer func() {
		e.operationMu.Lock()
		defer e.operationMu.Unlock()
		delete(e.operationWaiters[id], waiter)
		if len(e.operationWaiters[id]) == 0 {
			delete(e.operationWaiters, id)
		}
		e.operationWaiterCount--
		e.operationWaiterPrincipals[waiter.principal]--
		if e.operationWaiterPrincipals[waiter.principal] == 0 {
			delete(e.operationWaiterPrincipals, waiter.principal)
		}
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		r, err := read()
		if err != nil {
			return Run{}, false, err
		}
		if !runPending(r.State) {
			return r, true, nil
		}
		select {
		case <-ctx.Done():
			return Run{}, false, resultWaitCanceled(ctx, "The accepted selection wait was canceled; its request is retained.")
		case <-timer.C:
			r, err = read()
			return r, err == nil && !runPending(r.State), err
		case <-waiter.changed:
		}
	}
}

// AbandonReviewRuns participates in the offline provider-release transaction;
// historical actor provenance remains valid even after restore revocation.
func AbandonReviewRuns(ctx context.Context, tx *sql.Tx, at time.Time) (int64, error) {
	if ctx == nil || tx == nil || at.IsZero() {
		return 0, runUnavailable()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	present, err := restoredDomain(ctx, tx, "review_selection", "review_selections", "1", "2")
	if err != nil || !present {
		return 0, err
	}
	if at.IsZero() {
		return 0, runUnavailable()
	}
	if err = ValidateSelectionSnapshot(ctx, tx); err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT project_id,id FROM review_selections WHERE state IN ('queued','selecting') ORDER BY id LIMIT 10001`)
	if err != nil {
		return 0, err
	}
	type key struct{ project, id string }
	var selected []key
	for rows.Next() {
		var k key
		if err = rows.Scan(&k.project, &k.id); err != nil {
			rows.Close()
			return 0, err
		}
		selected = append(selected, k)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	if len(selected) > 10000 {
		return 0, runUnavailable()
	}
	for _, k := range selected {
		r, err := readRun(ctx, tx, k.project, k.id)
		if err != nil {
			return 0, err
		}
		if err = updateRunAt(ctx, tx, r, "held", "restore_abandoned", "", at); err != nil {
			return 0, err
		}
	}
	return int64(len(selected)), nil
}

// A definitively unauthorized automatic intent has not acquired this lane
// while it remains queued with no retained attempts. Its own immutable child
// still exists for same-pull duplicate suppression; this only releases the
// unrelated explicit Hosted lane fence.
func (e *Engine) explicitHostedLaneBusy(ctx context.Context, tx *sql.Tx, project string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT o.id,o.state,EXISTS(SELECT 1 FROM review_execution_attempts a WHERE a.operation_id=o.id),
		EXISTS(SELECT 1 FROM review_selections s WHERE s.operation_id=o.id AND s.project_id=o.project_id)
		FROM review_operations o WHERE o.project_id=? AND o.channel='hosted' AND o.state IN ('queued','preparing','posting','active','uncertain')
		AND NOT (o.state='queued' AND EXISTS(SELECT 1 FROM review_pull_scheduling p
		 WHERE p.project_id=o.project_id AND p.pull_number=o.pull_number AND typeof(p.paused)='integer' AND p.paused=1))
		ORDER BY o.id LIMIT 101`, project)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var intents []string
	for rows.Next() {
		var id, state string
		var attempted, linked bool
		if err := rows.Scan(&id, &state, &attempted, &linked); err != nil {
			return false, err
		}
		if state != "queued" || attempted || !linked || len(intents) == 100 {
			return true, nil
		}
		intents = append(intents, id)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, id := range intents {
		o, err := readOperationIdentity(ctx, tx, project, id)
		if err != nil {
			return false, err
		}
		err = e.requireAutomaticOperation(ctx, tx, o)
		var refusal *core.Error
		if errors.As(err, &refusal) && refusal.Code == "automation_authorization_changed" {
			continue
		}
		return err == nil, err
	}
	return false, nil
}

func unprovedQueuedHostedPause(ctx context.Context, tx *sql.Tx, project string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT pull_number FROM review_operations
	 WHERE project_id=? AND channel='hosted' AND state='queued' ORDER BY pull_number LIMIT 101`, project)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var pulls []int64
	for rows.Next() {
		var pull int64
		if err := rows.Scan(&pull); err != nil {
			return false, err
		}
		pulls = append(pulls, pull)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(pulls) > 100 {
		return true, nil
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, pull := range pulls {
		_, err := readPullScheduling(ctx, tx, project, pull)
		if err != nil {
			var invalid *pullSchedulingStateError
			if errors.As(err, &invalid) {
				return true, nil
			}
			return false, err
		}
	}
	return false, nil
}

// A corrupt revision is an opaque retained value, never an arithmetic operand.
const selectionClaimRevision = `CASE WHEN typeof(revision)='integer' AND revision BETWEEN 1 AND 9223372036854775806 THEN revision ELSE 0 END`

// Quarantine only the observed pending row. Never reinterpret a retained
// live child as an explicit operation after removing its selection binding.
func quarantineSelection(ctx context.Context, tx *sql.Tx, expected Run) (bool, error) {
	return quarantineNativeSelection(ctx, tx, expected.ProjectID, expected.ID, expected.State, expected.Revision)
}

// Unproved custody is classified only before any selection writes. It may
// isolate a startup rebuild row, never a failed query or post-write error.
type unprovedSelectionCustodyError struct{ error }

func (e *unprovedSelectionCustodyError) Unwrap() error { return e.error }
func selectionCustodyUnproved(err error) bool {
	var refusal *unprovedSelectionCustodyError
	return errors.As(err, &refusal)
}
func quarantineNativeSelection(ctx context.Context, tx *sql.Tx, project, id any, state string, revision int64) (bool, error) {
	if state != "queued" && state != "selecting" {
		return false, nil
	}
	const observed = ` WHERE project_id=? AND id=? AND state=? AND ` + selectionClaimRevision + `=?`
	var originalLink, originalRevision any
	err := tx.QueryRowContext(ctx, `SELECT operation_id,revision FROM review_selections`+observed, project, id, state, revision).Scan(&originalLink, &originalRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if retained, ok := originalRevision.(int64); originalLink == nil && ok && retained < 1 {
		return false, &unprovedSelectionCustodyError{runUnavailable()}
	}
	linkGuard := ` AND operation_id IS NULL`
	holdReason := "local_read_unavailable"
	args := []any{project, id, state, revision}
	if originalLink != nil {
		// Preserve only positively typed same-project custody. A missing
		// child is valid diagnostic history; it cannot support a settled
		// automatic binding or confer operation authority.
		pid, projectOK := project.(string)
		sid, selectionOK := id.(string)
		op, linkOK := originalLink.(string)
		native, revisionOK := originalRevision.(int64)
		if !projectOK || !identifier.MatchString(pid) || !selectionOK || !validRunID(sid) ||
			!linkOK || !identifier.MatchString(op) || !revisionOK || native < 1 {
			return false, &unprovedSelectionCustodyError{runUnavailable()}
		}
		// A retained child must still match the original immutable binding.
		// Refuse foreign or inconsistent provenance rather than moving that
		// record into a project where an unrelated operation could be held.
		var inconsistent bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		  SELECT 1 FROM review_selections s
		  WHERE s.id=? AND s.project_id=? AND typeof(s.actor_id)<>'text'
		  UNION ALL
		  SELECT 1 FROM review_selections s JOIN review_operations o ON o.id=s.operation_id
		  WHERE s.id=? AND s.project_id=? AND
		    (typeof(o.actor_id)<>'text' OR
             o.project_id<>s.project_id OR o.actor_id<>s.actor_id OR o.worker_id<>s.worker_id OR
		     o.channel<>s.channel OR o.configuration_revision<>s.configuration_revision OR
		     o.policy_revision<>s.policy_revision OR o.capability_fingerprint<>s.capability_fingerprint OR
		     (s.expected_pull_number<>0 AND o.pull_number<>s.expected_pull_number))
		  UNION ALL
		  SELECT 1 FROM review_selections s JOIN review_automatic_selections a ON a.selection_id=s.id
		  LEFT JOIN review_operations o ON o.id=s.operation_id WHERE s.id=? AND s.project_id=? AND
		    (a.project_id<>s.project_id OR a.actor_id<>s.actor_id OR a.worker_id<>s.worker_id OR
		     typeof(a.pull_number)<>'integer' OR a.pull_number<0 OR a.pull_number>2147483647 OR
		     (a.pull_number<>0 AND (o.id IS NULL OR o.pull_number<>a.pull_number)) OR
		     (a.pull_number=0 AND a.pull_basis_sha256<>''))
		)`, sid, pid, sid, pid, sid, pid).Scan(&inconsistent); err != nil {
			return false, err
		}
		if inconsistent {
			return false, &unprovedSelectionCustodyError{runUnavailable()}
		}
		direct, err := directOperationConflictsWithSelectionCustody(ctx, tx, pid, op)
		if err != nil {
			return false, err
		}
		if direct {
			return false, &unprovedSelectionCustodyError{runUnavailable()}
		}

		// A conflicting retained diagnostic cannot prove this row's custody.
		// Detect only these known keys before writing, so recovery can isolate
		// this row without treating a database failure as a local refusal.
		var conflict bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_selection_quarantine
		  WHERE selection_id=? OR (project_id=? AND original_operation_id=?))`, sid, pid, op).Scan(&conflict); err != nil {
			return false, err
		}
		if conflict {
			return false, &unprovedSelectionCustodyError{runUnavailable()}
		}
		// Preserve the observed exact link without copying child or credential
		// state. The outer transaction rolls this back if the hold fails.
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_selection_quarantine
		  (selection_id,project_id,original_operation_id,original_state,observed_revision) VALUES(?,?,?,?,?)`, sid, pid, op, state, native); err != nil {
			return false, err
		}
		holdReason = "linked_selection_quarantined"
		linkGuard = ` AND operation_id=?`
		args = append(args, op)
	}
	result, err := tx.ExecContext(ctx, `UPDATE review_selections SET state='held',reason=?,operation_id=NULL,
	  revision=CASE WHEN typeof(revision)='integer' AND revision BETWEEN 1 AND 9223372036854775806 THEN revision+1 ELSE revision END`+observed+linkGuard, append([]any{holdReason}, args...)...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 && originalLink != nil {
		return false, runUnavailable()
	}
	return n == 1, err
}
