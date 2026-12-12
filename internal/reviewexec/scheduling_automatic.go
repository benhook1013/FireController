package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	stdhash "hash"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

var errAutomaticParentCycle = errors.New("automatic scheduling retained parent cycle")

// Tag only validated project-local retained-data refusals. Public status codes
// deliberately remain unchanged; storage_unavailable alone is not a safe reason
// to suppress a failed query, transaction, or shared storage operation.
type automaticProjectStateError struct{ error }

func (e *automaticProjectStateError) Unwrap() error { return e.error }

func automaticProjectStateFailure(code, message string, status int) error {
	return &automaticProjectStateError{core.Fail(code, message, status)}
}

func automaticProjectRefused(err error) bool {
	var local *automaticProjectStateError
	return errors.As(err, &local)
}

func automaticDenied() error {
	return core.Fail("automation_authorization_changed", "Automatic review scheduling is disabled or its original authorizer is no longer authorized.", 403)
}
func (e *Engine) requireAutomaticRun(ctx context.Context, tx *sql.Tx, r Run) error {
	var retainedRevision any
	var actor, worker, credential string
	err := tx.QueryRowContext(ctx, `SELECT scheduling_revision,actor_id,worker_id,credential_id FROM review_automatic_selections WHERE project_id=? AND selection_id=?`, r.ProjectID, r.ID).Scan(&retainedRevision, &actor, &worker, &credential)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Preserve query failures while classifying malformed retained SQLite values.
	revision, validRevision := retainedRevision.(int64)
	if !validRevision || revision < 1 {
		return &automaticProjectStateError{schedulingUnavailable()}
	}
	s, err := readScheduling(ctx, tx, r.ProjectID)
	if err != nil {
		return err
	}
	if revision > s.Revision || !automaticChannelEnabled(s, r.Channel) || r.ActorID != actor || r.WorkerID != worker || !validChannel(r.Channel) {
		return automaticDenied()
	}
	if s.actor != actor || s.AuthorizingWorkerID != worker || s.credential != credential {
		continuous, err := retainedAutomaticAuthorization(ctx, tx, r, revision, actor, s)
		if err != nil {
			return err
		}
		if !continuous {
			return automaticDenied()
		}
	} else if revision != s.Revision {
		continuous, err := automaticChannelContinuous(ctx, tx, r, revision, actor, s)
		if err != nil {
			return err
		}
		if !continuous {
			return automaticDenied()
		}
	}
	_, err = e.store.ProjectAutomationScope(ctx, tx, r.ProjectID, actor, worker, credential)
	var failure *core.Error
	if errors.As(err, &failure) && failure.Status >= 400 && failure.Status < 500 {
		return automaticDenied()
	}
	if err != nil {
		return err
	}
	c, err := continuationForSelection(ctx, tx, r.ProjectID, r.ID)
	if err != nil || c == nil {
		return err
	}
	return e.validateHostedContinuation(ctx, tx, c)
}
func automaticOperationSelection(ctx context.Context, tx *sql.Tx, o Operation) (string, error) {
	lineage, lineageErr := readIntentLineage(ctx, tx, o.ProjectID, o.ID)
	if lineageErr != nil {
		return "", lineageErr
	}
	if lineage != nil {
		o.ID = lineage.RootOperationID
	}
	var selection string
	err := tx.QueryRowContext(ctx, `SELECT s.id FROM review_selections s JOIN review_automatic_selections a ON a.selection_id=s.id AND a.project_id=s.project_id WHERE s.project_id=? AND s.operation_id=?`, o.ProjectID, o.ID).Scan(&selection)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return selection, err
}

func (e *Engine) requireAutomaticOperation(ctx context.Context, tx *sql.Tx, o Operation) error {
	selection, err := automaticOperationSelection(ctx, tx, o)
	if err != nil || selection == "" {
		return err
	}
	r, err := readRun(ctx, tx, o.ProjectID, selection)
	if err != nil {
		return err
	}
	originalID := o.ID
	lineage, lineageErr := readIntentLineage(ctx, tx, o.ProjectID, o.ID)
	if lineageErr != nil {
		return lineageErr
	}
	if lineage != nil {
		originalID = lineage.RootOperationID
	}
	if r.OperationID != originalID || r.ActorID != o.ActorID || r.WorkerID != o.WorkerID || r.Channel != o.Channel {
		return &automaticProjectStateError{schedulingUnavailable()}
	}
	if err := e.requireAutomaticRun(ctx, tx, r); err != nil {
		return err
	}
	c, err := continuationForSelection(ctx, tx, r.ProjectID, r.ID)
	if err != nil || c == nil {
		return err
	}
	if c.Child != o.ID {
		return sourceHold("hosted_continuation_changed")
	}
	if o.AttemptID != "" {
		a, err := readAttempt(ctx, tx, o.ProjectID, o.AttemptID)
		if err != nil {
			return err
		}
		if a.Anchor != nil && !hostedAllowanceSameSource(c.Anchor, *a.Anchor) {
			return sourceHold("source_changed")
		}
	}
	return nil
}

