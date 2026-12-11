package inbox

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

type attentionFinding struct {
	Finding     int64  `json:"finding"`
	Disposition string `json:"disposition"`
	FixSHA      string `json:"fix_sha"`
	ProofNote   string `json:"proof_note"`
	FixedAt     string `json:"fixed_at"`
	RouteID     string `json:"route_id"`
	Operational *struct {
		Note       string `json:"note"`
		Digest     string `json:"digest"`
		ActorID    string `json:"actor_id"`
		RecordedAt string `json:"recorded_at"`
	} `json:"operational_proof"`
}

// RefreshEvidenceAttention re-evaluates an exact notice when its adjudication
// or a routed finding changes. It cannot suppress incomplete or unknown proof.
func RefreshEvidenceAttention(ctx context.Context, tx *sql.Tx, project, evidence string) error {
	var pull int64
	err := tx.QueryRowContext(ctx, `SELECT pull_number FROM inbox_attention WHERE project_id=? AND evidence_id=? AND kind='evidence' LIMIT 1`, project, evidence).Scan(&pull)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return attentionWriteError(ctx, tx, err)
	}
	return refreshEvidenceAttention(ctx, tx, project, pull, evidence)
}

// RefreshPullEvidenceAttention updates evidence notices after a verified
// terminal observation. All outstanding actions continue to be selectable.
func RefreshPullEvidenceAttention(ctx context.Context, tx *sql.Tx, project string, pull int64) error {
	return refreshEvidenceAttention(ctx, tx, project, pull, "")
}

