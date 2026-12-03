package reviewexec

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"log/slog"
)

// Merged PRs still supply source identity and carried obligations to ordinary
// selection. Their past rounds and findings cannot authorize another review.
func automaticMergedPlanningBasis(ctx context.Context, tx *sql.Tx, project string, queue []int64) (map[int64]SourcePlan, string, error) {
	var repository int64
	if err := tx.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repository); err != nil {
		return nil, "", err
	}
	merged, err := readRunHistory(ctx, tx, project, repository, queue)
	if err != nil || len(merged) == 0 {
		return merged, "", err
	}
	digest := sha256.New()
	digest.Write([]byte("fc.automatic-merged-planning/v1\x00"))
	numbers := make([]int64, 0, len(merged))
	for _, number := range queue {
		plan, ok := merged[number]
		if !ok {
			continue
		}
		numbers = append(numbers, number)
		digest.Write([]byte(encoded([]any{number, repository, plan.Pull.HeadSHA, plan.Pull.BaseSHA, plan.Pull.BaseRef, plan.ParentPullNumber, plan.ParentSHA})))
		digest.Write([]byte{'\n'})
	}
	digest.Write([]byte{0})
	// Use the same full target scope, revisions and statuses as the ordinary
	// intent facts. Even a resolution on a merged predecessor must rearm a
	// previously unproductive selection. Each pass still checks the obligation
	// itself before choosing or admitting an operation.
	rows, err := tx.QueryContext(ctx, `SELECT q.value,o.id,o.revision,o.status FROM json_each(?) q
 CROSS JOIN review_adoption_targets t ON t.project_id=? AND t.pull_number=q.value
 CROSS JOIN review_adoption_obligations o ON o.id=t.obligation_id AND o.project_id=t.project_id
 ORDER BY q.key,o.id`, encoded(numbers), project)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var previous int64
	count := 0
	for rows.Next() {
		var number, revision int64
		var id, status string
		if err := rows.Scan(&number, &id, &revision, &status); err != nil {
			return nil, "", err
		}
		if number != previous {
			previous, count = number, 0
		}
		count++
		if count > 10000 {
			slog.WarnContext(ctx, "Automatic review planning exceeded a per-PR fact budget", "fact", "adoption_obligations", "limit", 10000)
			return nil, "", automaticProjectStateFailure("overloaded", "Automatic scheduling needs a narrower retained review scope.", 503)
		}
		digest.Write([]byte(encoded([]any{number, id, revision, status})))
		digest.Write([]byte{'\n'})
	}
	return merged, hex.EncodeToString(digest.Sum(nil)), rows.Err()
}