// These are physical reads only. The per-PR intent digest frames their rows with
// stable fact labels (automaticBasisFacts), so query wording, join order and
// index hints can change without changing any retained digest.
const automaticCurrentRunsBasisQuery = `SELECT v.id,v.channel,v.head_sha,v.complete,v.finalized,v.found,v.accepted,v.routed,v.fixed FROM review_current_runs c CROSS JOIN review_run_memberships m ON m.project_id=c.project_id AND m.id=c.id AND m.start_revision=c.start_revision CROSS JOIN review_run_versions v ON v.project_id=m.project_id AND v.id=m.id AND v.version_revision=m.version_revision WHERE c.project_id=? AND c.pull_number=? AND v.channel='hosted' AND v.outcome='completed' ORDER BY v.id LIMIT 10001`
const automaticCurrentFindingsBasisQuery = `SELECT f.run_id,f.source_finding_id,f.disposition,f.fix_sha,f.proof_note,f.route_json FROM review_current_runs c CROSS JOIN review_run_memberships m ON m.project_id=c.project_id AND m.id=c.id AND m.start_revision=c.start_revision CROSS JOIN review_finding_versions f ON f.project_id=m.project_id AND f.run_id=m.id AND f.run_version_revision=m.version_revision WHERE c.project_id=? AND c.pull_number=? ORDER BY f.run_id,f.position LIMIT 10001`
const automaticAdjudicationBasisQuery = `SELECT a.evidence_id,a.revision FROM review_operations o CROSS JOIN review_execution_evidence e ON e.operation_id=o.id AND e.project_id=o.project_id CROSS JOIN review_adjudication_state a ON a.evidence_id=e.id AND a.project_id=e.project_id WHERE o.project_id=? AND o.pull_number=? AND (o.channel='hosted' OR json_array_length(json_extract(e.body_json,'$.capture.review.Findings'))>0) ORDER BY a.evidence_id LIMIT 10001`

// automaticIntentDigestVersion frames every per-PR intent digest. Change it only
// when the set or meaning of digested facts changes: every retained digest then
// stops matching and each queued PR with open rounds becomes a new intent.
const automaticIntentDigestVersion = "fc.automatic-intent-digest/v3"

type automaticBasisFact struct {
	label string
	query string
	args  []any
}

// automaticBasisFacts lists the semantic facts behind one PR/channel intent.
// Labels, not SQL text, identify each fact in the digest.
func automaticBasisFacts(project string, pull int64, channel string, basisRevision int64, hasWorkspace bool) []automaticBasisFact {
	lane := func(query string) string { return strings.ReplaceAll(query, "'hosted'", "'"+channel+"'") }
	facts := []automaticBasisFact{
		// The channel's semantic basis revision replaces the shared scheduling
		// revision, so changing only the other channel does not recreate an intent.
		{"scheduling", `SELECT ?,automatic_` + channel + ` FROM review_scheduling WHERE project_id=?`, []any{basisRevision, project}},
		{"execution_config_revision", `SELECT revision FROM review_execution_config WHERE project_id=? ORDER BY revision DESC LIMIT 1`, []any{project}},
		{"policy_config_revision", `SELECT revision FROM review_policy_config WHERE project_id=? ORDER BY revision DESC LIMIT 1`, []any{project}},
		{"pull_scheduling", `SELECT revision,paused,reason FROM review_pull_scheduling WHERE project_id=? AND pull_number=?`, []any{project, pull}},
		{"round_control", `SELECT epoch,grant_revision,closed,minimum,maximum,maximum_unbounded,used,dry,tapered FROM review_round_controls WHERE project_id=? AND pull_number=? AND channel=?`, []any{project, pull, channel}},
		{"adjudication", lane(automaticAdjudicationBasisQuery), []any{project, pull}},
		{"finding_routes", `SELECT id,revision,state,disposition,has_fix FROM review_finding_routes WHERE project_id=? AND (source_pull_number=? OR target_pull_number=?) ORDER BY id LIMIT 10001`, []any{project, pull, pull}},
		{"adoption_obligations", `SELECT o.id,o.revision,o.status FROM review_adoption_targets t JOIN review_adoption_obligations o ON o.id=t.obligation_id AND o.project_id=t.project_id WHERE t.project_id=? AND t.pull_number=? ORDER BY o.id LIMIT 10001`, []any{project, pull}},
	}
	if hasWorkspace {
		facts = append(facts,
			automaticBasisFact{"current_pull", `SELECT p.state,p.head_sha,p.base_ref,p.base_sha,json_extract(p.metadata_json,'$.is_draft') FROM review_current_pulls c JOIN review_pull_memberships m ON m.project_id=c.project_id AND m.number=c.number AND m.start_revision=c.start_revision JOIN review_pull_versions p ON p.project_id=m.project_id AND p.number=m.number AND p.version_revision=m.version_revision WHERE c.project_id=? AND c.number=?`, []any{project, pull}},
			automaticBasisFact{"current_runs", lane(automaticCurrentRunsBasisQuery), []any{project, pull}},
			automaticBasisFact{"current_findings", automaticCurrentFindingsBasisQuery, []any{project, pull}},
		)
	}
	return facts
}

// The semantic digest excludes projection revisions, observation timestamps,
// attempt states and selection/operation transitions. Failed/cancelled requests
// therefore cannot create their own next automatic request. Only original source
// facts and deliberate controls, completed results and finding work change it.
func automaticPullBasis(ctx context.Context, tx *sql.Tx, project string, pull int64) (string, error) {
	return automaticPullBasisChannel(ctx, tx, project, pull, "hosted")
}

func automaticChannelBasisRevision(ctx context.Context, tx *sql.Tx, project, channel string) (int64, error) {
	s, err := readScheduling(ctx, tx, project)
	if err != nil {
		return 0, err
	}
	hostedRevision, cliRevision, err := schedulingBasisRevisions(ctx, tx, s)
	if channel == "cli" {
		return cliRevision, err
	}
	return hostedRevision, err
}

func automaticPullBasisChannel(ctx context.Context, tx *sql.Tx, project string, pull int64, channel string) (string, error) {
	revision, err := automaticChannelBasisRevision(ctx, tx, project, channel)
	if err != nil {
		return "", err
	}
	return automaticPullBasisAtRevision(ctx, tx, project, pull, channel, revision)
}