func refreshEvidenceAttention(ctx context.Context, tx *sql.Tx, project string, pull int64, evidence string) error {
	query := `SELECT evidence_id, max(inactive) FROM inbox_attention WHERE project_id=? AND pull_number=? AND kind='evidence'`
	args := []any{project, pull}
	if evidence != "" {
		query += ` AND evidence_id=?`
		args = append(args, evidence)
	}
	rows, err := tx.QueryContext(ctx, query+` GROUP BY evidence_id`, args...)
	if err != nil {
		return attentionWriteError(ctx, tx, err)
	}
	type notice struct {
		id       string
		inactive bool
	}
	var notices []notice
	for rows.Next() {
		var n notice
		if err = rows.Scan(&n.id, &n.inactive); err != nil {
			rows.Close()
			return err
		}
		notices = append(notices, n)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(notices) == 0 {
		return err
	}

	terminal, err := VerifiedPullState(ctx, tx, project, pull, "terminal")
	if err != nil {
		return err
	}
	// A PR closed without merging retires its findings notices; the findings
	// keep their dispositions. Reopening re-evaluates them like any open PR.
	closed := false
	if terminal {
		if closed, err = VerifiedPullState(ctx, tx, project, pull, "closed"); err != nil {
			return err
		}
	}
	for _, n := range notices {
		// A current open PR's ready result remains visible even when it has no
		// findings. Reopening a PR does not revive already handled evidence.
		if !terminal && !n.inactive {
			continue
		}
		handled := closed
		if !handled {
			if handled, err = handledAttentionEvidence(ctx, tx, project, pull, n.id); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE inbox_attention SET inactive=?
 WHERE project_id=? AND pull_number=? AND evidence_id=? AND kind='evidence' AND inactive<>?`,
			handled, project, pull, n.id, handled); err != nil {
			return err
		}
	}
	return nil
}

// VerifiedPullState requires agreement between the current state and the last
// retained provider observation for this repository. Later native evidence can
// create new versions of a PR without observing its lifecycle again.
func VerifiedPullState(ctx context.Context, tx *sql.Tx, project string, pull int64, state string) (bool, error) {
	var matches bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM review_current_pulls p
 JOIN review_pull_memberships m ON m.project_id=p.project_id AND m.number=p.number AND m.start_revision=p.start_revision
 JOIN review_pull_versions v ON v.project_id=m.project_id AND v.number=m.number AND v.version_revision=m.version_revision
 JOIN review_snapshots s ON s.project_id=v.project_id AND s.revision=v.version_revision
 JOIN projects j ON j.id=p.project_id AND j.github_repository_id=s.repository_id
 WHERE p.project_id=? AND p.number=? AND
 CASE WHEN ?='terminal' THEN v.state IN ('closed','merged') ELSE v.state=? END
 AND v.state=(
  SELECT prior.state FROM review_pull_versions prior
  JOIN review_snapshots observed ON observed.project_id=prior.project_id AND observed.revision=prior.version_revision
  WHERE prior.project_id=p.project_id AND prior.number=p.number AND observed.repository_id=s.repository_id
    AND observed.source='native-executor' AND EXISTS (
     SELECT 1 FROM events e WHERE e.project_id=observed.project_id AND e.event_type='review.observed'
      AND e.resource_id=observed.snapshot_id AND e.revision=observed.revision
      AND CASE WHEN json_valid(e.payload_json) THEN
       json_extract(e.payload_json,'$.snapshot_id')=observed.snapshot_id
       AND json_extract(e.payload_json,'$.source')='native-executor'
       AND (json_type(e.payload_json,'$.source_status_verified')='true'
        OR json_remove(e.payload_json,'$.snapshot_id','$.source')='{}')
       ELSE 0 END
    )
  ORDER BY prior.version_revision DESC LIMIT 1
 ))`, project, pull, state, state).Scan(&matches)
	return matches, err
}

func handledAttentionEvidence(ctx context.Context, tx *sql.Tx, project string, pull int64, evidence string) (bool, error) {
	var stored sql.NullString
	var revision int64
	var expected sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(s.body_json AS BLOB))<=3145728 THEN s.body_json END,s.revision,
 CASE WHEN json_valid(e.body_json) THEN CASE json_type(e.body_json,'$.capture.review.Findings')
  WHEN 'array' THEN json_array_length(e.body_json,'$.capture.review.Findings')
  WHEN 'null' THEN 0 END END
 FROM review_adjudication_state s JOIN review_execution_evidence e ON e.project_id=s.project_id AND e.id=s.evidence_id
 WHERE s.project_id=? AND s.evidence_id=?`, project, evidence).Scan(&stored, &revision, &expected)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !stored.Valid || !expected.Valid {
		return false, err
	}
	var state struct {
		EvidenceID string `json:"evidence_id"`
		Finalized  bool   `json:"finalized"`
		Revision   int64  `json:"revision"`
		Counts     *struct {
			Found int64 `json:"found"`
		} `json:"frozen_counts"`
		Findings []attentionFinding `json:"findings"`
	}
	if json.Unmarshal([]byte(stored.String), &state) != nil || state.EvidenceID != evidence || !state.Finalized || state.Revision != revision ||
		state.Counts == nil || state.Findings == nil || len(state.Findings) > 100 ||
		state.Counts.Found != expected.Int64 || expected.Int64 != int64(len(state.Findings)) {
		return false, nil
	}

	// Once a finding is transferred, its receiving PR or the unassigned
	// backlog owns the remaining action. The validated current route and
	// exact backlink are required even if the receiving decision is finished.
	routes := make(map[string]int64)
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.finding_index,
 EXISTS(SELECT 1 FROM review_route_policy_facts f
  WHERE f.route_id=r.id AND f.project_id=r.project_id AND f.target_pull_number=r.target_pull_number
   AND f.revision=r.revision AND f.active=1 AND r.source_pull_number=?
   AND r.repository_id=p.github_repository_id
   AND f.pending=(r.disposition='unadjudicated' OR (r.disposition='accepted' AND r.has_fix=0))
   AND NOT EXISTS(SELECT 1 FROM review_route_policy_invalidations b WHERE b.route_id=r.id))
 FROM review_finding_routes r JOIN projects p ON p.id=r.project_id
 WHERE r.project_id=? AND r.source_evidence_id=? AND r.state='active' LIMIT 101`, pull, project, evidence)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var index int64
		var current bool
		if err = rows.Scan(&id, &index, &current); err != nil {
			return false, err
		}
		if len(routes) >= 100 || !cleanID(id) || !current {
			return false, nil
		}
		routes[id] = index
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	for i, finding := range state.Findings {
		if int64(i) != finding.Finding {
			return false, nil
		}
		switch finding.Disposition {
		case "rejected", "deferred":
		case "accepted":
			if !finding.hasProof() {
				return false, nil
			}
		case "routed":
			if index, present := routes[finding.RouteID]; !present || index != finding.Finding {
				return false, nil
			}
			delete(routes, finding.RouteID)
		default:
			return false, nil
		}
	}
	return len(routes) == 0, nil
}

func (f attentionFinding) hasProof() bool {
	if f.Operational == nil {
		_, hexErr := hex.DecodeString(f.FixSHA)
		_, fixed := preparedMessageTime(f.FixedAt)
		return len(f.FixSHA) == 40 && hexErr == nil && strings.ToLower(f.FixSHA) == f.FixSHA && strings.TrimSpace(f.ProofNote) != "" && fixed
	}
	proof := f.Operational
	digest := sha256.Sum256([]byte(proof.Note))
	_, recorded := preparedMessageTime(proof.RecordedAt)
	return strings.TrimSpace(proof.Note) != "" && proof.Digest == hex.EncodeToString(digest[:]) && cleanID(proof.ActorID) && recorded
}
