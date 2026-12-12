package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/reviews"
)

// PRActionableDebt is an exact stored comparison with as-of reminder facts.
// A nonzero time proves debt even if a bounded dimension is incomplete. A
// zero time clears that dimension only when its Complete flag is true. A known
// draft has no applicable CI debt. This reader performs no provider work or
// user-facing state changes.
type PRActionableDebt struct {
	Open, Paused, DraftKnown, Draft              bool
	HeadSHA, BaseSHA, BaseRef                    string
	CIFailureSince, UndecidedSince, UnfixedSince time.Time
	IncomingRouteSince                           time.Time
	CIComplete, FindingsComplete, RoutesComplete bool
}

const (
	debtCIHistoryLimit = 64
	debtEvidenceLimit  = 128
	debtRouteLimit     = 64
)

// ReadPRActionableDebt reads one PR using the caller's transaction so a
// reminder can recheck its facts atomically before writing. Bounds apply to
// each PR, not a repository scan or all projects.
func ReadPRActionableDebt(ctx context.Context, tx *sql.Tx, project string, number int64) (PRActionableDebt, error) {
	var d PRActionableDebt
	if ctx == nil || tx == nil || !identifier.MatchString(project) || number < 1 || number > 2147483647 {
		return d, invalid()
	}
	var state, metadata, ci string
	var repository int64
	err := tx.QueryRowContext(ctx, `SELECT v.head_sha,v.base_sha,v.base_ref,v.state,v.metadata_json,v.ci_state,j.github_repository_id
FROM review_current_pulls p
JOIN projects j ON j.id=p.project_id
JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision
JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=v.version_revision AND s.repository_id=j.github_repository_id
WHERE p.project_id=? AND p.number=? AND NOT EXISTS(SELECT 1 FROM review_current_retired r WHERE r.project_id=p.project_id AND r.number=p.number)`, project, number).Scan(
		&d.HeadSHA, &d.BaseSHA, &d.BaseRef, &state, &metadata, &ci, &repository)
	if errors.Is(err, sql.ErrNoRows) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	d.Open = state == "open"
	if !d.Open {
		return d, nil
	}
	if !sha.MatchString(d.HeadSHA) || !sha.MatchString(d.BaseSHA) || d.BaseRef == "" {
		return d, nil
	}
	m, err := reviews.ReadPullMetadata(metadata, state)
	if err != nil {
		return d, err
	}
	if m.IsDraft != nil {
		d.DraftKnown, d.Draft = true, *m.IsDraft
	}
	pause, err := readPullScheduling(ctx, tx, project, number)
	if err != nil {
		return d, err
	}
	d.Paused = pause.Paused
	if d.Paused || !d.DraftKnown {
		return d, nil
	}

	// A known draft has no applicable CI reminder, but still owes any
	// retained native findings and unsettled incoming routes.
	switch {
	case d.Draft:
		d.CIComplete = true
	case ci == "success" || ci == "not_required" || ci == "pending" || ci == "failure":
		var since time.Time
		since, d.CIComplete, err = readPRCIStateOnset(ctx, tx, project, number, repository, d, ci)
		if err != nil {
			return d, err
		}
		if ci == "failure" {
			d.CIFailureSince = since
			held, err := prCIFailureStackHeld(ctx, tx, project, number, repository, d, m)
			if err != nil {
				return d, err
			}
			if held {
				d.CIComplete, d.CIFailureSince = true, time.Time{}
			}
		}
	}
	if err := collectPROwnDebt(ctx, tx, project, number, repository, &d); err != nil {
		return d, err
	}
	if d.IncomingRouteSince, d.RoutesComplete, err = readPRIncomingDebt(ctx, tx, project, number, repository); err != nil {
		return d, err
	}
	return d, nil
}