func automaticPullBasisAtRevision(ctx context.Context, tx *sql.Tx, project string, pull int64, channel string, basisRevision int64) (string, error) {
	if !validChannel(channel) {
		return "", invalid()
	}
	var hasWorkspace bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='review_current_pulls' AND type='table')`).Scan(&hasWorkspace); err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(automaticIntentDigestVersion))
	h.Write([]byte{0})
	// Retained intents are matched by PR and digest only, so the channel itself
	// must separate Hosted and CLI digests.
	h.Write([]byte("channel\x00" + channel))
	h.Write([]byte{0})
	for _, fact := range automaticBasisFacts(project, pull, channel, basisRevision, hasWorkspace) {
		if err := appendAutomaticBasisFact(ctx, tx, h, fact); err != nil {
			return "", err
		}
	}
	dependencies, err := automaticDependenciesChannel(ctx, tx, project, pull, channel)
	if err != nil {
		return "", err
	}
	h.Write([]byte("dependencies"))
	h.Write([]byte{0})
	h.Write([]byte(encoded(dependencies)))
	return hex.EncodeToString(h.Sum(nil)), nil
}

func appendAutomaticBasisFact(ctx context.Context, tx *sql.Tx, h stdhash.Hash, fact automaticBasisFact) error {
	h.Write([]byte(fact.label))
	h.Write([]byte{0})
	rows, err := tx.QueryContext(ctx, fact.query, fact.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	count := 0
	for rows.Next() {
		count++
		if count > 10000 {
			slog.WarnContext(ctx, "Automatic review planning exceeded a per-PR fact budget", "fact", fact.label, "limit", 10000)
			return automaticProjectStateFailure("overloaded", "Automatic scheduling needs a narrower retained review scope.", 503)
		}
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err = rows.Scan(ptrs...); err != nil {
			return err
		}
		for i, v := range values {
			if b, ok := v.([]byte); ok {
				values[i] = string(b)
			}
		}
		b, err := json.Marshal(values)
		if err != nil {
			return err
		}
		h.Write(b)
		h.Write([]byte{'\n'})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	// Terminate the fact so rows cannot drift into the next label.
	h.Write([]byte{0})
	return rows.Close()
}

// Only a source-owned retained parent chain supplies dependency identity.
// These local facts can make a distinct intent eligible; they never substitute
// for the selection worker's fresh source or final predecessor guard.
func automaticDependencies(ctx context.Context, tx *sql.Tx, project string, pull int64) ([]any, error) {
	return automaticDependenciesChannel(ctx, tx, project, pull, "hosted")
}

func automaticDependenciesChannel(ctx context.Context, tx *sql.Tx, project string, pull int64, channel string) ([]any, error) {
	out := []any{}
	frame, found, err := automaticDependencyFrame(ctx, tx, project, channel)
	if err != nil || !found {
		return out, err
	}
	byNumber := make(map[int64]frontPull, len(frame.prefix))
	for _, p := range frame.prefix {
		byNumber[p.Number] = p
	}
	current, found := byNumber[pull]
	if !found {
		return out, nil
	}
	seen := map[int64]bool{pull: true}
	for parent := current.ParentPullNumber; parent != 0; {
		if seen[parent] {
			return nil, errors.Join(errAutomaticParentCycle, schedulingUnavailable())
		}
		seen[parent] = true
		p, exists := byNumber[parent]
		if !exists {
			out = append(out, []any{parent, "source_prefix_incomplete"})
			break
		}
		// Only the ancestor's source identity belongs in a child's intent.
		// Its review progress, rounds, obligations and routes change with every
		// parent review and must not re-trigger a review of an unchanged child;
		// selection evaluates ancestor readiness separately.
		out = append(out, []any{parent, p.HeadSHA, p.ParentPullNumber, p.ParentSHA})
		parent = p.ParentPullNumber
	}
	return out, nil
}

// Planning can move on to a distinct unattempted PR without treating an
// operation's state transition as a reason to recreate that operation. A
// selected PR is suppressed by its own semantic basis, independently of peers.
func automaticPlanningBasis(ctx context.Context, tx *sql.Tx, project string, c Configuration, ignoreSelection string) (string, bool, error) {
	return automaticPlanningBasisChannel(ctx, tx, project, c, ignoreSelection, "hosted")
}

func automaticPlanningBasisChannel(ctx context.Context, tx *sql.Tx, project string, c Configuration, ignoreSelection string, channel string) (string, bool, error) {
	order, err := orderedConfiguredQueue(ctx, tx, project, c)
	if err != nil {
		return "", false, err
	}
	c.Queue = order
	limit, err := automaticHostedQueuedPrefixChannel(ctx, tx, project, c, channel)
	if err != nil {
		return "", false, err
	}
	// The channel's authorization history is fixed within this transaction.
	// Verify it once per plan rather than scanning the same journal per PR.
	revision, err := automaticChannelBasisRevision(ctx, tx, project, channel)
	if err != nil {
		return "", false, err
	}
	// Head identities are explicitly retained-source facts in this planning phase.
	// This does not perform source IO or claim admission freshness.
	heads := map[int64]string{}
	frame, found, readErr := readFrontFrame(ctx, tx, project, channel)
	// This context never escapes this plan or its transaction. Writer admission
	// constructs and validates a new frame when it repeats the plan.
	if readErr == nil {
		ctx = context.WithValue(ctx, automaticFrameKey{}, automaticFrameSnapshot{project, channel, frame, found, nil})
	}
	if readErr == nil && found {
		for _, p := range frame.plans() {
			heads[p.Pull.Number] = p.Pull.HeadSHA
		}
	}
	var merged map[int64]SourcePlan
	var mergedBasis string
	if readErr == nil && len(c.Queue) != 0 {
		merged, mergedBasis, err = automaticMergedPlanningBasis(ctx, tx, project, c.Queue)
		if err != nil {
			return "", false, err
		}
	}
	values := make([]any, 0, len(c.Queue))
	remaining := []int64{}
	for position, pull := range c.Queue {
		if plan, knownMerged := merged[pull]; knownMerged {
			control, err := readPullScheduling(ctx, tx, project, pull)
			if err != nil {
				return "", false, err
			}
			var pending bool
			if position < limit && !control.Paused {
				pending, err = automaticHostedPendingPullChannel(ctx, tx, project, pull, channel)
				if err != nil {
					return "", false, err
				}
			}
			values = append(values, []any{pull, "verified_merged", control.Revision, control.Paused, control.Reason, pending})
			switch {
			case position >= limit:
				traceDecision(ctx, pull, plan.Pull.HeadSHA, "held", "queued_prefix", 0)
			case control.Paused:
				traceDecision(ctx, pull, plan.Pull.HeadSHA, "held", "pull_scheduling_paused", 0)
			case pending:
				traceDecision(ctx, pull, plan.Pull.HeadSHA, "held", "operation_pending", 0)
			}
			continue
		}
		basis, err := automaticPullBasisAtRevision(ctx, tx, project, pull, channel, revision)
		if err != nil {
			return "", false, err
		}
		values = append(values, []any{pull, basis})
		traceDecision(ctx, pull, heads[pull], "candidate", "source_selection_required", 0)
		if position >= limit {
			traceDecision(ctx, pull, heads[pull], "held", "queued_prefix", 0)
			continue
		}
		p, err := readPullScheduling(ctx, tx, project, pull)
		if err != nil {
			return "", false, err
		}
		if p.Paused {
			traceDecision(ctx, pull, heads[pull], "held", "pull_scheduling_paused", 0)
			continue
		}
		pending, err := automaticHostedPendingPullChannel(ctx, tx, project, pull, channel)
		if err != nil {
			return "", false, err
		}
		if pending {
			traceDecision(ctx, pull, heads[pull], "held", "operation_pending", 0)
			continue
		}
		var seen bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE project_id=? AND selection_id<>? AND pull_number=? AND pull_basis_sha256=?)`, project, ignoreSelection, pull, basis).Scan(&seen); err != nil {
			return "", false, err
		}
		if !seen {
			remaining = append(remaining, pull)
		} else {
			traceDecision(ctx, pull, heads[pull], "held", "automatic_intent_retained", 0)
		}
	}
	facts := []any{values, remaining}
	if mergedBasis != "" {
		facts = append(facts, mergedBasis)
	}
	sum := sha256.Sum256([]byte(encoded(facts)))
	return hex.EncodeToString(sum[:]), len(remaining) > 0, nil
}

