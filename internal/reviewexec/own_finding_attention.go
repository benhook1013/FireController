package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

// ownPendingFixesHeader opts a wait response into the PR's own accepted
// findings that have no fix yet; ownUndecidedFindingsHeader into its own
// findings that have no decision yet. Strict older clients never send them,
// so their response shapes stay unchanged.
const (
	ownPendingFixesHeader       = "X-FC-Own-Pending-Fixes"
	ownUndecidedFindingsHeader  = "X-FC-Own-Undecided-Findings"
	maxOwnFindingAttentionItems = 5 // Handles named per PR; the counts stay exact.
)

// OwnFindingRef names one finding on the PR's own review evidence: accepted
// without a fix SHA or operational proof, or not yet decided.
type OwnFindingRef struct {
	EvidenceID string `json:"evidence_id"`
	Finding    int64  `json:"finding"`
}

type ownFindingAttention struct {
	count int64
	items []OwnFindingRef
}

func (v *ownFindingAttention) add(evidence string, finding int64) {
	v.count++
	if len(v.items) < maxOwnFindingAttentionItems {
		v.items = append(v.items, OwnFindingRef{EvidenceID: evidence, Finding: finding})
	}
}

type ownFindingAttentionView struct {
	fixes, undecided bool
}

func ownFindingAttentionRequested(r *http.Request) ownFindingAttentionView {
	one := func(name string) bool { return len(r.Header.Values(name)) == 1 && r.Header.Get(name) == "1" }
	return ownFindingAttentionView{fixes: one(ownPendingFixesHeader), undecided: one(ownUndecidedFindingsHeader)}
}

// The current attempt of each of the PR's review operations, as in the
// operation attention list. Evidence without an adjudication row has every
// captured finding undecided, matching loadReviewAdjudication.
const ownFindingAttentionSQL = `WITH ev AS (
 SELECT o.pull_number,o.created_at op_created,o.id op_id,e.id evidence_id,e.body_json evidence_body,s.body_json state
 FROM review_operations o
 JOIN review_execution_evidence e ON e.project_id=o.project_id AND e.operation_id=o.id AND e.attempt_id=o.attempt_id
 LEFT JOIN review_adjudication_state s ON s.project_id=e.project_id AND s.evidence_id=e.id
 WHERE o.project_id=? AND o.pull_number IN (SELECT value FROM json_each(?)))
SELECT ev.pull_number,ev.evidence_id,json_extract(f.value,'$.finding'),
 CASE WHEN json_extract(f.value,'$.disposition')='unadjudicated' THEN 'undecided' ELSE 'fix' END,ev.op_created,ev.op_id
 FROM ev, json_each(ev.state,'$.findings') f
 WHERE ev.state IS NOT NULL AND (json_extract(f.value,'$.disposition')='unadjudicated' OR (json_extract(f.value,'$.disposition')='accepted'
 AND coalesce(json_extract(f.value,'$.fix_sha'),'')='' AND json_type(f.value,'$.operational_proof') IS NOT 'object'))
UNION ALL
SELECT ev.pull_number,ev.evidence_id,f.key,'undecided',ev.op_created,ev.op_id
 FROM ev, json_each(ev.evidence_body,'$.capture.review.Findings') f WHERE ev.state IS NULL
ORDER BY 1,5,6,3`

// readOwnFindingAttention reports, for each PR that has any, its own accepted
// findings without fix evidence and its own undecided findings. Finalization
// does not wait for fixes and undecided findings block it silently, so this is
// the agent-facing reminder. Like incoming-route attention it runs after the
// wait has finished, under its own short deadline, and is best effort: a
// failed read leaves every PR out rather than failing the wait.
func (e *Engine) readOwnFindingAttention(ctx context.Context, scope core.Scope, numbers []int64) (fixes, undecided map[int64]ownFindingAttention) {
	if len(numbers) == 0 || len(numbers) > 100 {
		return nil, nil
	}
	body, err := json.Marshal(numbers)
	if err != nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	fixes, undecided = map[int64]ownFindingAttention{}, map[int64]ownFindingAttention{}
	if e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, ownFindingAttentionSQL, scope.ProjectID, string(body))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var number, finding int64
			var evidence, kind, created, operation string
			if err := rows.Scan(&number, &evidence, &finding, &kind, &created, &operation); err != nil {
				return err
			}
			target := fixes
			if kind == "undecided" {
				target = undecided
			}
			v := target[number]
			v.add(evidence, finding)
			target[number] = v
		}
		return rows.Err()
	}) != nil {
		return nil, nil
	}
	return fixes, undecided
}