// CIState is only a projection. Accept a failure onset only if the first
// failure of the current uninterrupted comparison was a trusted status
// publication. Titles/unrelated snapshot writes, imports, and older heads do
// not create a timer; an overlong history leaves the onset unproven.
func readPRCIStateOnset(ctx context.Context, tx *sql.Tx, project string, number, repository int64, d PRActionableDebt, ci string) (time.Time, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.start_revision,v.version_revision,v.head_sha,v.base_sha,v.base_ref,v.state,v.ci_state,s.repository_id,s.snapshot_id,s.recorded_at,s.source
FROM review_pull_memberships m
JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=v.version_revision
WHERE m.project_id=? AND m.number=? ORDER BY m.start_revision DESC LIMIT ?`, project, number, debtCIHistoryLimit+1)
	if err != nil {
		return time.Time{}, false, err
	}
	defer rows.Close()
	type observation struct {
		member, version, repository                            int64
		head, base, ref, state, ci, snapshot, recorded, source string
	}
	var oldest observation
	count := 0
	for rows.Next() {
		var o observation
		if err := rows.Scan(&o.member, &o.version, &o.head, &o.base, &o.ref, &o.state, &o.ci, &o.repository, &o.snapshot, &o.recorded, &o.source); err != nil {
			return time.Time{}, false, err
		}
		count++
		if o.head != d.HeadSHA || o.base != d.BaseSHA || o.ref != d.BaseRef || o.state != "open" || o.ci != ci || o.repository != repository {
			break
		}
		if count > debtCIHistoryLimit {
			return time.Time{}, false, nil
		}
		oldest = o
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, false, err
	}
	if err := rows.Close(); err != nil {
		return time.Time{}, false, err
	}
	if oldest.source != "native-executor" || oldest.member != oldest.version {
		// A history floor or a later membership reusing a prior version is
		// not proof that the old failure began in this visible episode.
		return time.Time{}, false, nil
	}
	var verified bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e WHERE e.project_id=? AND e.event_type='review.observed'
AND e.resource_id=? AND e.revision=? AND CASE WHEN json_valid(e.payload_json) THEN json_type(e.payload_json,'$.source_status_verified')='true' ELSE 0 END)`, project, oldest.snapshot, oldest.version).Scan(&verified)
	if err != nil || !verified {
		return time.Time{}, false, err
	}
	at, err := time.Parse(time.RFC3339Nano, oldest.recorded)
	return at, err == nil && !at.IsZero(), nil
}

func oldestPRDebt(current time.Time, stamp string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || at.IsZero() {
		return current, false
	}
	if current.IsZero() || at.Before(current) {
		return at, true
	}
	return current, true
}