// Undispatched intents do not reserve the rest of a channel's queue. Discovery
// skips each PR's existing intent and still applies current source, dependency,
// findings, cap and authorization gates to later candidates. Actual attempt
// claims retain priority and shared provider/source cooldown serialization.
func automaticHostedQueuedPrefix(ctx context.Context, tx *sql.Tx, project string, c Configuration) (int, error) {
	return automaticHostedQueuedPrefixChannel(ctx, tx, project, c, "hosted")
}
func automaticHostedQueuedPrefixChannel(_ context.Context, _ *sql.Tx, _ string, c Configuration, channel string) (int, error) {
	if !validChannel(channel) {
		return 0, invalid()
	}
	return len(c.Queue), nil
}

func automaticHostedPendingPull(ctx context.Context, tx *sql.Tx, project string, pull int64) (bool, error) {
	return automaticHostedPendingPullChannel(ctx, tx, project, pull, "hosted")
}

func automaticHostedPendingPullChannel(ctx context.Context, tx *sql.Tx, project string, pull int64, channel string) (bool, error) {
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_operations WHERE project_id=? AND pull_number=? AND channel='`+channel+`' AND state IN('queued','preparing','posting','active','uncertain'))`, project, pull).Scan(&pending)
	return pending, err
}

func (e *Engine) automaticPullSuppressed(ctx context.Context, tx *sql.Tx, r Run, plan *SourcePlan) (bool, error) {
	if r.ID == "" {
		// Lane diagnostics deliberately have no selection identity.
		return false, nil
	}
	pull := plan.Pull.Number
	var automatic bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE selection_id=? AND project_id=?)`, r.ID, r.ProjectID).Scan(&automatic); err != nil {
		return false, err
	}
	if !automatic {
		return false, nil
	}
	if r.Channel == "cli" {
		exists, err := partialCLIComparisonExists(ctx, tx, r.ProjectID, plan.Repository.ID, pull,
			plan.Pull.HeadSHA, plan.Pull.BaseSHA, plan.Pull.BaseRef, plan.ParentSHA, plan.ParentPullNumber)
		if err != nil || exists {
			return exists, err
		}
	}
	pending, err := automaticHostedPendingPullChannel(ctx, tx, r.ProjectID, pull, r.Channel)
	if err != nil || pending {
		return pending, err
	}
	c, _, err := readConfiguration(ctx, tx, r.ProjectID)
	if err != nil {
		return false, err
	}
	c.Queue, err = orderedConfiguredQueue(ctx, tx, r.ProjectID, c)
	if err != nil {
		return false, err
	}
	limit, err := automaticHostedQueuedPrefixChannel(ctx, tx, r.ProjectID, c, r.Channel)
	if err != nil {
		return false, err
	}
	if position := slices.Index(c.Queue, pull); position < 0 || position >= limit {
		return true, nil
	}
	basis, err := automaticPullBasisChannel(ctx, tx, r.ProjectID, pull, r.Channel)
	if err != nil {
		return false, err
	}
	cRetry, retryErr := continuationForSelection(ctx, tx, r.ProjectID, r.ID)
	if retryErr != nil {
		return false, retryErr
	}
	if cRetry != nil && plan.Pull.Number == cRetry.Anchor.PullNumber {
		if err := e.validateHostedContinuation(ctx, tx, cRetry); err != nil {
			return false, err
		}
		return !continuationMatches(cRetry, plan), nil
	}
	if r.Channel == "hosted" && cRetry == nil {
		reserved, err := e.continuationOwnsPull(ctx, tx, r.ProjectID, pull)
		if err != nil || reserved {
			return reserved, err
		}
	}
	var seen bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE project_id=? AND selection_id<>? AND pull_number=? AND pull_basis_sha256=?)`, r.ProjectID, r.ID, pull, basis).Scan(&seen)
	return seen, err
}
func (e *Engine) settleAutomaticBasis(ctx context.Context, tx *sql.Tx, r Run, pull int64, acceptedOnly bool) error {
	var automatic bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE selection_id=? AND project_id=?)`, r.ID, r.ProjectID).Scan(&automatic); err != nil {
		return err
	}
	if !automatic {
		return nil
	}
	if pull == 0 {
		continuation, err := continuationForSelection(ctx, tx, r.ProjectID, r.ID)
		if err != nil || continuation != nil {
			return err
		}
	}
	c, _, err := readConfiguration(ctx, tx, r.ProjectID)
	if err != nil {
		return err
	}
	basis, _, err := automaticPlanningBasisChannel(ctx, tx, r.ProjectID, c, r.ID, r.Channel)
	if err != nil {
		return err
	}
	pullBasis := ""
	if pull > 0 {
		pullBasis, err = automaticPullBasisChannel(ctx, tx, r.ProjectID, pull, r.Channel)
		if err != nil {
			return err
		}
	}
	if acceptedOnly {
		_, err = tx.ExecContext(ctx, `UPDATE review_automatic_selections SET settled_basis_sha256=basis_sha256 WHERE selection_id=? AND project_id=? AND basis_sha256=?`, r.ID, r.ProjectID, basis)
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE review_automatic_selections SET settled_basis_sha256=?,pull_number=?,pull_basis_sha256=? WHERE selection_id=? AND project_id=?`, basis, pull, pullBasis, r.ID, r.ProjectID)
	return err
}

// One bounded local coordinator pass. Existing selection workers own every
// provider read and fresh source/admission check; this method creates no attempt.
func (e *Engine) generateAutomaticHosted(ctx context.Context, readers map[string]TargetReader) (bool, error) {
	var projects []string
	if err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT project_id FROM review_scheduling WHERE automatic_hosted=1 ORDER BY (project_id<=?),project_id LIMIT 100`, e.automaticCursor)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err = rows.Scan(&p); err != nil {
				return err
			}
			projects = append(projects, p)
		}
		return rows.Err()
	}); err != nil {
		return false, err
	}
	for _, project := range projects {
		e.automaticCursor = project
		worked, err := e.generateAutomaticProject(ctx, project, "hosted", readers)
		if automaticProjectRefused(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if worked {
			return true, nil
		}
	}
	return false, nil
}

