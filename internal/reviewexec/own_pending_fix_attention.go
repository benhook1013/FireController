package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/benhook1013/FireController/internal/core"
)

// ownPendingFixesHeader opts a wait response into the PR's own accepted
// findings that have no fix yet. Strict older clients never send it, so their
// response shapes stay unchanged.
const ownPendingFixesHeader = "X-FC-Own-Pending-Fixes"

// maxOwnPendingFixItems bounds the finding handles named per PR; the count
// stays exact.
const maxOwnPendingFixItems = 5

// OwnPendingFix names one accepted finding on the PR's own review evidence
// that has neither a fix SHA nor an operational proof.
type OwnPendingFix struct {
	EvidenceID string `json:"evidence_id"`
	Finding    int64  `json:"finding"`
}

type ownPendingFixes struct {
	count int64
	items []OwnPendingFix
}

func ownPendingFixesRequested(r *http.Request) bool {
	return len(r.Header.Values(ownPendingFixesHeader)) == 1 && r.Header.Get(ownPendingFixesHeader) == "1"
}

// readOwnPendingFixAttention reports, for each PR that has any, the PR's own
// accepted findings without fix evidence on the current attempt of each of its
// review operations. Finalization does not wait for fixes, so this is the
// agent-facing reminder. Like incoming-route attention it runs after the wait
// has finished, under its own short deadline, and is best effort: a failed read
// leaves every PR out rather than failing the wait.
func (e *Engine) readOwnPendingFixAttention(ctx context.Context, scope core.Scope, numbers []int64) map[int64]ownPendingFixes {
	if len(numbers) == 0 || len(numbers) > 100 {
		return nil
	}
	body, err := json.Marshal(numbers)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	out := map[int64]ownPendingFixes{}
	if e.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT o.pull_number,e.id,json_extract(f.value,'$.finding')
 FROM review_operations o
 JOIN review_execution_evidence e ON e.project_id=o.project_id AND e.operation_id=o.id AND e.attempt_id=o.attempt_id
 JOIN review_adjudication_state s ON s.project_id=e.project_id AND s.evidence_id=e.id,
 json_each(s.body_json,'$.findings') f
 WHERE o.project_id=? AND o.pull_number IN (SELECT value FROM json_each(?))
 AND json_extract(f.value,'$.disposition')='accepted'
 AND coalesce(json_extract(f.value,'$.fix_sha'),'')='' AND json_type(f.value,'$.operational_proof') IS NOT 'object'
 ORDER BY o.pull_number,o.created_at,o.id,json_extract(f.value,'$.finding')`, scope.ProjectID, string(body))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var number, finding int64
			var evidence string
			if err := rows.Scan(&number, &evidence, &finding); err != nil {
				return err
			}
			v := out[number]
			v.count++
			if len(v.items) < maxOwnPendingFixItems {
				v.items = append(v.items, OwnPendingFix{EvidenceID: evidence, Finding: finding})
			}
			out[number] = v
		}
		return rows.Err()
	}) != nil {
		return nil
	}
	return out
}