// Preserve existing native finding semantics: all captures owned by the
// current attempt of an operation, not only captures on the latest PR head.
func collectPROwnDebt(ctx context.Context, tx *sql.Tx, project string, number, repository int64, d *PRActionableDebt) error {
	// Keep the scan on this project's PR. The capped seed stops evidence/JSON
	// expansion; the extra selected record communicates incomplete coverage.
	rows, err := tx.QueryContext(ctx, `WITH captured AS MATERIALIZED (
 SELECT e.id
 FROM review_operations o
 JOIN review_execution_evidence e ON e.project_id=o.project_id AND e.operation_id=o.id AND e.attempt_id=o.attempt_id
 WHERE o.project_id=? AND o.pull_number=? AND o.channel IN ('cli','hosted') LIMIT ?
), body AS (
 SELECT e.id,e.body_json,s.body_json state FROM captured
 JOIN review_execution_evidence e ON e.id=captured.id
 LEFT JOIN review_adjudication_state s ON s.project_id=e.project_id AND s.evidence_id=e.id
)
SELECT id,
 CASE WHEN length(CAST(body_json AS BLOB))<=? AND json_valid(body_json) THEN CASE json_type(body_json,'$.capture.review.Findings')
  WHEN 'array' THEN json_array_length(body_json,'$.capture.review.Findings')
  WHEN 'null' THEN 0 END END AS found,
 CASE WHEN state IS NULL THEN NULL
  WHEN length(CAST(state AS BLOB))<=3145728 AND json_valid(state) AND json_type(state,'$.findings')='array' THEN json_array_length(state,'$.findings')
  ELSE -1 END AS decided_slots,
 CASE WHEN state IS NULL THEN 0
  WHEN length(CAST(state AS BLOB))<=3145728 AND json_valid(state) THEN EXISTS(SELECT 1 FROM json_each(state,'$.findings') f
   WHERE json_extract(f.value,'$.disposition')='unadjudicated'
    OR (json_extract(f.value,'$.disposition')='accepted' AND coalesce(json_extract(f.value,'$.fix_sha'),'')='' AND json_type(f.value,'$.operational_proof') IS NOT 'object'))
  ELSE 0 END AS pending
FROM body`, project, number, debtEvidenceLimit+1, evidenceInputLimit+8192)
	if err != nil {
		return err
	}
	defer rows.Close()
	// Read only candidate captures through the canonical validated decoder.
	var candidateIDs []string
	complete, count := true, 0
	for rows.Next() {
		count++
		if count > debtEvidenceLimit {
			complete = false
			break
		}
		var id string
		var found, decided sql.NullInt64
		var pending bool
		if err := rows.Scan(&id, &found, &decided, &pending); err != nil {
			return err
		}
		if !found.Valid || found.Int64 > 100 || decided.Valid && decided.Int64 != found.Int64 {
			complete = false
			continue
		}
		if pending || !decided.Valid && found.Int64 > 0 {
			candidateIDs = append(candidateIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range candidateIDs {
		evidence, state, err := loadReviewAdjudication(ctx, tx, project, id)
		if err != nil {
			return err
		}
		if evidence.Anchor.PullNumber != number || evidence.Anchor.RepositoryID != repository {
			complete = false
			continue
		}
		for _, finding := range state.Findings {
			var ok bool
			switch {
			case finding.Disposition == "unadjudicated":
				d.UndecidedSince, ok = oldestPRDebt(d.UndecidedSince, evidence.RecordedAt)
			case finding.Disposition == "accepted" && finding.FixSHA == "" && finding.OperationalProof == nil:
				d.UnfixedSince, ok = oldestPRDebt(d.UnfixedSince, finding.DecidedAt)
			default:
				ok = true
			}
			complete = complete && ok
		}
	}
	d.FindingsComplete = complete
	return nil
}

func readPRIncomingDebt(ctx context.Context, tx *sql.Tx, project string, number, repository int64) (time.Time, bool, error) {
	var dirty bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_route_policy_invalidations WHERE project_id=? AND target_pull_number=?)`, project, number).Scan(&dirty); err != nil || dirty {
		return time.Time{}, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT route_id FROM review_route_policy_facts
WHERE project_id=? AND target_pull_number=? AND active=1 AND pending=1 ORDER BY route_id LIMIT ?`, project, number, debtRouteLimit+1)
	if err != nil {
		return time.Time{}, false, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return time.Time{}, false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, false, err
	}
	if err := rows.Close(); err != nil {
		return time.Time{}, false, err
	}
	complete := len(ids) <= debtRouteLimit
	if !complete {
		ids = ids[:debtRouteLimit]
	}
	var since time.Time
	for _, id := range ids {
		route, err := readFindingRoute(ctx, tx, project, id)
		if err != nil {
			return time.Time{}, false, err
		}
		if route.RepositoryID != repository || route.TargetPullNumber != number || route.State != "active" ||
			(route.Disposition != "unadjudicated" && (route.Disposition != "accepted" || route.FixSHA != "")) {
			complete = false
			continue
		}
		stamp := route.CreatedAt
		if route.Disposition == "accepted" {
			stamp = route.DecidedAt
		}
		var ok bool
		since, ok = oldestPRDebt(since, stamp)
		complete = complete && ok
	}
	return since, complete, nil
}