// automaticPlanningInterval spaces automatic planning passes. Each pass digests
// every queued PR in both channels, so it dominates idle CPU; 15 seconds keeps
// that cost low while new automatic work still starts promptly.
const automaticPlanningInterval = 15 * time.Second

// hostedLaneStaleAfter is how long an unchanged active Hosted run keeps the
// whole Hosted lane busy before it holds only its own PR.
const hostedLaneStaleAfter = 45 * time.Minute

// hostedStaleRunSQL matches a Hosted run, aliased o, that has been active or
// uncertain with no state change since the bound cutoff (one ? parameter).
func hostedStaleRunSQL(o string) string {
	return `(` + o + `.channel='hosted' AND ` + o + `.state IN ('active','uncertain') AND substr(` + o + `.updated_at,1,19)<substr(?,1,19))`
}

// hostedConfirmedRunningSQL matches a Hosted attempt, by the given id
// expression, that CodeRabbit has visibly started: its check run or progress
// comment for this attempt's own trigger is retained as activity evidence.
// CodeRabbit counts a review against the plan's limit when it is triggered
// (FireMUD 11 Dec 2026: reviews 62 minutes apart, each an hour after the
// previous trigger), so a confirmed run has already claimed its slot. Up to
// that point Hosted dispatch stays strictly serial, so the front of the queue
// gets the slot on a one-per-hour plan; after it, the next PR may ask whether
// another review can start (Ben, 12 Dec 2026).
func hostedConfirmedRunningSQL(attempt string) string {
	return `EXISTS(SELECT 1 FROM review_execution_attempts ca JOIN review_activity_evidence ce ON ce.attempt_id=ca.id WHERE ca.id=` + attempt + ` AND ca.state IN ('active','uncertain') AND ca.external_id<>'' AND json_valid(ce.body_json) AND json_extract(ce.body_json,'$.kind') IN ('hosted_check_observed','hosted_processing_observed') AND json_extract(ce.body_json,'$.trigger_id')=ca.external_id)`
}

// hostedLaneFreeRunSQL matches a live Hosted run, aliased o, that no longer
// holds the Hosted lane: stale (one ? parameter) or confirmed running.
func hostedLaneFreeRunSQL(o string) string {
	return `(` + hostedStaleRunSQL(o) + ` OR (` + o + `.channel='hosted' AND ` + o + `.state IN ('active','uncertain') AND ` + hostedConfirmedRunningSQL(o+`.attempt_id`) + `))`
}

// hostedCooldownFloorSQL reports a stated CodeRabbit cooldown still running on
// any Hosted request of the project (two ? parameters: project, now). The
// limit belongs to the account, not the PR: without this floor each other PR
// in the queue asked again and was told to wait (FireMUD 11 Dec 2026: two to
// four wasted query pairs after every review).
const hostedCooldownFloorSQL = `SELECT EXISTS(SELECT 1 FROM review_operations o JOIN review_operation_waits w ON w.operation_id=o.id WHERE o.project_id=? AND o.channel='hosted' AND o.state='queued' AND w.retry_not_before<>'' AND julianday(w.retry_not_before)>julianday(?))`

func (e *Engine) coordinateAutomaticHosted(ctx context.Context, readers map[string]TargetReader) (bool, error) {
	e.automaticMu.Lock()
	defer e.automaticMu.Unlock()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	now := time.Now()
	if now.Before(e.automaticNext) {
		return false, nil
	}
	e.automaticNext = now.Add(automaticPlanningInterval)
	ctx = context.WithValue(ctx, schedulingBasisCacheKey{}, &e.schedulingBasis)
	worked, hostedErr := e.generateAutomaticHosted(ctx, readers)
	if ctx.Err() != nil {
		return worked, ctx.Err()
	}
	cliWorked, cliErr := e.generateAutomaticCLI(ctx, readers)
	if ctx.Err() != nil {
		return worked || cliWorked, ctx.Err()
	}
	// A transient admission/deadline refusal in one channel must not suppress
	// the other channel or hide its fatal storage error.
	transient := func(err error) error {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Code == "overloaded" {
			return nil
		}
		return err
	}
	return worked || cliWorked, errors.Join(transient(hostedErr), transient(cliErr))
}

func automaticChannelEnabled(s schedulingRecord, channel string) bool {
	return channel == "hosted" && s.AutomaticHosted || channel == "cli" && s.AutomaticCLI
}

// The read preflight can only nominate work. Repeat the entire plan under the
// serialized writer and compare its identity before using ordinary acceptance
// or retry CAS. Idle and permanently suppressed projects never take the writer.
type automaticProjectPlan struct {
	scheduling     schedulingRecord
	scope          core.Scope
	basis          string
	retry          *Run
	operationRetry *Operation
	continuation   *hostedContinuation
}

func (e *Engine) planAutomaticProject(ctx context.Context, tx *sql.Tx, project, channel string, readers map[string]TargetReader) (*automaticProjectPlan, error) {
	var restored bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM metadata WHERE (key='restore:provider_state' AND value='held') OR (key='restore:state' AND value='inactive'))`).Scan(&restored); err != nil {
		return nil, err
	}
	if restored {
		traceReason(ctx, "provider_restore_hold")
		return nil, nil
	}
	s, err := readScheduling(ctx, tx, project)
	if !automaticChannelEnabled(s, channel) {
		traceReason(ctx, "automation_disabled")
	}
	if err != nil || !automaticChannelEnabled(s, channel) {
		return nil, err
	}
	scope, err := e.store.ProjectAutomationScope(ctx, tx, project, s.actor, s.AuthorizingWorkerID, s.credential)
	if err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Status >= 400 && failure.Status < 500 {
			traceReason(ctx, "automation_authorization_unavailable")
			return nil, nil
		}
		return nil, err
	}
	c, _, err := readConfiguration(ctx, tx, project)
	if err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Code == "reviews_unconfigured" {
			traceReason(ctx, "reviews_unconfigured")
			return nil, nil
		}
		return nil, err
	}
	if c.Paused || !slices.Contains(c.Channels, channel) || e.validateConfiguration(c) != nil || readers[c.CapabilityID] == nil || len(c.Queue) == 0 {
		traceReason(ctx, "configuration_unavailable")
		return nil, nil
	}
	// Discovery must not spend source reads while a proven shared negative
	// floor or an actually occupied provider lane prevents any start. A PR's
	// own Hosted cooldown is not evidence that unrelated PRs must wait.
	if ready, err := e.sourceCandidateDue(ctx, tx, Operation{}, c); err != nil {
		return nil, err
	} else if !ready {
		traceReason(ctx, "source_credential_wait")
		return nil, nil
	}
	capability := e.capabilities[c.CapabilityID]
	var providerBusy bool
	if channel == "cli" {
		account, retryAt, err := e.availableCLIAccount(ctx, tx, capability, capability.cliPoolFingerprint != "", e.sampleExecutionTime(), project)
		if err != nil {
			return nil, err
		}
		if account == "" && !retryAt.IsZero() {
			traceReason(ctx, "provider_account_wait")
			return nil, nil
		}
		providerBusy = account == ""
	} else if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_execution_reservations r JOIN projects p ON p.id=? WHERE r.provider=? AND r.account=? AND r.action_class=? AND r.execution_ended_at='' AND r.repository_id=p.github_repository_id AND NOT `+hostedConfirmedRunningSQL("r.attempt_id")+`)`, project, capability.Provider, capability.Account, channel).Scan(&providerBusy); err != nil {
		return nil, err
	}
	if providerBusy {
		traceReason(ctx, "provider_lane_busy")
		return nil, nil
	}
	if channel == "hosted" {
		var cooling bool
		if err = tx.QueryRowContext(ctx, hostedCooldownFloorSQL, project, e.sampleExecutionTime().UTC().Format(time.RFC3339Nano)).Scan(&cooling); err != nil {
			return nil, err
		}
		if cooling {
			traceReason(ctx, "hosted_cooldown_wait")
			return nil, nil
		}
		// Every request would only meet CodeRabbit's chat limit again, and an
		// automatic attempt that meets it counts its commit as tried.
		if until, err := hostedChatCooldownUntil(ctx, tx, capability.Provider, capability.Account, e.sampleExecutionTime().UTC()); err != nil {
			return nil, err
		} else if !until.IsZero() {
			traceReason(ctx, "hosted_chat_cooldown_wait")
			return nil, nil
		}
	}
	c.Queue, err = orderedConfiguredQueue(ctx, tx, project, c)
	if err != nil {
		return nil, err
	}
	unpaused := false
	for _, pull := range c.Queue {
		p, err := readPullScheduling(ctx, tx, project, pull)
		if err != nil {
			return nil, err
		}
		unpaused = unpaused || !p.Paused
	}
	if !unpaused {
		traceReason(ctx, "all_prs_paused")
		return nil, nil
	}
	policy, err := readPolicy(ctx, tx, project)
	if err != nil {
		var failure *core.Error
		if errors.As(err, &failure) && failure.Code == "reviews_policy_unconfigured" {
			traceReason(ctx, "reviews_policy_unconfigured")
			return nil, nil
		}
		return nil, err
	}
	if policy.Revision < 1 {
		traceReason(ctx, "reviews_policy_unconfigured")
		return nil, nil
	}
	var busy bool
	// CLI runs on other PRs proceed in parallel: planning already skips PRs
	// with live work, and account capacity was checked above. A Hosted run
	// with no state change for hostedLaneStaleAfter (CodeRabbit dropped the
	// trigger, FireController #135 on 8 Dec 2026) holds only its own PR: the
	// lane moves on and the stuck-review alert covers that PR (Ben's rule).
	// A Hosted run CodeRabbit has visibly started holds only its own PR too
	// (hostedConfirmedRunningSQL).
	staleBefore := e.sampleExecutionTime().UTC().Add(-hostedLaneStaleAfter).Format(time.RFC3339Nano)
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_selections WHERE project_id=? AND channel=? AND state IN('queued','selecting')) OR ?<>'cli' AND EXISTS(SELECT 1 FROM review_operations WHERE project_id=? AND channel=? AND state IN('preparing','posting','active','uncertain') AND NOT `+hostedLaneFreeRunSQL("review_operations")+`)`, project, channel, channel, project, channel, staleBefore).Scan(&busy); err != nil {
		return nil, err
	}
	if busy {
		traceReason(ctx, "lane_busy")
		return nil, nil
	}
	{
		retry, err := e.automaticUnusedPreparationRetry(ctx, tx, project, c, channel)
		if err != nil {
			return nil, err
		}
		if retry != nil {
			return &automaticProjectPlan{scheduling: s, scope: scope, operationRetry: retry}, nil
		}
	}
	// Ordinary eligible work keeps priority. A receipt that meets a transient
	// earlier front retains its same selection for a delayed guarded recheck.
	continuationPlan := func() (*automaticProjectPlan, error) {
		if channel != "hosted" {
			return nil, nil
		}
		cRetry, err := e.pendingHostedContinuation(ctx, tx, project, c)
		if err != nil || cRetry == nil {
			return nil, err
		}
		p := &automaticProjectPlan{scheduling: s, scope: scope, basis: continuationBasis(cRetry), continuation: cRetry}
		if cRetry.Selection != "" {
			r, err := readRun(ctx, tx, project, cRetry.Selection)
			if err != nil {
				return nil, err
			}
			p.retry = &r
		}
		return p, nil
	}
	continuation, err := continuationPlan()
	if err != nil {
		return nil, err
	}
	if continuation != nil && continuation.retry == nil {
		return continuation, nil
	}
	if continuation != nil && continuation.retry != nil {
		prefix := c
		position := slices.Index(c.Queue, continuation.continuation.Anchor.PullNumber)
		if position < 0 {
			return nil, nil
		}
		prefix.Queue = c.Queue[:position]
		_, earlier, err := automaticPlanningBasisChannel(ctx, tx, project, prefix, "", channel)
		if err != nil {
			return nil, err
		}
		if !earlier {
			return continuation, nil
		}
	}
	basis, candidates, err := automaticPlanningBasisChannel(ctx, tx, project, c, "", channel)
	if err != nil {
		return nil, err
	}
	if !candidates {
		return continuationPlan()
	}
	// A successful selection consumes only its chosen PR. Its post-selection
	// digest must not suppress unattempted peers now that queued intents do not
	// truncate planning. An unproductive pass still deduplicates its whole basis.
	var accepted, settled bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_automatic_selections WHERE project_id=? AND basis_sha256=?), EXISTS(SELECT 1 FROM review_automatic_selections WHERE project_id=? AND settled_basis_sha256=?)`, project, basis, project, basis).Scan(&accepted, &settled); err != nil {
		return nil, err
	}
	// An already accepted digest cannot be inserted again. A matching
	// settlement alone may describe an unattempted tail past the chosen PR.
	if settled && !accepted {
		var selected int64
		if err = tx.QueryRowContext(ctx, `SELECT pull_number FROM review_automatic_selections WHERE project_id=? AND settled_basis_sha256=? ORDER BY rowid DESC LIMIT 1`, project, basis).Scan(&selected); err != nil {
			return nil, err
		}
		if position := slices.Index(c.Queue, selected); selected > 0 && position >= 0 && position+1 < len(c.Queue) {
			tail := c
			tail.Queue = c.Queue[position+1:]
			_, unseen, err := automaticPlanningBasisChannel(ctx, tx, project, tail, "", channel)
			if err != nil {
				return nil, err
			}
			if unseen {
				settled = false
			}
		}
	}
	plan := &automaticProjectPlan{scheduling: s, scope: scope, basis: basis}
	if accepted || settled {
		plan.retry, err = e.automaticSourceRetryCandidate(ctx, tx, project, basis, s.Revision, time.Now(), channel)
		if err != nil {
			return nil, err
		}
		if plan.retry == nil {
			return continuationPlan()
		}
	}
	return plan, nil
}

func (e *Engine) generateAutomaticProject(ctx context.Context, project, channel string, readers map[string]TargetReader) (worked bool, resultErr error) {
	trace := &decisionTrace{}
	ctx = context.WithValue(ctx, decisionTraceKey{}, trace)
	started, stage := time.Now(), "preflight"
	defer func() {
		if ctx.Err() != nil {
			return
		}
		outcome, reason := "no_new_intent", trace.reason
		if worked {
			outcome = "scheduler_action_committed"
		}
		if resultErr != nil {
			outcome = "error"
			reason = automaticPlanErrorReason(resultErr)
			slog.WarnContext(ctx, "automatic review planning failed", "project_id", project, "channel", channel, "stage", stage, "reason", reason, "candidate_phase", "preflight", "candidate_count", len(trace.candidates), "elapsed_ms", time.Since(started).Milliseconds())
		}
		// A busy writer must not turn an idle scheduler pass into a work-stopping wait.
		decision, at := SelectionDecision{Phase: "automatic_plan", Outcome: outcome, Reason: reason, Candidates: trace.candidates}, time.Now()
		e.recordDecisionHistory(project, channel, func(ctx context.Context, tx *sql.Tx) error {
			return writeSelectionDecision(ctx, tx, project, channel, decision, at)
		})
	}()

	var candidate *automaticProjectPlan
	err := e.readAdmission(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		candidate, err = e.planAutomaticProject(ctx, tx, project, channel, readers)
		return err
	})
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil || candidate == nil {
		return false, err
	}
	stage = "acceptance"
	return e.acceptAutomaticProject(ctx, project, channel, readers, candidate)
}

func (e *Engine) acceptAutomaticProject(ctx context.Context, project, channel string, readers map[string]TargetReader, candidate *automaticProjectPlan) (bool, error) {
	return e.acceptAutomaticProjectWithEnqueue(ctx, project, channel, readers, candidate, e.enqueueRunTx)
}

func (e *Engine) acceptAutomaticProjectWithEnqueue(ctx context.Context, project, channel string, readers map[string]TargetReader, candidate *automaticProjectPlan, enqueue func(context.Context, *sql.Tx, core.Scope, RunRequest) (Receipt, error)) (bool, error) {
	worked := false
	var requeued string
	err := e.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Admission rechecks a separate snapshot. Only preflight candidates
		// belong in the retained automatic-plan decision.
		writerPlanContext := context.WithValue(ctx, decisionTraceKey{}, &decisionTrace{})
		current, err := e.planAutomaticProject(writerPlanContext, tx, project, channel, readers)
		if err != nil || current == nil {
			return err
		}
		if current.basis != candidate.basis || current.scheduling.Revision != candidate.scheduling.Revision || (current.retry == nil) != (candidate.retry == nil) ||
			(current.operationRetry == nil) != (candidate.operationRetry == nil) || (current.continuation == nil) != (candidate.continuation == nil) {
			return nil
		}
		if current.operationRetry != nil {
			if current.operationRetry.ID != candidate.operationRetry.ID || current.operationRetry.Revision != candidate.operationRetry.Revision {
				return nil
			}
			err = e.requeueUnusedPreparation(ctx, tx, *current.operationRetry)
			requeued = current.operationRetry.ID
		} else if current.retry != nil {
			if current.retry.ID != candidate.retry.ID || current.retry.Revision != candidate.retry.Revision {
				return nil
			}
			err = updateRunAt(ctx, tx, *current.retry, "queued", "", "", time.Now())
		} else {
			// Same ordinary acceptance path, fully reauthorized in this snapshot.
			request := RunRequest{Channel: channel}
			if current.continuation != nil {
				request.ExpectedPullNumber = &current.continuation.Anchor.PullNumber
			}
			if _, err := tx.ExecContext(ctx, `SAVEPOINT automatic_selection_acceptance`); err != nil {
				return err
			}
			receipt, enqueueErr := enqueue(ctx, tx, current.scope, request)
			if enqueueErr != nil {
				var failure *core.Error
				if errors.As(enqueueErr, &failure) && failure.Status == 409 {
					// Even a conflict must not expose a partially accepted selection.
					if _, err := tx.ExecContext(ctx, `ROLLBACK TO automatic_selection_acceptance`); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `RELEASE automatic_selection_acceptance`)
					return err
				}
				return enqueueErr
			}
			if _, err := tx.ExecContext(ctx, `RELEASE automatic_selection_acceptance`); err != nil {
				return err
			}
			s := current.scheduling
			_, err = tx.ExecContext(ctx, `INSERT INTO review_automatic_selections(selection_id,project_id,scheduling_revision,basis_sha256,actor_id,worker_id,credential_id) VALUES(?,?,?,?,?,?,?)`, receipt.ID, project, s.Revision, current.basis, s.actor, s.AuthorizingWorkerID, s.credential)
			if err == nil && current.continuation != nil {
				var result sql.Result
				result, err = tx.ExecContext(ctx, `UPDATE review_hosted_continuations SET child_selection=? WHERE root_attempt=? AND child_selection IS NULL`, receipt.ID, current.continuation.Root)
				if err == nil {
					var n int64
					n, err = result.RowsAffected()
					if err == nil && n != 1 {
						return conflict()
					}
				}
			}
		}
		worked = err == nil
		return err
	})
	if err == nil && requeued != "" {
		e.notifyOperation(requeued)
		select {
		case e.wake <- struct{}{}:
		default:
		}
	}
	if ctx.Err() != nil {
		return worked && err == nil, ctx.Err()
	}
	return worked && err == nil, err
}
